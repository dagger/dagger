package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func (srv *Server) initArchives() error {
	// Telemetry archives survive worker cache resets and engine restart.
	srv.clientDBDir = filepath.Join(srv.rootDir, "telemetry", "clientdbs")
	srv.clientDBs = clientdb.NewDBs(srv.clientDBDir)
	config := archive.Config{
		Root:        filepath.Join(srv.rootDir, "telemetry", "archives"),
		RemoveStore: srv.clientDBs.Remove,
		StoreSize:   srv.clientDBs.StoreSize,
	}
	var err error
	if value := os.Getenv("_EXPERIMENTAL_DAGGER_ARCHIVE_TTL"); value != "" {
		config.TTL, err = time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("archive TTL: %w", err)
		}
	}
	if value := os.Getenv("_EXPERIMENTAL_DAGGER_ARCHIVE_QUOTA_BYTES"); value != "" {
		config.QuotaBytes, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("archive quota: %w", err)
		}
	}
	// Archives are an optional feature: an engine whose archive directory is
	// unusable (e.g. a full disk left by the crash it is recovering from)
	// still boots, without archives.
	srv.archives, err = archive.NewManager(config)
	if err != nil {
		slog.Error("telemetry archives disabled", "err", err)
		srv.archives = nil
		// Without the archive index there's no telling which stores
		// archives keep, so leave them all to the regular GC.
		return nil
	}
	// The previous engine's sessions and forwarders are gone, so only its
	// archives can still read its stores.
	if err := srv.clientDBs.Sweep(srv.archives.KeepSet()); err != nil {
		slog.Warn("remove previous engine's telemetry stores", "err", err)
	}
	return nil
}

func (sess *daggerSession) ensureArchive(traceID string) (rerr error) {
	srv := sess.telemetryPubSub.srv
	if srv.archives == nil {
		return nil
	}
	sess.archiveMu.Lock()
	defer sess.archiveMu.Unlock()
	defer func() {
		if rerr != nil {
			sess.archiveRegisterErr = rerr
		}
	}()
	if sess.archiveRegisterErr != nil {
		return sess.archiveRegisterErr
	}
	if sess.archiveManifest != nil {
		if sess.archiveManifest.TraceID != traceID {
			return errors.New("agent control crossed archive trace boundary")
		}
		return nil
	}
	manifest, err := srv.archives.RegisterContinuable(traceID, sess.mainTelemetryStoreID(), sess.archiveContinuationHash())
	if err != nil {
		return err
	}
	sess.archiveManifest = &manifest
	// The session may have named itself before its first control record.
	if sess.archivePendingTitle.traceID == traceID {
		sess.setArchiveTitleLocked(manifest, sess.archivePendingTitle.title)
	}
	sess.archivePendingTitle = pendingArchiveTitle{}
	return nil
}

// archiveContinuationHash is the hex SHA-256 of the archive continuation token
// the session's main client presented, or empty when it presented none. Only
// the main client's token counts: it is the CLI process that owns the session
// and its trace, while nested clients are other processes. Only the hash is
// recorded, so the token never rests on disk or reaches archive readers.
func (sess *daggerSession) archiveContinuationHash() string {
	sess.clientMu.RLock()
	record := sess.clientRecords[sess.mainClientCallerID]
	sess.clientMu.RUnlock()
	if record == nil {
		return ""
	}
	sess.scopeMu.Lock()
	token := ""
	if record.clientMetadata != nil {
		token = record.clientMetadata.ArchiveContinuationToken
	}
	sess.scopeMu.Unlock()
	return archiveContinuationHash(token)
}

// archiveContinuationHash is the hex SHA-256 of an archive continuation
// token, or empty for none.
func archiveContinuationHash(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// pendingArchiveTitle holds a session title that arrived before the archive
// was registered.
type pendingArchiveTitle struct {
	traceID string
	title   string
}

// SetSessionTitle implements Query.setSessionTitle. It names the calling
// session's archive and publishes the title into the session's telemetry as a
// span-name record on the main client's primary span, so every consumer of the
// trace -- the CLI's frontend via its live stream, Cloud, the archive's own
// history -- renames the session from this one call. Only the session's main
// client may name it; module clients and nested CLIs (including ones in a
// container the main client started) are separate clients and are refused.
func (srv *Server) SetSessionTitle(ctx context.Context, title string) error {
	if archive.SanitizeTitle(title) == "" {
		return errors.New("session title must not be empty")
	}
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return err
	}
	sess := record.daggerSession
	if record.clientID != sess.mainClientCallerID {
		return errors.New("only the session's main client can set its title")
	}
	traceID := trace.SpanContextFromContext(ctx).TraceID()
	if !traceID.IsValid() {
		return errors.New("session title requires a trace")
	}
	sess.setArchiveTitle(traceID.String(), title)
	sess.scopeMu.Lock()
	md := record.clientMetadata
	sess.scopeMu.Unlock()
	sess.publishSessionTitle(ctx, md, title)
	return nil
}

