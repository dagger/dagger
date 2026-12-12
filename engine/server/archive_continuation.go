package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"go.opentelemetry.io/otel/trace"
)

// archiveContinuationWait bounds how long a new session waits, when it
// connects, for the session it continues to finish archiving (see
// continueArchiveStore). The CLI closes a parked session and may connect the
// next one at once, while the engine still tears the first one down.
const archiveContinuationWait = 30 * time.Second

// mainTelemetryStore is the store a session's main client records into. It
// is the client's own store, except for a session that continues a trace's
// archive (see continueArchiveStore): its main client then appends to the
// archive's store, after the rows of the sessions it continues, so the store
// holds every segment of the trace with row IDs that never change, and every
// reader of the store -- live span, log and call payload reads, the archive
// streams, search, the bootstrap's closure -- sees all of them.
//
// It is set once, while the session initializes, before any telemetry is
// routed, and never changes.
type mainTelemetryStore struct {
	// id is the continued archive's store (archive.Manifest.MainClientID),
	// or empty for the main client's own store.
	id string
	// base is where the store ended when this session took it over: the
	// first row of each stream this session's main client may have recorded
	// is after it. The main client's live subscriptions start there unless
	// they name a cursor, so they carry only this session's segment.
	base clientdb.HighWater
	// hold keeps the store open for the whole session, from before the
	// session's archive is registered: archive GC never removes an open
	// store, so the ended archive it continues can't be collected under it.
	hold *clientdb.DB
	// release ends the session's claim on the store (continuedStoreClaims).
	release func()
}

// telemetryStoreID is the store that receives the telemetry routed to
// clientID: the continued archive's store for a continuing session's main
// client, and the client's own store otherwise.
func (sess *daggerSession) telemetryStoreID(clientID string) string {
	if clientID == sess.mainClientCallerID && sess.mainStore.id != "" {
		return sess.mainStore.id
	}
	return clientID
}

// mainTelemetryStoreID is the store the session's main client records into,
// which its archive is registered under.
func (sess *daggerSession) mainTelemetryStoreID() string {
	return sess.telemetryStoreID(sess.mainClientCallerID)
}

// liveStreamBase is where a live subscription of record's own telemetry
// starts when it names no cursor: the beginning of the store, except for a
// continuing session's main client, whose subscriptions start at its own
// segment. Earlier segments are read on demand: span queries, log queries and
// call payloads read the whole store.
func (record *clientRecord) liveStreamBase() clientdb.HighWater {
	sess := record.daggerSession
	if sess == nil || record.clientID != sess.mainClientCallerID {
		return clientdb.HighWater{}
	}
	return sess.mainStore.base
}

// setLiveTelemetryHeaders sets the headers every live telemetry response
// carries: the engine's live features, and for a main client that continued
// an earlier session's store, where its own rows start.
func (record *clientRecord) setLiveTelemetryHeaders(h http.Header) {
	h.Set(enginetel.LiveFeaturesHeader, liveTelemetryFeatures)
	sess := record.daggerSession
	if sess == nil || record.clientID != sess.mainClientCallerID || sess.mainStore.id == "" {
		return
	}
	base := sess.mainStore.base
	h.Set(enginetel.LiveStoreBaseHeader, enginetel.LiveStoreBase{Spans: base.Spans, Logs: base.Logs, Metrics: base.Metrics}.String())
}