// publishSessionTitle emits title as a span-name record on the main client's
// declared primary span. A client that declares none (older CLIs, SDKs
// connecting directly) keeps its span name; its archive is still titled.
func (sess *daggerSession) publishSessionTitle(ctx context.Context, md *engine.ClientMetadata, title string) {
	if md == nil || sess.loggerProvider == nil {
		return
	}
	primary, ok := primarySpanContext(md)
	if !ok {
		return
	}
	// Attribute the record to the primary span, from the main client's origin,
	// so it routes to the main client's store and live stream.
	ctx = trace.ContextWithSpanContext(context.WithoutCancel(ctx), primary)
	ctx = engine.ContextWithClientMetadata(ctx, md)
	var rec log.Record
	rec.SetTimestamp(time.Now())
	rec.SetBody(attribute.StringValue(title))
	rec.AddAttributes(attribute.String(telemetryattrs.LogRoleAttr, telemetryattrs.LogRoleSpanName))
	sess.loggerProvider.Logger(InstrumentationLibrary).Emit(ctx, rec)
}

func primarySpanContext(md *engine.ClientMetadata) (trace.SpanContext, bool) {
	traceID, err := trace.TraceIDFromHex(md.PrimaryTraceID)
	if err != nil {
		return trace.SpanContext{}, false
	}
	spanID, err := trace.SpanIDFromHex(md.PrimarySpanID)
	if err != nil {
		return trace.SpanContext{}, false
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true})
	return sc, sc.IsValid()
}

// setArchiveTitle records the session title into the active manifest, so
// listings show it while the session runs and an archive recovered after an
// engine crash keeps it. A title set before the archive exists is held until
// registration.
func (sess *daggerSession) setArchiveTitle(traceID, title string) {
	if sess.telemetryPubSub.srv.archives == nil || archive.SanitizeTitle(title) == "" {
		return
	}
	sess.archiveMu.Lock()
	defer sess.archiveMu.Unlock()
	if sess.archiveManifest == nil {
		sess.archivePendingTitle = pendingArchiveTitle{traceID: traceID, title: title}
		return
	}
	if sess.archiveManifest.TraceID != traceID {
		return
	}
	sess.setArchiveTitleLocked(*sess.archiveManifest, title)
}

// setArchiveTitleLocked requires archiveMu, which serializes title writes.
func (sess *daggerSession) setArchiveTitleLocked(manifest archive.Manifest, title string) {
	// Titles are advisory; a finalizing or sealed archive keeps its title.
	if err := sess.telemetryPubSub.srv.archives.SetTitle(manifest.TraceID, title); err != nil {
		slog.Debug("record archive title", "err", err)
	}
}

// The producer witness is independent of received control rows. Only origins
// whose immutable telemetry route reaches this archive's main client contribute.
func (sess *daggerSession) closeArchiveControl(ctx context.Context) error {
	origins, err := sess.agents.CloseControl(ctx)
	sess.archiveCloseErr = err
	if err != nil {
		return err
	}
	want := agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
	for origin, expected := range origins {
		route, err := sess.telemetryRouteOriginClientID(origin)
		if err != nil {
			sess.archiveCloseErr = err
			return err
		}
		if !slices.Contains(route, sess.mainClientCallerID) {
			continue
		}
		for key, rev := range expected.Agents {
			if err := sess.ensureArchive(key.Trace); err != nil {
				return err
			}
			if old, ok := want.Agents[key]; ok && old != rev {
				return fmt.Errorf("conflicting expected agent revision")
			}
			want.Agents[key] = rev
		}
		for key, rev := range expected.Subscriptions {
			if old, ok := want.Subscriptions[key]; ok && old != rev {
				return fmt.Errorf("conflicting expected subscription revision")
			}
			want.Subscriptions[key] = rev
		}
	}
	sess.archiveExpected = want
	return nil
}

// registerTelemetryArchive retains a session that registered no agent archive
// by its trace, so `dagger trace` can read it from the engine as it reads an
// agent session. It runs at teardown, once the session can record no agent
// state, and seals like an agent archive with an empty roster. It is best
// effort: a trace another session keeps (see RegisterTelemetryOnly), or no
// trace at all, simply leaves the session's store to store GC as before.
func (srv *Server) registerTelemetryArchive(sess *daggerSession) {
	if srv.archives == nil {
		return
	}
	traceID := sess.primaryTraceID()
	if traceID == "" {
		return
	}
	store := sess.mainTelemetryStoreID()
	if size, err := srv.clientDBs.StoreSize(store); err != nil || size == 0 {
		// Nothing recorded, or nothing measurable to account for.
		return
	}
	sess.archiveMu.Lock()
	defer sess.archiveMu.Unlock()
	if sess.archiveManifest != nil || sess.archiveRegisterErr != nil {
		return
	}
	manifest, err := srv.archives.RegisterTelemetryOnly(traceID, store, sess.startedAt)
	if err != nil {
		slog.Debug("not retaining session telemetry", "session", sess.sessionID, "traceID", traceID, "err", err)
		return
	}
	sess.archiveManifest = &manifest
	if sess.archivePendingTitle.traceID == traceID {
		sess.setArchiveTitleLocked(manifest, sess.archivePendingTitle.title)
	}
	sess.archivePendingTitle = pendingArchiveTitle{}
}

// primaryTraceID is the trace the session's main client declared as its own,
// or else the trace of its first query.
func (sess *daggerSession) primaryTraceID() string {
	sess.clientMu.RLock()
	record := sess.clientRecords[sess.mainClientCallerID]
	sess.clientMu.RUnlock()
	if record != nil {
		sess.scopeMu.Lock()
		md := record.clientMetadata
		sess.scopeMu.Unlock()
		if md != nil {
			if traceID, err := trace.TraceIDFromHex(md.PrimaryTraceID); err == nil && traceID.IsValid() {
				return traceID.String()
			}
		}
	}
	if sess.wcprofTraceID.IsValid() {
		return sess.wcprofTraceID.String()
	}
	return ""
}

// finalizeSessionArchive seals the session's archive, or marks it incomplete.
// teardownErr carries only the teardown errors that make the final cut
// untrustworthy: closing agent control, killing agents, and the final
// telemetry shutdown barrier. Unrelated teardown failures (services, cache
// release, ...) do not affect what the store recorded and must not unseal it.
func (srv *Server) finalizeSessionArchive(ctx context.Context, sess *daggerSession, teardownErr error) (rerr error) {
	srv.registerTelemetryArchive(sess)
	sess.archiveMu.Lock()
	manifest := sess.archiveManifest
	registrationErr := sess.archiveRegisterErr
	sess.archiveMu.Unlock()
	if manifest == nil || srv.archives == nil {
		return registrationErr
	}
	defer func() {
		if rerr != nil {
			_ = srv.archives.MarkIncomplete(manifest.TraceID, rerr)
			if manifest.TelemetryOnly {
				// Retaining a plain session is best effort; its teardown
				// errors are already reported on their own.
				slog.Debug("telemetry-only archive left unsealed", "traceID", manifest.TraceID, "err", rerr)
				rerr = nil
			}
		}
	}()
	if err := errors.Join(teardownErr, sess.archiveCloseErr, registrationErr); err != nil {
		return err
	}
	want := sess.archiveExpected
	if manifest.TelemetryOnly && want.Agents == nil {
		// No agent control was closed (or none was ever set up): a
		// telemetry-only archive's roster is empty by construction.
		want = agentcontrol.Expectation{Agents: map[agentcontrol.Key]int64{}, Subscriptions: map[agentcontrol.EdgeKey]int64{}}
	}
	if want.Agents == nil {
		return errors.New("missing independent final roster witness")
	}
	if err := srv.archives.BeginFinalizing(manifest.TraceID); err != nil {
		return err
	}
	db, err := srv.clientDBs.Open(ctx, manifest.MainClientID)
	if err != nil {
		return err
	}
	defer db.Close()
	cut, err := db.Checkpoint(ctx)
	if err != nil {
		return err
	}
	sealAt := time.Now().UTC()
	data, records, err := buildArchiveBootstrap(ctx, db, *manifest, sess.sessionID, cut, want, sealAt)
	if err != nil {
		return err
	}
	size, err := db.SizeBytes()
	if err != nil {
		return err
	}
	_, err = srv.archives.Finalize(manifest.TraceID, archive.FinalizeInput{
		HighWater: archive.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, SealAt: sealAt,
		StoreSizeBytes: size, BootstrapBytes: data, BootstrapRecords: records,
	})
	return err
}

func buildArchiveBootstrap(ctx context.Context, db *clientdb.DB, manifest archive.Manifest, sessionID string, cut clientdb.HighWater, want agentcontrol.Expectation, sealAt time.Time) ([]byte, int64, error) {
	return buildArchiveBootstrapWithPayloadLimit(ctx, db, manifest, sessionID, cut, want, sealAt, archive.MaxBootstrapPayloadSize)
}

// buildArchiveBootstrapWithPayloadLimit is where a bootstrap is verified: the
// final control rows of the sealing session sessionID must match the
// producer's witnessed roster (ControlRows), and every snapshot's recipe
// closure must be present at the cut (VerifyClosure). Readers only check the
// framing and checksum. The bootstrap packs log rows only: a frame that rode
// its call span rather than a payload log is packed as the payload record
// CallPayload synthesizes from the span, so readers see one uniform shape.
//
// The store of an archive continued by later sessions holds every session's
// control records. The bootstrap packs the sealing session's alone: it is the
// newest, and restored its predecessors' agents when it connected, so its
// roster is the trace's latest agent state.
func buildArchiveBootstrapWithPayloadLimit(ctx context.Context, db *clientdb.DB, manifest archive.Manifest, sessionID string, cut clientdb.HighWater, want agentcontrol.Expectation, sealAt time.Time, maxPayloadSize int) ([]byte, int64, error) {
	if maxPayloadSize <= 0 || maxPayloadSize > archive.MaxBootstrapPayloadSize {
		return nil, 0, fmt.Errorf("invalid bootstrap payload limit %d", maxPayloadSize)
	}
	rows, err := db.ControlRows(ctx, manifest.TraceID, sessionID, cut.Logs, want)
	if err != nil {
		return nil, 0, err
	}
	var roots []string
	for _, row := range rows {
		rec, err := clientdb.DecodeLogRecord(row)
		if err != nil {
			return nil, 0, err
		}
		a, _, err := agentcontrol.Decode(rec)
		if err != nil {
			return nil, 0, err
		}
		if a == nil {
			continue
		}
		if root, ok := a.ClosureRoot(); ok {
			roots = append(roots, root)
		}
	}
	_, err = archive.VerifyClosure(roots, func(d string) (*callpbv1.Call, error) {
		row, err := db.CallPayload(ctx, manifest.TraceID, d, cut)
		if err != nil {
			return nil, err
		}
		rec, err := clientdb.DecodeLogRecord(row)
		if err != nil {
			return nil, err
		}
		var c callpbv1.Call
		if err := proto.Unmarshal(rec.Body().AsByteSlice(), &c); err != nil {
			return nil, err
		}
		rows = append(rows, row)
		return &c, nil
	})
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(rows, func(a, b clientdb.Log) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	header := archive.BootstrapHeader{TraceID: manifest.TraceID, SealAt: sealAt.UTC().Format(time.RFC3339Nano), HighWater: archive.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, Completion: archive.Witness(want)}
	var signals []archive.BootstrapSignal
	for start := 0; start < len(rows); {
		end := min(start+otlpBatchSize, len(rows))
		req := &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(rows[start:end])}
		// As with live telemetry, shrink an oversized batch to a smaller prefix.
		// A single oversized record is fatal: a verified closure cannot omit it.
		for proto.Size(req) > maxPayloadSize {
			if end-start == 1 {
				return nil, 0, fmt.Errorf("bootstrap log row %d is %d bytes (maximum %d)", rows[start].ID, proto.Size(req), maxPayloadSize)
			}
			end = start + (end-start)/2
			req = &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(rows[start:end])}
		}
		payload, err := proto.Marshal(req)
		if err != nil {
			return nil, 0, err
		}
		signals = append(signals, archive.BootstrapSignal{Payload: payload, Records: int64(end - start)})
		start = end
	}
	return archive.BuildBootstrap(header, signals)
}