// continueArchiveStore decides, as a session initializes, whether its main
// client continues a trace's archive into the archive's own store: it does
// when the main client declares the archive's trace as its primary trace
// and presents the continuation token the archive was registered with (see
// archive.Manager.RegisterContinuable), as `dagger agent` does when it
// reconnects a parked session. A predecessor that is still active or
// finalizing is waited for, within archiveContinuationWait, so that one
// session at a time records into the store and the predecessor seals its own
// cut. So is an earlier continuing session that still holds the store
// without having registered the archive (its rejoin failed before it restored
// an agent, say), which the archive's state doesn't show. Anything else
// leaves the main client its own store, from which the archive can't be
// continued (archive.ErrContinuationStoreMismatch): the CLI closes such a
// session and connects again.
func (srv *Server) continueArchiveStore(ctx context.Context, sess *daggerSession, md *engine.ClientMetadata) {
	if srv.archives == nil || srv.clientDBs == nil || md == nil || md.ArchiveContinuationToken == "" {
		return
	}
	traceID, err := trace.TraceIDFromHex(md.PrimaryTraceID)
	if err != nil || !traceID.IsValid() {
		return
	}
	hash := archiveContinuationHash(md.ArchiveContinuationToken)
	waitCtx, cancel := context.WithTimeout(ctx, archiveContinuationWait)
	defer cancel()
	lg := slog.With("session", sess.sessionID, "traceID", traceID)
	manifest, ok, err := srv.archives.AwaitContinuable(waitCtx, traceID.String(), hash)
	if err != nil {
		lg.Warn("not continuing the trace's archive store: its previous session is still archiving", "err", err)
		return
	}
	if !ok {
		return
	}
	release, err := srv.continuedStores.claim(waitCtx, manifest.MainClientID)
	if err != nil {
		lg.Warn("not continuing the trace's archive store: its previous session still records into it", "err", err)
		return
	}
	// The session that held the store may have registered the archive
	// before it released it: look again, now that nothing else records.
	if current, ok, err := srv.archives.AwaitContinuable(waitCtx, traceID.String(), hash); err != nil || !ok || current.MainClientID != manifest.MainClientID {
		release()
		lg.Warn("not continuing the trace's archive store: it changed while its previous session ended", "err", err)
		return
	}
	hold, err := srv.clientDBs.OpenForAppend(ctx, manifest.MainClientID)
	if err != nil {
		release()
		lg.Warn("not continuing the trace's archive store", "err", err)
		return
	}
	// GC may have collected the archive while the store was opened; the
	// store is held from here on, so it can't any more.
	if current, err := srv.archives.Manifest(traceID.String()); err != nil || current.MainClientID != manifest.MainClientID {
		_ = hold.Close()
		release()
		return
	}
	sess.mainStore = mainTelemetryStore{id: manifest.MainClientID, base: hold.HighWater(), hold: hold, release: release}
	lg.Debug("continuing the trace's archive store", "store", manifest.MainClientID, "base", sess.mainStore.base)
}

// releaseMainTelemetryStore drops the session's hold and claim on a
// continued store, once its archive is final.
func (sess *daggerSession) releaseMainTelemetryStore() {
	hold, release := sess.mainStore.hold, sess.mainStore.release
	sess.mainStore.hold, sess.mainStore.release = nil, nil
	if hold != nil {
		if err := hold.Close(); err != nil {
			slog.Warn("release continued telemetry store", "session", sess.sessionID, "store", sess.mainStore.id, "err", err)
		}
	}
	if release != nil {
		release()
	}
}

// continuedStoreClaims tracks which session records into each continued
// archive store, so that sessions continuing one take turns.
type continuedStoreClaims struct {
	mu     sync.Mutex
	claims map[string]chan struct{} // store -> closed when released
}

// claim takes store, waiting for the session holding it to release it, or
// for ctx to end. Call release once the session's archive is final.
func (c *continuedStoreClaims) claim(ctx context.Context, store string) (release func(), _ error) {
	for {
		c.mu.Lock()
		held, ok := c.claims[store]
		if !ok {
			if c.claims == nil {
				c.claims = map[string]chan struct{}{}
			}
			released := make(chan struct{})
			c.claims[store] = released
			c.mu.Unlock()
			return sync.OnceFunc(func() {
				c.mu.Lock()
				delete(c.claims, store)
				c.mu.Unlock()
				close(released)
			}), nil
		}
		c.mu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}