// archiveRequestRecord authenticates an archive API request. Any client of the
// session may read archives, including a nested `dagger` CLI run from a
// container, which is how an agent resumes a trace this engine recorded.
func (srv *Server) archiveRequestRecord(clientID, sessionID, token string) (*clientRecord, error) {
	record, err := srv.clientRecordFromIDs(sessionID, clientID)
	if err != nil {
		return nil, err
	}
	record.daggerSession.scopeMu.Lock()
	stored := ""
	if record.clientMetadata != nil {
		stored = record.clientMetadata.ClientSecretToken
	}
	record.daggerSession.scopeMu.Unlock()
	if stored == "" || subtle.ConstantTimeCompare([]byte(stored), []byte(token)) != 1 {
		return nil, errors.New("invalid client secret token")
	}
	return record, nil
}

func (srv *Server) serveArchiveHTTP(w http.ResponseWriter, r *http.Request, record *clientRecord) error {
	if srv.archives == nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureNotFound})
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/telemetry/archives"), "/")
	if path == "" {
		if r.Method != http.MethodGet {
			return httpErr(errors.New("method not allowed"), http.StatusMethodNotAllowed)
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		record.daggerSession.archiveMu.Lock()
		exclude := ""
		if m := record.daggerSession.archiveManifest; m != nil {
			exclude = m.TraceID
		}
		record.daggerSession.archiveMu.Unlock()
		page := srv.archives.List(r.URL.Query().Get("after"), exclude, limit)
		for i := range page.Archives {
			// Continuation is between the engine and the CLI that
			// registered the archive; readers have no use for the hash.
			page.Archives[i].ContinuationHash = ""
		}
		return writeArchiveJSON(w, http.StatusOK, page)
	}
	parts := strings.Split(path, "/")
	if len(parts) > 2 {
		return httpErr(errors.New("unknown archive endpoint"), http.StatusNotFound)
	}
	// Multi-span log reads and searches carry their selection in a POST
	// body (archive.LogQuery, archive.LogSearch); every other read is a GET.
	postable := len(parts) == 2 && (parts[1] == "logs" || parts[1] == archiveSearchResource || parts[1] == archive.CallClosureResource)
	if r.Method != http.MethodGet && (r.Method != http.MethodPost || !postable) {
		return httpErr(errors.New("method not allowed"), http.StatusMethodNotAllowed)
	}
	m, err := srv.archiveManifest(r.Context(), record.daggerSession, parts[0])
	if err != nil {
		slog.Debug("archive lookup failed", "traceID", parts[0], "session", record.daggerSession.sessionID, "err", err)
		return writeArchiveFailure(w, err)
	}
	if len(parts) == 2 && parts[1] == archive.AgentBootstrapResource && m.TelemetryOnly {
		// Nothing to restore: for agent restore this trace is a clean miss,
		// whatever state its telemetry was retained in.
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureNotFound, Err: errors.New("archive has no agent state")})
	}
	// An unsealed archive (interrupted or incomplete) has no bootstrap or
	// verified cut; it can only be streamed at the current end of its store,
	// with control records included, for a best-effort restore.
	unsealed := r.URL.Query().Get("unsealed") == "1"
	if unsealed != m.State.Unsealed() || (!unsealed && m.State != archive.StateClosed) {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureState, State: m.State})
	}
	cut := m.HighWater
	if unsealed {
		if cut, err = srv.unsealedArchiveCut(r.Context(), m); err != nil {
			return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
		}
	}
	if len(parts) == 1 {
		m.HighWater = cut
		m.ContinuationHash = ""
		return writeArchiveJSON(w, http.StatusOK, m)
	}
	switch resource := parts[1]; resource {
	case archive.AgentBootstrapResource:
		if unsealed {
			return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureState, State: m.State})
		}
		return serveArchiveBootstrap(w, srv.archives.BootstrapPath(m.TraceID))
	case "traces", "logs", "metrics":
		return srv.serveArchiveSignal(w, r, m, cut, unsealed, resource)
	case archiveSearchResource:
		if r.Method != http.MethodPost {
			return httpErr(errors.New("method not allowed"), http.StatusMethodNotAllowed)
		}
		return srv.serveArchiveSearch(w, r, m, cut)
	case archive.CallClosureResource:
		if r.Method != http.MethodPost {
			return httpErr(errors.New("method not allowed"), http.StatusMethodNotAllowed)
		}
		return srv.serveArchiveCallClosure(w, r, m, cut, enginetel.MaxLivePayloadSize)
	default:
		return httpErr(errors.New("unknown archive endpoint"), http.StatusNotFound)
	}
}

// archiveManifest looks up an archive for a request from sess. A session
// registers its own archive only when its first agent control record reaches
// the session exporter, after the agent's publisher and the control lane's
// batching, so until then a miss drains both and looks again: the CLI's
// exit-time lookup right after a short session must still find it.
func (srv *Server) archiveManifest(ctx context.Context, sess *daggerSession, traceID string) (archive.Manifest, error) {
	m, err := srv.archives.Manifest(traceID)
	var failure *archive.Failure
	if !errors.As(err, &failure) || failure.Kind != archive.FailureNotFound {
		return m, err
	}
	sess.archiveMu.Lock()
	settled := sess.archiveManifest != nil || sess.archiveRegisterErr != nil
	sess.archiveMu.Unlock()
	if !settled {
		if sess.agents != nil {
			if err := sess.agents.FlushControl(ctx); err != nil {
				slog.Debug("flush agent control for archive lookup", "err", err)
			}
		}
		if err := sess.FlushTelemetry(ctx, "archive lookup"); err != nil {
			slog.Debug("flush session telemetry for archive lookup", "err", err)
		}
	}
	// Registration may also have landed since the first miss.
	return srv.archives.Manifest(traceID)
}

// unsealedArchiveCut is the current end of an unsealed archive's store. Its
// session is gone, so the cut is stable across every stream.
func (srv *Server) unsealedArchiveCut(ctx context.Context, m archive.Manifest) (archive.HighWater, error) {
	db, err := srv.clientDBs.OpenForAppend(ctx, m.MainClientID)
	if err != nil {
		return archive.HighWater{}, err
	}
	defer db.Close()
	cut := db.HighWater()
	return archive.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, nil
}

// archiveSearchResource is the archive endpoint that searches display text
// (POST an archive.LogSearch; the reply is an archive.LogSearchResult).
const archiveSearchResource = "search"

// serveArchiveSearch searches an archive's display text up to its cut.
func (srv *Server) serveArchiveSearch(w http.ResponseWriter, r *http.Request, m archive.Manifest, cut archive.HighWater) error {
	var search archive.LogSearch
	if err := archive.DecodeLogBody(r.Body, &search); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	if _, err := search.Matcher(); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	db, err := srv.clientDBs.OpenHeld(r.Context(), m.MainClientID)
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	defer db.Close()
	var scope *clientdb.LogQueryScope
	if len(search.Spans) > 0 {
		view, err := db.SpanViewAt(r.Context(), m.TraceID, clientdb.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, nil)
		if err != nil {
			return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureCorrupt, Err: err})
		}
		scope = view.LogQueryScope(search.Spans)
	}
	result, err := db.SearchLogs(r.Context(), search, cut.Logs, m.TraceID, scope)
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	return writeLogSearchResult(w, result)
}

// serveArchiveCallClosure streams the call payloads of the recipe closures a
// POSTed archive.CallClosureQuery names, up to the cut, best-effort (see
// clientdb.DB.CallClosure), for a frontend that loaded only part of the trace
// and needs to rebuild an ID. Frames count from 1; the terminal frame carries
// the last one's cursor. A payload too large for any frame is skipped, as an
// oversized history row is.
func (srv *Server) serveArchiveCallClosure(w http.ResponseWriter, r *http.Request, m archive.Manifest, cut archive.HighWater, maxPayloadSize int) (rerr error) {
	var q archive.CallClosureQuery
	if err := archive.DecodeLogBody(r.Body, &q); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	if err := q.Validate(); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	db, err := srv.clientDBs.OpenHeld(r.Context(), m.MainClientID)
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	defer db.Close()
	rows, missing, err := db.CallClosure(r.Context(), m.TraceID, q.Digests, q.Known, clientdb.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics})
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	if len(missing) > 0 {
		slog.Debug("archive call closure is missing frames", "trace", m.TraceID, "missing", len(missing))
	}
	w.Header().Set("Content-Type", enginetel.LiveContentType)
	w.Header().Set("Cache-Control", "no-store")
	var frame int64
	defer func() {
		if rerr != nil {
			_ = enginetel.WriteLiveError(w, frame, rerr)
		}
	}()
	for start := 0; start < len(rows); {
		end := min(start+otlpBatchSize, len(rows))
		req := &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(rows[start:end])}
		for proto.Size(req) > maxPayloadSize && end-start > 1 {
			end = start + (end-start)/2
			req = &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(rows[start:end])}
		}
		start = end
		if proto.Size(req) > maxPayloadSize {
			slog.WarnContext(r.Context(), "skipping oversized archive call payload", "trace", m.TraceID, "bytes", proto.Size(req), "maxBytes", maxPayloadSize)
			continue
		}
		payload, err := proto.Marshal(req)
		if err != nil {
			return err
		}
		frame++
		if err := enginetel.WriteLiveFrame(w, frame, payload); err != nil {
			return err
		}
	}
	return enginetel.WriteLiveTerminal(w, frame)
}

func serveArchiveBootstrap(w http.ResponseWriter, path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// Collected since the manifest lookup.
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureNotFound})
	}
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	w.Header().Set("Content-Type", archive.BootstrapContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, err = w.Write(data)
	return err
}

// serveArchiveSignal streams one OTLP signal up to cut. A sealed archive's
// logs omit control records, which its bootstrap already supplied; an unsealed
// archive has no bootstrap, so they are included. Call payloads the bootstrap
// also carried are re-sent: the frontend ignores digests it already has.
func (srv *Server) serveArchiveSignal(w http.ResponseWriter, r *http.Request, m archive.Manifest, cut archive.HighWater, includeControl bool, signal string) error {
	return srv.serveArchiveSignalWithPayloadLimit(w, r, m, cut, includeControl, signal, enginetel.MaxLivePayloadSize)
}

func (srv *Server) serveArchiveSignalWithPayloadLimit(w http.ResponseWriter, r *http.Request, m archive.Manifest, cut archive.HighWater, includeControl bool, signal string, maxPayloadSize int) (rerr error) {
	if maxPayloadSize <= 0 || maxPayloadSize > enginetel.MaxLivePayloadSize {
		return fmt.Errorf("invalid archive payload limit %d", maxPayloadSize)
	}
	cursor, high, err := archiveSignalRange(r, cut, signal)
	if err != nil {
		return err
	}
	spanSelection, logSelection, err := archive.ParseSelection(signal, r.URL.Query())
	if err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	metricNames, err := archiveMetricNames(signal, r)
	if err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	var logQuery *archive.LogQuery
	if r.Method == http.MethodPost {
		if logQuery, err = archiveLogQuery(r, logSelection); err != nil {
			return httpErr(err, http.StatusBadRequest)
		}
	}
	// Selected reads need indexes and benefit from reusing them across requests.
	// Full replay reads rows in order and can avoid building those indexes.
	openStore := srv.clientDBs.OpenForAppend
	if spanSelection != nil || logSelection != nil || logQuery != nil {
		openStore = srv.clientDBs.OpenHeld
	}
	db, err := openStore(r.Context(), m.MainClientID)
	if err != nil {
		return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureIO, Err: err})
	}
	defer db.Close()
	var spanView *clientdb.SpanView
	var logScope map[string]bool
	if spanSelection != nil || (logSelection != nil && logSelection.Descendants) || logQuery != nil {
		spanView, err = db.SpanViewAt(r.Context(), m.TraceID, clientdb.HighWater{Spans: cut.Spans, Logs: cut.Logs, Metrics: cut.Metrics}, spanSelection)
		if err != nil {
			return writeArchiveFailure(w, &archive.Failure{Kind: archive.FailureCorrupt, Err: err})
		}
	}
	if logSelection != nil && logSelection.SpanID != "" {
		logScope = map[string]bool{logSelection.SpanID: true}
		if logSelection.Descendants {
			logScope = spanView.Scope(logSelection.SpanID, true)
		}
	}
	displayScope := archiveDisplayScope(spanView, logQuery)
	w.Header().Set("Content-Type", enginetel.LiveContentType)
	w.Header().Set("Cache-Control", "no-store")
	if metricNames != nil {
		// The client refuses a selected metric read without this: an
		// engine that predates it would stream every metric instead.
		w.Header().Set(archive.SelectionHeader, archive.SelectionMetrics)
	}
	defer func() {
		if rerr != nil {
			_ = enginetel.WriteLiveError(w, cursor, rerr)
		}
	}()
	reader := archiveSignalReader{
		db:             db,
		traceID:        m.TraceID,
		includeControl: includeControl,
		spanSelection:  spanSelection,
		spanView:       spanView,
		logSelection:   logSelection,
		logScope:       logScope,
		displayScope:   displayScope,
		metricNames:    metricNames,
	}
	batchLimit := otlpBatchSize
	for cursor < high {
		if err := r.Context().Err(); err != nil {
			return err
		}
		message, next, row, rowCount, err := reader.batch(r.Context(), signal, cursor, high, batchLimit)
		if err != nil {
			return err
		}
		if size := proto.Size(message); size > maxPayloadSize {
			if rowCount > 1 {
				// Retry a smaller prefix at the last written cursor.
				batchLimit = max(1, rowCount/2)
				continue
			}
			// A single row cannot be split. Failing here would make the whole
			// history unreadable on every attempt, so shrink it instead.
			message, err = shrinkOversizedArchiveRow(r.Context(), m.TraceID, signal, row, message, maxPayloadSize)
			if err != nil {
				return err
			}
		}
		payload, err := proto.Marshal(message)
		if err != nil {
			return err
		}
		if err := enginetel.WriteLiveFrame(w, next, payload); err != nil {
			return err
		}
		cursor = next
		batchLimit = otlpBatchSize
	}
	return enginetel.WriteLiveTerminal(w, high)
}

// archiveMetricNames reads the request's metric selection (see
// archive.MetricSelection) as a set of names: nil when it selects none.
func archiveMetricNames(signal string, r *http.Request) (map[string]bool, error) {
	sel, err := archive.ParseMetricSelection(signal, r.URL.Query())
	if err != nil || sel == nil {
		return nil, err
	}
	names := make(map[string]bool, len(sel.Names))
	for _, name := range sel.Names {
		names[name] = true
	}
	return names, nil
}

// archiveSignalRange reads the request's resume cursor and the signal's high
// water at cut, which the cursor may not exceed.
func archiveSignalRange(r *http.Request, cut archive.HighWater, signal string) (cursor, high int64, err error) {
	if s := r.Header.Get(enginetel.LiveCursorHeader); s != "" {
		cursor, err = strconv.ParseInt(s, 10, 64)
		if err != nil || cursor < 0 {
			return 0, 0, httpErr(errors.New("invalid archive cursor"), http.StatusBadRequest)
		}
	}
	high = cut.Spans
	switch signal {
	case "logs":
		high = cut.Logs
	case "metrics":
		high = cut.Metrics
	}
	if cursor > high {
		return 0, 0, httpErr(errors.New("cursor exceeds archive cut"), http.StatusBadRequest)
	}
	return cursor, high, nil
}

// archiveLogQuery decodes a POSTed multi-span log query, which replaces the
// query-string log selection.
func archiveLogQuery(r *http.Request, logSelection *archive.LogSelection) (*archive.LogQuery, error) {
	if logSelection != nil {
		return nil, errors.New("a log query body excludes query selections")
	}
	var q archive.LogQuery
	if err := archive.DecodeLogBody(r.Body, &q); err != nil {
		return nil, err
	}
	return &q, q.Validate()
}

// archiveDisplayScope resolves a log query at the archive's span view, which
// is always built when there is one.
func archiveDisplayScope(spanView *clientdb.SpanView, logQuery *archive.LogQuery) *clientdb.LogQueryScope {
	if logQuery == nil {
		return nil
	}
	return spanView.LogQueryScope(logQuery.Spans)
}

// archiveSignalReader reads batches of one archive's signal rows as OTLP
// export messages, filtered to its trace and selection.
type archiveSignalReader struct {
	db             *clientdb.DB
	traceID        string
	includeControl bool
	spanSelection  *archive.SpanSelection
	spanView       *clientdb.SpanView
	logSelection   *archive.LogSelection
	logScope       map[string]bool
	// displayScope, when set, reads display text for a log query instead.
	displayScope *clientdb.LogQueryScope
	// metricNames, when set, keeps only the metrics with these names.
	metricNames map[string]bool
}

// batch reads up to limit signal rows after cursor, through high. next is the
// last row it covered, row the last row it read (what a single oversized row
// is reported as), and rowCount the batch's size in the units of limit: the
// rows it covered, or for a log query read through the row indexes, the rows
// it returned.
func (a archiveSignalReader) batch(ctx context.Context, signal string, cursor, high int64, limit int) (_ proto.Message, next, row int64, rowCount int, _ error) {
	switch signal {
	case "traces":
		rows, err := a.db.SelectSpansRange(ctx, clientdb.SelectSpansRangeParams{AfterID: cursor, ThroughID: high, Limit: int64(limit)})
		if err != nil {
			return nil, 0, 0, 0, err
		}
		if len(rows) == 0 {
			return nil, 0, 0, 0, errors.New("archive span stream truncated before cut")
		}
		var spans []clientdb.Span
		for _, span := range rows {
			if span.TraceID == a.traceID && (a.spanView == nil || a.spanView.Includes(span)) {
				spans = append(spans, span)
			}
		}
		resourceSpans := clientdb.SpansToPB(spans)
		if a.spanSelection != nil && a.spanSelection.DagUIView {
			annotateArchiveSpans(resourceSpans, a.spanView)
		}
		last := rows[len(rows)-1].ID
		return &coltracepb.ExportTraceServiceRequest{ResourceSpans: resourceSpans}, last, last, len(rows), nil
	case "logs":
		params := clientdb.SelectLogsRangeParams{AfterID: cursor, ThroughID: high, Limit: int64(limit)}
		var rows []clientdb.Log
		var err error
		switch {
		case a.displayScope != nil:
			// A log query reads through the row indexes: rowCount counts
			// the rows returned, and the cursor jumps to the next one.
			rows, next, rowCount, err = a.db.ReadDisplayLogs(ctx, params, a.traceID, a.displayScope)
		case a.logSelection == nil:
			// Full archive replay opens the store without indexes. Read the
			// stream directly; only selected reads use the metadata index.
			rows, err = a.db.SelectLogsRange(ctx, params)
			if err == nil {
				if len(rows) == 0 {
					return nil, 0, 0, 0, errors.New("archive log stream truncated before cut")
				}
				next = rows[len(rows)-1].ID
				rowCount = int(next - cursor)
			}
		default:
			rows, next, err = a.db.SelectLogsRangeMatching(ctx, params, a.traceID, a.logScope, a.logSelection, a.includeControl)
			rowCount = int(next - cursor)
		}
		if err != nil {
			return nil, 0, 0, 0, err
		}
		row = next
		if len(rows) > 0 {
			row = rows[len(rows)-1].ID
		}
		filtered, err := archiveHistoryLogs(rows, a.traceID, a.includeControl)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		return &collogspb.ExportLogsServiceRequest{ResourceLogs: clientdb.LogsToPB(filtered)}, next, row, rowCount, nil
	case "metrics":
		rows, err := a.db.SelectMetricsRange(ctx, clientdb.SelectMetricsRangeParams{AfterID: cursor, ThroughID: high, Limit: int64(limit)})
		if err != nil {
			return nil, 0, 0, 0, err
		}
		if len(rows) == 0 {
			return nil, 0, 0, 0, errors.New("archive metric stream truncated before cut")
		}
		last := rows[len(rows)-1].ID
		return &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: clientdb.NamedMetricsToPB(rows, a.metricNames)}, last, last, len(rows), nil
	default:
		return nil, 0, 0, 0, fmt.Errorf("unknown archive signal %q", signal)
	}
}

// annotateArchiveSpans applies the span view's dagui attributes to spans.
func annotateArchiveSpans(resourceSpans []*tracepb.ResourceSpans, spanView *clientdb.SpanView) {
	for _, rs := range resourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, span := range ss.Spans {
				for _, annotation := range spanView.Attributes(hex.EncodeToString(span.SpanId)) {
					// Imported spans may already carry another source's
					// view hints. This archive's fixed cut is authoritative.
					span.Attributes = slices.DeleteFunc(span.Attributes, func(attr *commonpb.KeyValue) bool { return attr.GetKey() == annotation.Key })
					span.Attributes = append(span.Attributes, annotation)
				}
			}
		}
	}
}

// shrinkOversizedArchiveRow fits a single archive row that alone exceeds the
// frame limit, as the live stream does, rather than failing the whole read.
// A span keeps its identity and drops its largest attribute values, usually a
// huge dagger.io/dag.call frame, until it fits; a span still too large, or any
// other oversized record, is skipped. Readers already tolerate a missing frame:
// a restore needing it reports it missing for that one agent's closure. Agent
// control records are never dropped: a history without one would silently
// misstate an agent's lifecycle, so they still fail the read.
func shrinkOversizedArchiveRow(ctx context.Context, traceID, signal string, row int64, message proto.Message, maxPayloadSize int) (proto.Message, error) {
	size := proto.Size(message)
	switch msg := message.(type) {
	case *coltracepb.ExportTraceServiceRequest:
		for _, rs := range msg.GetResourceSpans() {
			for _, ss := range rs.GetScopeSpans() {
				for _, span := range ss.GetSpans() {
					attrs := slices.Clone(span.GetAttributes())
					slices.SortStableFunc(attrs, func(a, b *commonpb.KeyValue) int { return proto.Size(b) - proto.Size(a) })
					var dropped []string
					for _, attr := range attrs {
						if proto.Size(msg) <= maxPayloadSize {
							break
						}
						span.Attributes = slices.DeleteFunc(span.Attributes, func(kv *commonpb.KeyValue) bool { return kv == attr })
						dropped = append(dropped, fmt.Sprintf("%s (%d bytes)", attr.GetKey(), proto.Size(attr)))
					}
					if len(dropped) > 0 {
						slog.WarnContext(ctx, "dropping oversized archive span attributes",
							"trace", traceID, "row", row, "span", hex.EncodeToString(span.GetSpanId()), "name", span.GetName(),
							"bytes", size, "maxBytes", maxPayloadSize, "dropped", dropped)
					}
				}
			}
		}
		if proto.Size(msg) <= maxPayloadSize {
			return msg, nil
		}
	case *collogspb.ExportLogsServiceRequest:
		for _, rl := range msg.GetResourceLogs() {
			for _, sl := range rl.GetScopeLogs() {
				for _, rec := range sl.GetLogRecords() {
					for _, kv := range rec.GetAttributes() {
						if kv.GetKey() == agentcontrol.VersionAttr {
							return nil, fmt.Errorf("archive %s row %d is an agent control record of %d bytes (maximum %d)", signal, row, size, maxPayloadSize)
						}
					}
				}
			}
		}
	}
	slog.WarnContext(ctx, "skipping oversized archive row", "trace", traceID, "signal", signal, "row", row, "bytes", size, "maxBytes", maxPayloadSize)
	return message.ProtoReflect().New().Interface(), nil
}

func archiveHistoryLogs(rows []clientdb.Log, traceID string, includeControl bool) ([]clientdb.Log, error) {
	var filtered []clientdb.Log
	for _, row := range rows {
		if row.TraceID.String != traceID {
			continue
		}
		rec, err := clientdb.DecodeLogRecord(row)
		if err != nil {
			return nil, err
		}
		// A sealed archive's bootstrap is the sole source control cut. Historical
		// records cannot redefine it or interfere with destination runtime
		// incarnations.
		if agentcontrol.IsRecord(rec) && !includeControl {
			continue
		}
		filtered = append(filtered, row)
	}
	return filtered, nil
}

func writeArchiveJSON(w http.ResponseWriter, status int, value any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(value)
}
func writeArchiveFailure(w http.ResponseWriter, err error) error {
	status := http.StatusServiceUnavailable
	kind := archive.FailureIO
	state := archive.State("")
	var failure *archive.Failure
	if errors.As(err, &failure) {
		kind, state = failure.Kind, failure.State
		switch kind {
		case archive.FailureNotFound:
			status = http.StatusNotFound
		case archive.FailureState:
			status = http.StatusConflict
		case archive.FailureCorrupt:
			status = http.StatusUnprocessableEntity
		}
	}
	return writeArchiveJSON(w, status, struct {
		Kind    archive.FailureKind `json:"error"`
		State   archive.State       `json:"state"`
		Message string              `json:"message"`
	}{kind, state, err.Error()})
}
