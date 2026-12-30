package remotecache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
)

// These tests drive a session's restores through dispatch, with set files
// served over HTTP and parts merged by the fake adapter.

// setFile is a set file of the parts, each encoded as the service encodes
// it, of the cache pool.
func setFile(t *testing.T, pool string, parts ...dagql.ValueBundle) []byte {
	t.Helper()
	return setFileWith(t, protocol.SetFileHeader{Pool: pool, Check: "test-base"}, parts...)
}

// setFileWith is a set file of the parts under header.
func setFileWith(t *testing.T, header protocol.SetFileHeader, parts ...dagql.ValueBundle) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer enc.Close()
	var raw [][]byte
	var encoded bytes.Buffer
	for _, part := range parts {
		data, entry, err := protocol.EncodeSetFilePart(enc, &encoded, part)
		require.NoError(t, err)
		raw = append(raw, data)
		header.Parts = append(header.Parts, entry)
	}
	var buf bytes.Buffer
	require.NoError(t, protocol.WriteSetFile(&buf, header, raw))
	return buf.Bytes()
}

// part is a bundle whose one record is sender's.
func part(sender uint64) dagql.ValueBundle {
	return dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{{Ordinal: 1, Number: sender}}}
}

// fileServer serves set files by name, counting each one's GETs. A file
// whose gate is set is sent only once the gate closes.
type fileServer struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	gets  map[string]int
	gates map[string]chan struct{}
}

func newFileServer(t *testing.T) *fileServer {
	fs := &fileServer{files: map[string][]byte{}, gets: map[string]int{}, gates: map[string]chan struct{}{}}
	fs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		fs.mu.Lock()
		data, ok := fs.files[name]
		fs.gets[name]++
		gate := fs.gates[name]
		fs.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(fs.Close)
	return fs
}

// add serves data as name, and returns the file a restore names for it: a
// chain of that one segment.
func (fs *fileServer) add(name string, data []byte) protocol.SetFile {
	return fs.addChain(map[string][]byte{name: data}, name)
}

// addChain serves each segment by name, and returns the file a restore
// names for the chain of the names, in order.
func (fs *fileServer) addChain(segments map[string][]byte, names ...string) protocol.SetFile {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var file protocol.SetFile
	var digests []digest.Digest
	for _, name := range names {
		data := segments[name]
		fs.files[name] = data
		segment := protocol.SetFileSegment{Digest: digest.FromBytes(data), Size: int64(len(data)), Address: dagql.BlobAddress{URL: fs.URL + "/" + name}}
		file.Segments = append(file.Segments, segment)
		file.Size += segment.Size
		digests = append(digests, segment.Digest)
	}
	file.Digest = protocol.SetFileChain(digests...)
	return file
}

func (fs *fileServer) gate(name string) chan struct{} {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	gate := make(chan struct{})
	fs.gates[name] = gate
	return gate
}

func (fs *fileServer) getsOf(name string) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.gets[name]
}

// restoreSession is a session whose restores run, as serve runs them.
func restoreSession(t *testing.T, adapter *fakeAdapter) (*session, *recordingConn) {
	t.Helper()
	s, conn := testSession(t, adapter)
	s.cfg.peakRSS = func() int64 { return 0 }
	s.go_(s.restorer.run)
	return s, conn
}

// merged is a commit's reply for a part: one value per record, on the
// sender's number, each made new.
func merged(part dagql.ValueBundle, at time.Time) dagql.MergeReply {
	reply := dagql.MergeReply{Committed: true, EngineTimeUnixNano: at.UnixNano(), Rows: dagql.MergeRowCounts{Created: len(part.Rows)}, LockWait: time.Millisecond, CommitHold: 2 * time.Millisecond, Prepare: 3 * time.Millisecond, Commit: 4 * time.Millisecond}
	for _, value := range part.Rows {
		reply.Values = append(reply.Values, dagql.MergedValue{Ordinal: value.Ordinal, Number: value.Number})
	}
	return reply
}

func restoreOf(check string, head, whole *protocol.SetFile) protocol.Restore {
	return protocol.Restore{Sets: []protocol.RestoreSet{{Check: check, Head: head, Whole: whole}}}
}

// seen returns the sender numbers of the next n parts the adapter merged.
func seen(t *testing.T, adapter *fakeAdapter, n int) []uint64 {
	t.Helper()
	var senders []uint64
	for range n {
		select {
		case part := <-adapter.restoreSeen:
			senders = append(senders, part.Rows[0].Number)
		case <-time.After(10 * time.Second):
			t.Fatalf("merged %d parts of %d", len(senders), n)
		}
	}
	return senders
}

func nextReport(t *testing.T, adapter *fakeAdapter) RestoreReport {
	t.Helper()
	select {
	case report := <-adapter.restored:
		return report
	case <-time.After(10 * time.Second):
		t.Fatal("no file's restore ended")
		return RestoreReport{}
	}
}

// A restore fetches its file, checks it, and merges its parts in order, one
// at a time, through the adapter, with the connection's known rows; it
// answers with what merged, and reports the file for the stop event.
func TestRestoreMergesAFilesParts(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	commit := time.Unix(1790000000, 0)
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, commit), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12)))

	s.dispatch(request(t, 7, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	require.Equal(t, []uint64{11, 12}, seen(t, adapter, 2))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeRestored, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
	restored := decode[protocol.Restored](t, reply)
	require.Equal(t, uint64(3), restored.Generation)
	require.Equal(t, []protocol.RestoredFile{{
		Digest:      whole.Digest,
		Complete:    true,
		Parts:       2,
		Records:     2,
		Rows:        protocol.RowCounts{Created: 2},
		FirstCommit: commit.UnixNano(),
		Entries:     protocol.EntryNumbers{11, 12},
	}}, restored.Files)

	report := nextReport(t, adapter)
	require.Equal(t, "whole", report.Kind)
	require.Equal(t, "test-base", report.Check)
	require.Equal(t, whole.Digest, report.Digest)
	require.True(t, report.Complete)
	require.Len(t, report.Parts, 2)
	require.Equal(t, commit, report.Parts[1].Committed)
	require.Equal(t, time.Millisecond, report.Parts[1].LockWait, "the part's wait for the cache's lock")
	require.Equal(t, 2*time.Millisecond, report.Parts[1].CommitHold, "and its hold of it")
	require.Equal(t, 6*time.Millisecond, report.Prepare, "the parts' preparations, in all")
	require.Equal(t, 8*time.Millisecond, report.Commit, "and their commits")
	require.Positive(t, report.Decode, "and their decodes")
	require.Equal(t, "test-base whole "+whole.Digest.String(), <-adapter.sourceSeen, "each part's merge names its file")
	require.False(t, report.FetchStarted.IsZero())
	require.False(t, report.Fetched.Before(report.FetchStarted))
	require.Equal(t, 1, files.getsOf("whole"))
}

// A restore says whose answers claims' sessions take before any of its parts
// merges, and records what each set's file answers as of when that file was
// built, which is its latest segment's time. Each file first drops the set's
// answers that are gone.
func TestRestoreRecordsASetsAnswersAsOfEachFilesBuild(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Unix(1790000000, 0)), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	at := func(unix int64) time.Time { return time.Unix(unix, 0).UTC() }
	built := func(unix int64, sender uint64) []byte {
		return setFileWith(t, protocol.SetFileHeader{Pool: dagql.Pool(), Built: at(unix)}, part(sender))
	}
	head := files.add("head", built(100, 11))
	whole := files.addChain(map[string][]byte{"a1": built(200, 12), "a2": built(300, 13)}, "a1", "a2")
	other := files.addChain(map[string][]byte{"b1": built(400, 21), "b2": built(50, 22)}, "b1", "b2")
	unnamed := files.add("c", built(500, 31))
	// The whole of set a opens after its head.
	release := files.gate("a1")

	claims := []protocol.ClaimSets{{Claim: "claim", Sets: []string{"a", "b"}}}
	s.dispatch(request(t, 7, protocol.TypeRestore, protocol.Restore{Claims: claims, Sets: []protocol.RestoreSet{
		{Check: "a", Set: "a", Head: &head, Whole: &whole},
		{Check: "b", Set: "b", Whole: &other},
		{Check: "c", Whole: &unnamed},
	}}))
	require.Len(t, adapter.preferred, 1, "before any file is merged")
	require.Equal(t, claims, <-adapter.preferred)

	require.ElementsMatch(t, []uint64{11, 21, 22, 31}, seen(t, adapter, 4))
	close(release)
	require.Equal(t, []uint64{12, 13}, seen(t, adapter, 2))
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)

	// drain takes what was swept and recorded since it was last called.
	drain := func() (swept []string, recorded []recordedSet) {
		for len(adapter.swept) > 0 {
			swept = append(swept, <-adapter.swept)
		}
		for len(adapter.recorded) > 0 {
			recorded = append(recorded, <-adapter.recorded)
		}
		return swept, recorded
	}
	swept, recorded := drain()
	require.ElementsMatch(t, []string{"a", "a", "b"}, swept, "once for each file")
	require.ElementsMatch(t, []recordedSet{{"a", at(100)}, {"a", at(300)}, {"a", at(300)}, {"b", at(400)}, {"b", at(400)}}, recorded)

	// A later restore's file records as of its own build, whether that is
	// later than what the set recorded before, or earlier.
	for i, file := range []struct {
		head, built int64
	}{{head: 600, built: 700}, {head: 900, built: 800}} {
		id := uint64(10 + 2*i)
		head := files.add(fmt.Sprintf("head%d", i), built(file.head, 41))
		whole := files.add(fmt.Sprintf("whole%d", i), built(file.built, 42))
		for j, set := range []protocol.RestoreSet{{Set: "d", Head: &head}, {Set: "d", Whole: &whole}} {
			s.dispatch(request(t, id+uint64(j), protocol.TypeRestore, protocol.Restore{Sets: []protocol.RestoreSet{set}}))
			seen(t, adapter, 1)
			require.Equal(t, protocol.TypeRestored, conn.next(t).Type)
		}
		swept, recorded := drain()
		require.Equal(t, []string{"d", "d"}, swept)
		require.Equal(t, []recordedSet{{"d", at(file.head)}, {"d", at(file.built)}}, recorded)
	}

	// A restore can name no file, to say the claims' sets alone.
	later := []protocol.ClaimSets{{Claim: "later", Sets: []string{"b"}}}
	s.dispatch(request(t, 8, protocol.TypeRestore, protocol.Restore{Claims: later}))
	require.Equal(t, later, <-adapter.preferred)
	answered := conn.next(t)
	require.Equal(t, protocol.TypeRestored, answered.Type)
	require.Empty(t, decode[protocol.Restored](t, answered).Files)
}

// A set file can be a chain of segments, each a set file of its own, as
// the service publishes a file it built again from the one before: the
// restore fetches every segment, checks each, and merges their parts in
// order as one file's. It answers the chain's digest, and each record's
// entry in the order the chain first carries it, with its complete parts as
// the merge of its last copy left them: a later segment carries a record
// again when it changed.
func TestRestoreMergesAChainsSegmentsInOrder(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		reply := merged(part, time.Now())
		for i := range reply.Values {
			if part.Rows[i].ExpiresAtUnix != 0 {
				// The later copy of 12 lands with a part complete.
				reply.Values[i].Parts = []dagql.PersistedPartAddress{{Part: "fs"}}
			}
		}
		return reply, nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	again := part(12)
	again.Rows[0].ExpiresAtUnix = 1
	whole := files.addChain(map[string][]byte{
		"first":  setFile(t, dagql.Pool(), part(11), part(12)),
		"second": setFile(t, dagql.Pool(), again, part(13)),
	}, "first", "second")

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	require.Equal(t, []uint64{11, 12, 12, 13}, seen(t, adapter, 4), "both segments' parts, in the chain's order")
	file := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.Equal(t, whole.Digest, file.Digest, "the chain's digest names the file")
	require.True(t, file.Complete)
	require.Equal(t, 4, file.Parts)
	require.Equal(t, protocol.EntryNumbers{11, 12, 13}, file.Entries, "each record once, where the chain first carries it")
	complete, err := protocol.UnpackCompleteParts(file.PartsTable, file.CompleteParts)
	require.NoError(t, err)
	require.Equal(t, map[int][]dagql.PersistedPartAddress{1: {{Part: "fs"}}}, complete, "12's complete parts as its later copy's merge left them")
	require.Equal(t, 1, files.getsOf("first"))
	require.Equal(t, 1, files.getsOf("second"))
}

// A chain whose digest isn't its segments' is refused before any part
// merges, as a segment whose bytes aren't its digest's is.
func TestRestoreRefusesAChainNotOfItsSegments(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.addChain(map[string][]byte{
		"first":  setFile(t, dagql.Pool(), part(11)),
		"second": setFile(t, dagql.Pool(), part(12)),
	}, "first", "second")
	whole.Segments = whole.Segments[:1]
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	file := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.False(t, file.Complete)
	require.Contains(t, file.Error, "segments")
	require.Zero(t, file.Parts)
}

// A committed part's fetches ahead, which its header names by record
// ordinal, are planned on the entries its records landed on, to be fetched at
// once. A fetch of a record the part doesn't carry plans nothing.
func TestRestorePlansAPartsFetchesOnItsEntries(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Unix(1790000000, 0)), nil
	}
	s, conn := restoreSession(t, adapter)
	const fs, meta = dagql.PartKey("fs"), dagql.PartKey("meta")
	file := setFile(t, dagql.Pool(), part(11), part(12))
	header, raw, err := protocol.ReadSetFile(file)
	require.NoError(t, err)
	header.Parts[0].Fetch = []protocol.SetFileFetch{{Ordinal: 1, Part: fs}, {Ordinal: 9, Part: fs}}
	header.Parts[1].Fetch = []protocol.SetFileFetch{{Ordinal: 1, Part: meta}}
	var buf bytes.Buffer
	require.NoError(t, protocol.WriteSetFile(&buf, header, raw))
	files := newFileServer(t)
	whole := files.add("whole", buf.Bytes())

	s.dispatch(request(t, 7, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	require.Equal(t, []uint64{11, 12}, seen(t, adapter, 2))
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)
	adapter.plannedMu.Lock()
	defer adapter.plannedMu.Unlock()
	require.Equal(t, []plannedFetchCall{
		{number: 11, part: fs},
		{number: 12, part: meta},
	}, adapter.planned)
}

// A file's next part is decoded while the part before it merges, so that a
// part's merge doesn't wait for its decode after the part before has
// committed; the part's report says how long its merge did wait for it.
func TestRestoreDecodesTheNextPartWhileAPartMerges(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	s, conn := restoreSession(t, adapter)
	decoded := make(chan uint64, 3)
	s.cfg.decode = func(data []byte) (dagql.ValueBundle, error) {
		bundle, err := decodePart(data)
		if err == nil {
			decoded <- bundle.Rows[0].Number
		}
		return bundle, err
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 11 {
			for {
				select {
				case n := <-decoded:
					if n == 12 {
						return merged(part, time.Now()), nil
					}
				case <-time.After(5 * time.Second):
					return dagql.MergeReply{}, errors.New("part 12 wasn't decoded while part 11 merged")
				}
			}
		}
		return merged(part, time.Now()), nil
	}
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
	report := nextReport(t, adapter)
	require.Len(t, report.Parts, 3)
	for i, p := range report.Parts {
		require.Positive(t, p.Decode, "part %d's decode", i)
		require.GreaterOrEqual(t, p.DecodeWait, time.Duration(0), "part %d's wait for it", i)
	}
}

// A file's next part is checked for its merge (Adapter.CheckRestorePart)
// while the part before it merges, after its decode, so that a part's merge
// doesn't wait for the half of its preparation that reads nothing of the
// cache; the part's report says how long the check took.
func TestRestoreChecksTheNextPartWhileAPartMerges(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	checked := make(chan uint64, 3)
	adapter.check = func(part dagql.ValueBundle) error {
		checked <- part.Rows[0].Number
		return nil
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 11 {
			for {
				select {
				case n := <-checked:
					if n == 12 {
						return merged(part, time.Now()), nil
					}
				case <-time.After(5 * time.Second):
					return dagql.MergeReply{}, errors.New("part 12 wasn't checked while part 11 merged")
				}
			}
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
	report := nextReport(t, adapter)
	require.Len(t, report.Parts, 3)
}

// A file's part is decoded while the part before it is checked, so that a
// part's check and the next part's decode don't add up ahead of a merge.
func TestRestoreDecodesAPartWhileThePartBeforeIsChecked(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	s, conn := restoreSession(t, adapter)
	decoded := make(chan uint64, 3)
	s.cfg.decode = func(data []byte) (dagql.ValueBundle, error) {
		bundle, err := decodePart(data)
		if err == nil {
			decoded <- bundle.Rows[0].Number
		}
		return bundle, err
	}
	adapter.check = func(part dagql.ValueBundle) error {
		if part.Rows[0].Number != 12 {
			return nil
		}
		for {
			select {
			case n := <-decoded:
				if n == 13 {
					return nil
				}
			case <-time.After(5 * time.Second):
				return errors.New("part 13 wasn't decoded while part 12 was checked")
			}
		}
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
}

// While a part merges, a file's next parts are decoded and checked as far
// as the restore's budget of encoded bytes allows, not one part each, so a
// run of small parts doesn't leave the merge waiting for the large part after
// it to be decoded and checked.
func TestRestoreChecksPartsAheadAsFarAsItsBudget(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	checked := make(chan uint64, 5)
	adapter.check = func(part dagql.ValueBundle) error {
		checked <- part.Rows[0].Number
		return nil
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 11 {
			for {
				select {
				case n := <-checked:
					if n == 15 {
						return merged(part, time.Now()), nil
					}
				case <-time.After(5 * time.Second):
					return dagql.MergeReply{}, errors.New("part 15 wasn't checked while part 11 merged")
				}
			}
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13), part(14), part(15)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
	report := nextReport(t, adapter)
	require.Len(t, report.Parts, 5)
}

// The parts of a file decoded or checked and not yet merging stay within the
// restore's budget of encoded bytes, so a file of large parts holds no more
// of them at once than the budget's worth.
func TestRestoreDecodesNoFurtherAheadThanItsBudget(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	s, conn := restoreSession(t, adapter)
	data := setFile(t, dagql.Pool(), part(11), part(12), part(13), part(14))
	_, raw, err := protocol.ReadSetFile(data)
	require.NoError(t, err)
	// Room for parts 12 and 13 beside part 11's merge, and not for 14.
	s.cfg.aheadBytes = len(raw[1]) + len(raw[2]) + len(raw[3])/2
	decoded := make(chan uint64, 4)
	s.cfg.decode = func(data []byte) (dagql.ValueBundle, error) {
		bundle, err := decodePart(data)
		if err == nil {
			decoded <- bundle.Rows[0].Number
		}
		return bundle, err
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number != 11 {
			return merged(part, time.Now()), nil
		}
		timeout := time.After(5 * time.Second)
		for n := uint64(0); n != 13; {
			select {
			case n = <-decoded:
			case <-timeout:
				return dagql.MergeReply{}, errors.New("part 13 wasn't decoded while part 11 merged")
			}
		}
		select {
		case n := <-decoded:
			return dagql.MergeReply{}, fmt.Errorf("part %d was decoded past the budget while part 11 merged", n)
		case <-time.After(100 * time.Millisecond):
		}
		return merged(part, time.Now()), nil
	}
	files := newFileServer(t)
	whole := files.add("whole", data)

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
}

// A part larger than the restore's budget is still decoded once no other
// part waits, so a file of large parts lands.
func TestRestoreMergesPartsLargerThanItsBudget(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	s.cfg.aheadBytes = 1
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.Empty(t, restored.Files[0].Error)
	require.True(t, restored.Files[0].Complete)
	require.Equal(t, []uint64{11, 12, 13}, seen(t, adapter, 3))
}

// A part the adapter's check refuses stops its file, as a refused merge
// does, with what merged of it before.
func TestRestoreStopsAtAPartItsCheckRefuses(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.check = func(part dagql.ValueBundle) error {
		if part.Rows[0].Number == 12 {
			return errors.New("refused")
		}
		return nil
	}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	restored := decode[protocol.Restored](t, conn.next(t))
	require.Len(t, restored.Files, 1)
	require.False(t, restored.Files[0].Complete)
	require.Equal(t, "part 1: refused", restored.Files[0].Error)
	require.Equal(t, 1, restored.Files[0].Parts)
}

// A part the cache refuses whole, for held rows it doesn't hold, commits
// nothing, and its file goes on: the parts after it merge, and the file's
// answer and report say it isn't complete and which part was refused. A part
// refused with any other error still stops its file
// (TestRestoreReportsWhatStoppedAFile).
func TestRestoreGoesOnPastARefusedPart(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 12 {
			return dagql.MergeReply{Prepare: 5 * time.Millisecond, Commit: 6 * time.Millisecond}, &RefusedError{Err: errors.New("1 held rows are stale")}
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13), part(14)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	require.Equal(t, []uint64{11, 12, 13, 14}, seen(t, adapter, 4), "every part is merged, the refused one in its place")
	file := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.False(t, file.Complete, "a file with a part refused isn't complete")
	require.Equal(t, 3, file.Parts, "the parts that merged")
	require.Equal(t, 3, file.Records)
	require.Equal(t, "part 1: 1 held rows are stale", file.Error)
	require.Empty(t, file.Entries, "the answer of a file that isn't complete names no entries")

	report := nextReport(t, adapter)
	require.False(t, report.Complete)
	require.Equal(t, file.Error, report.Error)
	require.Len(t, report.Parts, 3, "the report has the parts that merged")
	// merged's parts took 3 ms to prepare and 4 ms to commit each.
	require.Equal(t, 3*3*time.Millisecond+5*time.Millisecond, report.Prepare, "the refused part's time counts in the file's")
	require.Equal(t, 3*4*time.Millisecond+6*time.Millisecond, report.Commit)
}

// A head's turns go on past a part the cache refused, as a whole's merge
// does: each head's next part merges in its turn, and the head's answer says
// which part was refused.
func TestRestoreGoesOnPastARefusedPartOfAHead(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		switch part.Rows[0].Number {
		case 1:
			<-release
		case 12:
			return dagql.MergeReply{}, &RefusedError{Err: errors.New("2 held rows are stale")}
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	headZ := files.add("headZ", setFile(t, dagql.Pool(), part(1)))
	headA := files.add("headA", setFile(t, dagql.Pool(), part(11), part(12), part(13)))
	headB := files.add("headB", setFile(t, dagql.Pool(), part(21), part(22)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("z", &headZ, nil)))
	require.Equal(t, []uint64{1}, seen(t, adapter, 1))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	require.Eventually(t, func() bool { return downloaded(s.restorer, headA.Digest, headB.Digest) }, 10*time.Second, time.Millisecond)
	released.Do(func() { close(release) })
	require.Equal(t, []uint64{11, 21, 12, 22, 13}, seen(t, adapter, 5), "each head's next part in turn, the refused one in its place")
	replies := map[uint64]protocol.RestoredFile{}
	for range 3 {
		reply := conn.next(t)
		replies[reply.Re] = decode[protocol.Restored](t, reply).Files[0]
	}
	require.True(t, replies[3].Complete, "the other head is complete")
	require.False(t, replies[2].Complete)
	require.Equal(t, 2, replies[2].Parts)
	require.Equal(t, "part 1: 2 held rows are stale", replies[2].Error)
}

// A file that went on past a refused part stops at an error of another kind,
// and its error names both.
func TestRestoreNamesTheRefusedPartsBeforeAnErrorThatStopsAFile(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		switch part.Rows[0].Number {
		case 11:
			return dagql.MergeReply{}, &RefusedError{Err: errors.New("1 held rows are stale")}
		case 13:
			return dagql.MergeReply{}, errors.New("boom")
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12), part(13), part(14)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	file := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.False(t, file.Complete)
	require.Equal(t, 1, file.Parts)
	require.Equal(t, "part 2: boom (after part 0: 1 held rows are stale)", file.Error)
	require.Equal(t, []uint64{11, 12, 13}, seen(t, adapter, 3), "no part after the one that stopped it merges")
}

// A file left as its connection ends, after one of its parts was refused,
// names the refusal in its error, as one that stops at another error does:
// no later turn of the file ends it, and the stop event has only that error.
func TestRestoreNamesTheRefusedPartsOfAFileLeftWhenItsConnectionEnds(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(ctx context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		switch part.Rows[0].Number {
		case 1:
			<-release
		case 11:
			return dagql.MergeReply{}, &RefusedError{Err: errors.New("1 held rows are stale")}
		case 21:
			<-ctx.Done()
			return dagql.MergeReply{}, context.Cause(ctx)
		}
		return merged(part, time.Now()), nil
	}
	s, _ := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	headZ := files.add("headZ", setFile(t, dagql.Pool(), part(1)))
	headA := files.add("headA", setFile(t, dagql.Pool(), part(11), part(12), part(13)))
	headB := files.add("headB", setFile(t, dagql.Pool(), part(21), part(22)))

	// headZ's merge holds the lane until headA and headB have downloaded.
	// Then headA's first part is refused, and headB's first part waits for
	// the connection's end, which comes before headA's turn does.
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("z", &headZ, nil)))
	require.Equal(t, []uint64{1}, seen(t, adapter, 1))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	require.Eventually(t, func() bool { return downloaded(s.restorer, headA.Digest, headB.Digest) }, 10*time.Second, time.Millisecond)
	released.Do(func() { close(release) })
	require.Equal(t, []uint64{11, 21}, seen(t, adapter, 2), "headA's first part is refused, then headB's merge waits")
	s.cancel(errors.New("gone"))
	reports := map[string]RestoreReport{}
	for range 3 {
		report := nextReport(t, adapter)
		reports[report.Check] = report
	}
	left := reports["a"]
	require.Empty(t, left.Parts, "no part of headA merged")
	require.Equal(t, errRestoreConnectionEnded.Error()+" (after part 0: 1 held rows are stale)", left.Error)
}

// The rows a part lands on join the connection's known rows, as a merge's
// do: the adapter is given the session's.
func TestRestoreUsesTheConnectionsKnownRows(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	knownSeen := make(chan *dagql.KnownRows, 1)
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, known *dagql.KnownRows) (dagql.MergeReply, error) {
		knownSeen <- known
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	head := files.add("head", setFile(t, dagql.Pool(), part(1)))
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", &head, nil)))
	require.Same(t, s.known, <-knownSeen)
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)
}

// A part's layers get their download addresses from the file's table: a
// layer its chain stores in a pack the pack's, on that chain, and any other
// its blob's, in the bundle's; one the table lacks is left for renewal.
func TestRestoreFillsAddressesFromTheTable(t *testing.T) {
	t.Parallel()
	alone := snapshots.ExportLayer{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerZstd, Digest: digest.FromString("alone"), Size: 10}}
	packed := snapshots.ExportLayer{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerZstd, Digest: digest.FromString("packed"), Size: 20}}
	unsigned := snapshots.ExportLayer{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerZstd, Digest: digest.FromString("unsigned"), Size: 30}}
	pack := digest.FromString("pack")
	bundle := part(5)
	bundle.Outputs = []dagql.TransferredOutput{{
		Ordinal: 1,
		Address: dagql.PersistedPartAddress{OutputPath: dagql.PersistedRefPath{}.Field("rootfs"), Part: "fs"},
		State:   "complete",
		Chain: &dagql.OfferedChain{
			Layers:     []snapshots.ExportLayer{alone, packed, unsigned},
			Packs:      map[digest.Digest]digest.Digest{packed.Descriptor.Digest: pack},
			RenewalKey: "5/fs",
		},
	}}
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	file := files.add("whole", setFile(t, dagql.Pool(), bundle))
	file.Table = protocol.AddressTable{
		Blobs: map[digest.Digest]dagql.BlobAddress{alone.Descriptor.Digest: {URL: "https://blobs/alone", ExpiresAtUnix: 1790003600}},
		Packs: map[digest.Digest]dagql.BlobAddress{pack: {URL: "https://blobs/pack", ExpiresAtUnix: 1790003600}},
	}
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	got := <-adapter.restoreSeen
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)

	require.Equal(t, map[digest.Digest]dagql.BlobAddress{alone.Descriptor.Digest: {URL: "https://blobs/alone", ExpiresAtUnix: 1790003600}}, got.Addresses)
	chain := got.Outputs[0].Chain
	require.Equal(t, map[digest.Digest]dagql.BlobAddress{packed.Descriptor.Digest: {URL: "https://blobs/pack", ExpiresAtUnix: 1790003600}}, chain.Addresses)
	require.Equal(t, "5/fs", chain.RenewalKey)
	require.Len(t, got.Outputs[0].Layers, 3, "the part names its layers by place, as a merge's body does")
}

// A part whose chain names a layer the table lists as gone (a blob, or the
// pack a chain stores it in) is sent as a pending output with no chain, which
// attaches no offer: the part has no source, so the engine makes it itself,
// as it does for a value its cache lost, instead of asking the service for a
// layer it has told the engine is gone. The output keeps its owner, which
// holds the rows it names in the records' closure. A chain without a gone
// layer keeps its addresses and its key. A prefix output takes the layers it
// names from its chain, so it is judged by those alone: one whose layers are
// all there keeps its key when the chain it names is gone, and one that names
// a gone layer has no chain.
func TestRestoreLeavesPartsOfGoneLayersWithoutAnOffer(t *testing.T) {
	t.Parallel()
	layer := func(name string) snapshots.ExportLayer {
		return snapshots.ExportLayer{Descriptor: ocispecs.Descriptor{MediaType: ocispecs.MediaTypeImageLayerZstd, Digest: digest.FromString(name), Size: 10}}
	}
	base, lost, packedLost, sound, packedSound := layer("base"), layer("lost"), layer("packed-lost"), layer("sound"), layer("packed-sound")
	lostPack, soundPack := digest.FromString("lost-pack"), digest.FromString("sound-pack")
	address := func(name string) dagql.PersistedPartAddress {
		return dagql.PersistedPartAddress{OutputPath: dagql.PersistedRefPath{}.Field("rootfs"), Part: dagql.PartKey(name)}
	}
	chainOf := func(key string, packs map[digest.Digest]digest.Digest, layers ...snapshots.ExportLayer) *dagql.OfferedChain {
		return &dagql.OfferedChain{Layers: layers, Packs: packs, RenewalKey: key}
	}
	owner := func(dependency uint64) *dagql.PersistedOfferOwner {
		return &dagql.PersistedOfferOwner{DependencyIDs: []uint64{dependency}}
	}
	value := &protocol.PartValue{Record: json.RawMessage(`{"path":"/fs"}`)}
	bundle := part(5)
	bundle.Outputs = []dagql.TransferredOutput{
		{Ordinal: 1, Address: address("names-gone-blob"), State: "completed", Value: value, Owner: owner(11), Chain: chainOf("1/gone-blob", nil, base, lost)},
		{Ordinal: 1, Address: address("prefix-before-gone-blob"), State: "completed", Value: value, Owner: owner(12), Prefix: &dagql.ChainPrefix{Ordinal: 1, Address: address("names-gone-blob"), Layers: 1}},
		{Ordinal: 1, Address: address("prefix-of-gone-blob"), State: "completed", Value: value, Owner: owner(13), Prefix: &dagql.ChainPrefix{Ordinal: 1, Address: address("names-gone-blob"), Layers: 2}},
		{Ordinal: 1, Address: address("names-gone-pack"), State: "completed", Value: value, Owner: owner(14), Chain: chainOf("1/gone-pack", map[digest.Digest]digest.Digest{packedLost.Descriptor.Digest: lostPack}, base, packedLost)},
		{Ordinal: 1, Address: address("sound"), State: "completed", Value: value, Owner: owner(15), Chain: chainOf("1/sound", nil, base, sound)},
		{Ordinal: 1, Address: address("sound-pack"), State: "completed", Value: value, Owner: owner(16), Chain: chainOf("1/sound-pack", map[digest.Digest]digest.Digest{packedSound.Descriptor.Digest: soundPack}, base, packedSound)},
	}
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	file := files.add("whole", setFile(t, dagql.Pool(), bundle))
	signed := func(name string) dagql.BlobAddress {
		return dagql.BlobAddress{URL: "https://blobs/" + name, ExpiresAtUnix: 1790003600}
	}
	file.Table = protocol.AddressTable{
		Blobs: map[digest.Digest]dagql.BlobAddress{base.Descriptor.Digest: signed("base"), sound.Descriptor.Digest: signed("sound")},
		Packs: map[digest.Digest]dagql.BlobAddress{soundPack: signed("sound-pack")},
		Gone:  protocol.GoneObjects{Blobs: []digest.Digest{lost.Descriptor.Digest}, Packs: []digest.Digest{lostPack}},
	}
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	got := <-adapter.restoreSeen
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)
	require.Equal(t, 3, nextReport(t, adapter).GoneOutputs, "the chain naming the gone blob, its prefix that names it, and the chain naming the gone pack")

	// No output is dropped, and the merge reads each one's chain with its
	// prefixes resolved.
	require.Len(t, got.Outputs, 6)
	resolved := got
	resolved.Outputs = slices.Clone(got.Outputs)
	require.NoError(t, protocol.ResolveChainPrefixes(&resolved))
	outputs := map[dagql.PartKey]dagql.TransferredOutput{}
	for _, out := range resolved.Outputs {
		outputs[out.Address.Part] = out
	}
	require.Len(t, outputs, 6)

	for name, dependency := range map[dagql.PartKey]uint64{"names-gone-blob": 11, "prefix-of-gone-blob": 13, "names-gone-pack": 14} {
		out := outputs[name]
		require.Equal(t, "pending", out.State, "%s: a part its producer knows has no source", name)
		require.Nil(t, out.Chain, "%s: nothing to read or renew its layers by", name)
		require.Nil(t, out.Value, "%s", name)
		require.Nil(t, out.Layers, "%s", name)
		require.Nil(t, out.Prefix, "%s", name)
		require.Equal(t, owner(dependency), out.Owner, "%s: its owner keeps the rows it names in the closure", name)
	}
	require.Equal(t, "1/sound", outputs["sound"].Chain.RenewalKey)
	require.Equal(t, "completed", outputs["sound"].State)
	require.Equal(t, map[digest.Digest]dagql.BlobAddress{base.Descriptor.Digest: signed("base"), sound.Descriptor.Digest: signed("sound")}, outputs["sound"].Chain.Addresses)
	require.Equal(t, "1/sound-pack", outputs["sound-pack"].Chain.RenewalKey)
	require.Equal(t, map[digest.Digest]dagql.BlobAddress{base.Descriptor.Digest: signed("base"), packedSound.Descriptor.Digest: signed("sound-pack")}, outputs["sound-pack"].Chain.Addresses)

	before := outputs["prefix-before-gone-blob"]
	require.Equal(t, "completed", before.State)
	require.Equal(t, owner(12), before.Owner)
	require.Equal(t, "1/gone-blob", before.Chain.RenewalKey, "its layers are all there, so the chain it names being gone costs it nothing")
	require.Len(t, before.Chain.Layers, 1)
	require.Equal(t, base.Descriptor.Digest, before.Chain.Layers[0].Descriptor.Digest)
	require.Equal(t, map[digest.Digest]dagql.BlobAddress{base.Descriptor.Digest: signed("base")}, before.Chain.Addresses)
}

// Heads merge on a lane of their own, and each whole on a lane of its own:
// two claims' heads, offered together with their wholes, both commit while
// the first whole is still merging, and so does the second whole, and the
// head of a claim that arrives meanwhile.
func TestRestoreMergesHeadsBesideWholes(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 101 {
			<-release
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	// A failing check leaves no merge waiting, before the session's
	// cleanup waits for its merges.
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	headA := files.add("headA", setFile(t, dagql.Pool(), part(1)))
	wholeA := files.add("wholeA", setFile(t, dagql.Pool(), part(101), part(102)))
	headB := files.add("headB", setFile(t, dagql.Pool(), part(2)))
	wholeB := files.add("wholeB", setFile(t, dagql.Pool(), part(201)))
	headC := files.add("headC", setFile(t, dagql.Pool(), part(3), part(4)))

	// Two claims offered together, each head then whole.
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("a", nil, &wholeA)))
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	s.dispatch(request(t, 4, protocol.TypeRestore, restoreOf("b", nil, &wholeB)))
	// Which head merges first is whichever downloads first: the order among
	// heads downloaded is TestRestoreMergesHeadsPartByPartInTurn's.
	got := seen(t, adapter, 4)
	require.ElementsMatch(t, []uint64{1, 2, 101, 201}, got, "both heads, and wholeB, merge while wholeA's first part is merging")
	answered := []uint64{conn.next(t).Re, conn.next(t).Re, conn.next(t).Re}
	require.ElementsMatch(t, []uint64{1, 3, 4}, answered)

	// A claim that arrives while wholeA is still merging.
	s.dispatch(request(t, 5, protocol.TypeRestore, restoreOf("c", &headC, nil)))
	require.Equal(t, []uint64{3, 4}, seen(t, adapter, 2))
	require.Equal(t, uint64(5), conn.next(t).Re)
	conn.none(t)

	released.Do(func() { close(release) })
	require.Equal(t, []uint64{102}, seen(t, adapter, 1))
	require.Equal(t, uint64(2), conn.next(t).Re)
}

// downloaded reports whether r holds a head of each digest, its download
// ended.
func downloaded(r *restorer, heads ...digest.Digest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, f := range r.heads {
		if !slices.Contains(heads, f.file.Digest) {
			continue
		}
		select {
		case <-f.fetched:
			n++
		default:
		}
	}
	return n == len(heads)
}

// Heads merge part by part in turn: every head's first part, which carries
// what its check's run asks for first, merges before any head's second, and
// among heads that have merged as many parts the earliest to arrive goes
// first. Here two claims are offered together, as an engine's first claims
// are, and headA's three parts don't hold up headB's first.
func TestRestoreMergesHeadsPartByPartInTurn(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 1 {
			<-release
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	headZ := files.add("headZ", setFile(t, dagql.Pool(), part(1)))
	headA := files.add("headA", setFile(t, dagql.Pool(), part(11), part(12), part(13)))
	headB := files.add("headB", setFile(t, dagql.Pool(), part(21), part(22)))

	// headZ's merge holds the lane until headA and headB have both
	// downloaded.
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("z", &headZ, nil)))
	require.Equal(t, []uint64{1}, seen(t, adapter, 1))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	require.Eventually(t, func() bool { return downloaded(s.restorer, headA.Digest, headB.Digest) }, 10*time.Second, time.Millisecond)
	released.Do(func() { close(release) })
	require.Equal(t, []uint64{11, 21, 12, 22, 13}, seen(t, adapter, 5), "each head's next part in turn, headA first among equals")
	require.Equal(t, uint64(1), conn.next(t).Re)
	require.Equal(t, uint64(3), conn.next(t).Re, "headB, done first, is answered first")
	require.Equal(t, uint64(2), conn.next(t).Re)
}

// withRoles gives a file's segments their roles, in order.
func withRoles(file *protocol.SetFile, roles ...protocol.SetFileRole) {
	for i, role := range roles {
		file.Segments[i].Role = role
	}
}

// A head's lead, what a later build adds to its first part, merges in the
// turn of the first part's last part, so that a head's first part lands in
// its first turns whatever else its file holds, and the head's report and
// answer say when it landed. Here headA is a chain of its first part, its
// lead and its rest, and headB's second part waits for headA's whole first
// part, lead included.
func TestRestoreMergesAHeadsLeadInTheTurnOfItsFirstPart(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	var mu sync.Mutex
	commits := map[uint64]int64{}
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 1 {
			<-release
		}
		at := time.Now()
		mu.Lock()
		commits[part.Rows[0].Number] = at.UnixNano()
		mu.Unlock()
		return merged(part, at), nil
	}
	s, conn := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	pool := dagql.Pool()
	headZ := files.add("headZ", setFile(t, pool, part(1)))
	headA := files.addChain(map[string][]byte{
		"firstA": setFile(t, pool, part(11), part(12)),
		"leadA":  setFile(t, pool, part(13)),
		"restA":  setFile(t, pool, part(14)),
	}, "firstA", "leadA", "restA")
	withRoles(&headA, protocol.SetFileFirst, protocol.SetFileLead, "")
	headB := files.addChain(map[string][]byte{
		"firstB": setFile(t, pool, part(21)),
		"restB":  setFile(t, pool, part(22)),
	}, "firstB", "restB")
	withRoles(&headB, protocol.SetFileFirst, "")

	// headZ's merge holds the lane until headA and headB have both
	// downloaded.
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("z", &headZ, nil)))
	require.Equal(t, []uint64{1}, seen(t, adapter, 1))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	require.Eventually(t, func() bool { return downloaded(s.restorer, headA.Digest, headB.Digest) }, 10*time.Second, time.Millisecond)
	released.Do(func() { close(release) })
	require.Equal(t, []uint64{11, 21, 12, 13, 22, 14}, seen(t, adapter, 6), "headA's lead in the turn of its first part's last part, before headB's second part")

	reports := map[string]RestoreReport{}
	for range 3 {
		report := nextReport(t, adapter)
		reports[report.Check] = report
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, commits[13], reports["a"].FirstPart.UnixNano(), "headA's first part landed with its lead")
	require.Equal(t, commits[21], reports["b"].FirstPart.UnixNano(), "headB's first part is its first segment")
	require.True(t, reports["z"].FirstPart.IsZero(), "a file with no first part reports none")
	answers := map[uint64]protocol.RestoredFile{}
	for range 3 {
		env := conn.next(t)
		answers[env.Re] = decode[protocol.Restored](t, env).Files[0]
	}
	require.Equal(t, commits[13], answers[2].FirstPart)
	require.Equal(t, commits[21], answers[3].FirstPart)
	require.Zero(t, answers[1].FirstPart)
}

// A head still downloading holds up no other head: the lane merges the
// heads it has, and a later head's first part goes once it has downloaded.
func TestRestoreHeadDoesntWaitForAnotherHeadsDownload(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	headA := files.add("headA", setFile(t, dagql.Pool(), part(11), part(12), part(13)))
	headB := files.add("headB", setFile(t, dagql.Pool(), part(21), part(22)))
	gate := files.gate("headB")

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", &headA, nil)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("b", &headB, nil)))
	require.Equal(t, []uint64{11, 12, 13}, seen(t, adapter, 3), "headA's parts while headB downloads")
	require.Equal(t, uint64(1), conn.next(t).Re)
	close(gate)
	require.Equal(t, []uint64{21, 22}, seen(t, adapter, 2))
	require.Equal(t, uint64(2), conn.next(t).Re)
}

// Two wholes whose parts merge in turn, one of each file after the other,
// each answer with their own records' entries, complete: a whole's reply is
// built from its own parts' merges alone, on its own lane.
func TestRestoreRepliesWithEachWholesOwnEntriesWhenTheyInterleave(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	// Each part merges once the one before it in turn has.
	turns := []uint64{11, 21, 12, 22}
	done := map[uint64]chan struct{}{}
	for _, sender := range turns {
		done[sender] = make(chan struct{})
	}
	var mu sync.Mutex
	var order []uint64
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		sender := part.Rows[0].Number
		if i := slices.Index(turns, sender); i > 0 {
			select {
			case <-done[turns[i-1]]:
			case <-time.After(10 * time.Second):
				return dagql.MergeReply{}, fmt.Errorf("part %d's turn never came", sender)
			}
		}
		defer close(done[sender])
		mu.Lock()
		order = append(order, sender)
		mu.Unlock()
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	wholeA := files.add("wholeA", setFile(t, dagql.Pool(), part(11), part(12)))
	wholeB := files.add("wholeB", setFile(t, dagql.Pool(), part(21), part(22)))
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", nil, &wholeA)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("b", nil, &wholeB)))
	replies := map[uint64]protocol.RestoredFile{}
	for range 2 {
		reply := conn.next(t)
		replies[reply.Re] = decode[protocol.Restored](t, reply).Files[0]
	}
	mu.Lock()
	require.Equal(t, turns, order, "the files' parts merged in turn")
	mu.Unlock()
	for re, want := range map[uint64]protocol.EntryNumbers{1: {11, 12}, 2: {21, 22}} {
		file := replies[re]
		require.True(t, file.Complete, "restore %d is complete", re)
		require.Equal(t, 2, file.Parts)
		require.Equal(t, want, file.Entries, "restore %d names its own records' entries", re)
	}
}

// A whole whose download hasn't finished doesn't hold up a head that
// arrives meanwhile.
func TestRestoreHeadDoesntWaitForAWholesDownload(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(1)))
	gate := files.gate("whole")
	head := files.add("head", setFile(t, dagql.Pool(), part(2)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", nil, &whole)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("b", &head, nil)))
	require.Equal(t, []uint64{2}, seen(t, adapter, 1))
	require.Equal(t, uint64(2), conn.next(t).Re)
	close(gate)
	require.Equal(t, []uint64{1}, seen(t, adapter, 1))
	require.Equal(t, uint64(1), conn.next(t).Re)
}

// Nothing in a restore fails it: a file that can't be fetched, isn't the
// file named, is of another bundle version, or has a part that doesn't
// decode or merge is answered with the error that stopped it and what
// merged before, and the next restore goes on.
func TestRestoreReportsWhatStoppedAFile(t *testing.T) {
	t.Parallel()
	good := setFile(t, dagql.Pool(), part(1), part(2), part(3))
	for _, tc := range []struct {
		name  string
		file  func(*fileServer) protocol.SetFile
		parts int
		err   string
	}{
		{"missing", func(fs *fileServer) protocol.SetFile {
			file := fs.add("missing", good)
			fs.mu.Lock()
			delete(fs.files, "missing")
			fs.mu.Unlock()
			return file
		}, 0, "404"},
		{"other bytes", func(fs *fileServer) protocol.SetFile {
			file := fs.add("other", good)
			file.Segments[0].Digest = digest.FromString("another file")
			file.Digest = protocol.SetFileChain(file.Segments[0].Digest)
			return file
		}, 0, "the bytes don't match the segment's digest"},
		{"short", func(fs *fileServer) protocol.SetFile {
			file := fs.add("short", good)
			file.Segments[0].Size++
			return file
		}, 0, "bytes, the restore says"},
		{"another bundle version", func(fs *fileServer) protocol.SetFile {
			return fs.add("bundles", setFile(t, engine.Version+"+r"+strconv.Itoa(dagql.ValueBundleVersion+1), part(1)))
		}, 0, "this engine's is"},
		{"another engine version", func(fs *fileServer) protocol.SetFile {
			return fs.add("engines", setFile(t, "v0.0.1+r"+strconv.Itoa(dagql.ValueBundleVersion), part(1)))
		}, 0, "this engine's is"},
		{"undecodable part", func(fs *fileServer) protocol.SetFile {
			data := setFile(t, dagql.Pool(), part(1), part(2))
			data[len(data)-3] ^= 0xff
			return fs.add("corrupt", data)
		}, 1, "part 1"},
		{"refused part", func(fs *fileServer) protocol.SetFile {
			return fs.add("refused", good)
		}, 1, "part 1: refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter()
			adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
				if part.Rows[0].Number == 2 {
					return dagql.MergeReply{}, errors.New("refused")
				}
				return merged(part, time.Now()), nil
			}
			s, conn := restoreSession(t, adapter)
			files := newFileServer(t)
			bad := tc.file(files)
			next := files.add("next", setFile(t, dagql.Pool(), part(9)))

			s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &bad)))
			s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("d", nil, &next)))
			// Each whole merges on a lane of its own, so either may end
			// first.
			replies := map[uint64]protocol.Envelope{}
			for range 2 {
				reply := conn.next(t)
				replies[reply.Re] = reply
			}
			reply := replies[1]
			require.Equal(t, protocol.TypeRestored, reply.Type, "a failed file is answered, not refused")
			file := decode[protocol.Restored](t, reply).Files[0]
			require.False(t, file.Complete)
			require.Equal(t, tc.parts, file.Parts)
			require.Contains(t, file.Error, tc.err)
			reports := map[digest.Digest]RestoreReport{}
			for range 2 {
				report := nextReport(t, adapter)
				reports[report.Digest] = report
			}
			report := reports[bad.Digest]
			require.Equal(t, file.Error, report.Error)
			require.Len(t, report.Parts, tc.parts)

			require.True(t, decode[protocol.Restored](t, replies[2]).Files[0].Complete, "the next restore goes on")
		})
	}
}

// A download the store stops sending is given up after the idle bound, as
// a part's read is, and reported.
func TestRestoreGivesUpAStalledDownload(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	s, conn := restoreSession(t, adapter)
	s.cfg.getFile = getSetFile(&http.Client{}, 50*time.Millisecond)
	files := newFileServer(t)
	file := files.add("stalled", setFile(t, dagql.Pool(), part(1)))
	files.gate("stalled")
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	got := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.False(t, got.Complete)
	require.Contains(t, got.Error, "stopped sending")
}

// A file this engine process merged whole is answered at once, with no
// download, on this connection or a later one, with the entries its merge
// answered, and each hello names it.
func TestRestoreOfAFileMergedWholeDoesNothing(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	file := files.add("whole", setFile(t, dagql.Pool(), part(1)))
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	require.True(t, decode[protocol.Restored](t, conn.next(t)).Files[0].Complete)
	nextReport(t, adapter)

	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("c", nil, &file)))
	again := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.Equal(t, protocol.RestoredFile{Digest: file.Digest, Complete: true, Already: true, Entries: protocol.EntryNumbers{1}}, again)
	require.True(t, nextReport(t, adapter).Already)
	require.Equal(t, 1, files.getsOf("whole"))

	// A later connection of the same process says so in its hello.
	next := newSession(t.Context(), newRecordingConn(), adapter, s.cfg)
	t.Cleanup(next.close)
	go func() { _, _ = next.serve() }()
	hello := next.conn.(*recordingConn).next(t)
	require.Equal(t, []digest.Digest{file.Digest}, decode[protocol.Hello](t, hello).Restored)
}

// A file this engine process merged whole, offered again on a later
// connection, is answered already, with the entries and complete parts its
// first merge noted, and isn't fetched or merged again. The service offers
// such a file again only when it never read the first answer, as when the
// connection dropped before it did: without the entries it can't hold the
// file's records by file, and holdings built on them look incomplete.
func TestRestoreOfAFileMergedWholeOnAnEarlierConnectionAnswersItsEntries(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		reply := merged(part, time.Now())
		for i := range reply.Values {
			reply.Values[i].Number *= 10
			if part.Rows[0].Number == 2 {
				reply.Values[i].Parts = []dagql.PersistedPartAddress{{Part: "metadata"}}
			}
		}
		// The second part's record lands on an entry of another run.
		if part.Rows[0].Number == 2 {
			reply.Values[0].Other, reply.Values[0].V = true, "xxh3:4567"
			reply.Values[0].Name.Was = "xxh3:89ab"
		}
		// Each part's merge has an entry of the engine's take a run.
		reply.Adopted = []dagql.Adoption{{Number: 100 + part.Rows[0].Number, Value: "xxh3:0123"}}
		return reply, nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	file := files.add("whole", setFile(t, dagql.Pool(), part(1), part(2)))
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	first := decode[protocol.Restored](t, conn.next(t)).Files[0]
	require.True(t, first.Complete)
	require.Equal(t, protocol.EntryNumbers{10, 20}, first.Entries)
	adopted := []dagql.Adoption{{Number: 101, Value: "xxh3:0123"}, {Number: 102, Value: "xxh3:0123"}}
	require.Equal(t, adopted, first.Adopted)
	others := []protocol.OtherValue{{Number: 20, EntryName: protocol.EntryName{Value: "xxh3:4567", Was: "xxh3:89ab"}}}
	require.Equal(t, others, first.Others)
	nextReport(t, adapter)

	// The connection drops before the service reads that answer. The same
	// process connects again, and is offered the file again.
	s.close()
	nextConn := newRecordingConn()
	next := newSession(t.Context(), nextConn, adapter, s.cfg)
	t.Cleanup(next.close)
	next.go_(next.restorer.run)
	next.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &file)))
	again := decode[protocol.Restored](t, nextConn.next(t)).Files[0]
	require.True(t, again.Complete)
	require.True(t, again.Already)
	require.Equal(t, first.Entries, again.Entries, "the entries its first merge noted")
	require.Equal(t, first.PartsTable, again.PartsTable)
	require.Equal(t, first.CompleteParts, again.CompleteParts, "and their complete parts")
	require.Equal(t, adopted, again.Adopted, "and the entries that took runs, which the service may not have read of")
	require.Equal(t, others, again.Others, "and those that may not hold the file's values")
	complete, err := protocol.UnpackCompleteParts(again.PartsTable, again.CompleteParts)
	require.NoError(t, err)
	require.Equal(t, map[int][]dagql.PersistedPartAddress{1: {{Part: "metadata"}}}, complete)
	require.Zero(t, again.Parts, "nothing merged this time")
	require.Zero(t, again.Records)
	require.True(t, nextReport(t, adapter).Already)
	require.Equal(t, 1, files.getsOf("whole"), "not fetched again")
}

// A part counts the lookups that missed before it committed and that it
// would have served, as the adapter finds them on the entries it landed
// on, with the longest and shortest time from a miss to the commit.
func TestRestoreCountsLateMisses(t *testing.T) {
	t.Parallel()
	commit := time.Unix(1790000000, 0)
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, commit), nil
	}
	type lateCall struct {
		before  time.Time
		entries map[uint64]struct{}
	}
	calls := make(chan lateCall, 4)
	adapter.late = func(before time.Time, entries map[uint64]struct{}) []dagql.RemoteMiss {
		calls <- lateCall{before, entries}
		if _, ok := entries[1]; !ok {
			return nil
		}
		return []dagql.RemoteMiss{{Recipe: "xxh3:1", At: commit.Add(-3 * time.Second)}, {Recipe: "xxh3:2", At: commit.Add(-time.Second)}}
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	head := files.add("head", setFile(t, dagql.Pool(), part(1), part(2)))
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", &head, nil)))
	require.Equal(t, protocol.TypeRestored, conn.next(t).Type)
	first := <-calls
	require.Equal(t, commit, first.before)
	require.Equal(t, map[uint64]struct{}{1: {}}, first.entries)
	report := nextReport(t, adapter)
	for i := range report.Parts {
		require.Positive(t, report.Parts[i].Decode)
		require.GreaterOrEqual(t, report.Parts[i].DecodeWait, time.Duration(0))
		require.GreaterOrEqual(t, report.Parts[i].Precheck, time.Duration(0))
		report.Parts[i].Decode, report.Parts[i].DecodeWait, report.Parts[i].Precheck = 0, 0, 0
	}
	require.Equal(t, RestoredPartReport{Records: 1, Committed: commit, Late: 2, WorstLate: 3 * time.Second, LeastLate: time.Second, LockWait: time.Millisecond, CommitHold: 2 * time.Millisecond, Prepare: 3 * time.Millisecond, Commit: 4 * time.Millisecond}, report.Parts[0])
	require.Equal(t, RestoredPartReport{Records: 1, Committed: commit, LockWait: time.Millisecond, CommitHold: 2 * time.Millisecond, Prepare: 3 * time.Millisecond, Commit: 4 * time.Millisecond}, report.Parts[1])
}

// A restore whose connection ends stops: what merged stays, the file is
// reported with why it stopped, and no answer goes.
func TestRestoreStopsWithItsConnection(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(ctx context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 2 {
			<-ctx.Done()
			return dagql.MergeReply{}, context.Cause(ctx)
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(1), part(2), part(3)))
	// Another whole, still downloading when the connection ends.
	queued := files.add("queued", setFile(t, dagql.Pool(), part(4)))
	files.gate("queued")
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &whole)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("d", nil, &queued)))
	require.Equal(t, []uint64{1, 2}, seen(t, adapter, 2))
	s.cancel(errors.New("gone"))
	reports := map[digest.Digest]RestoreReport{}
	for range 2 {
		report := nextReport(t, adapter)
		reports[report.Digest] = report
	}
	stopped := reports[whole.Digest]
	require.Len(t, stopped.Parts, 1, "the part that merged stays")
	require.False(t, stopped.Complete)
	require.NotNil(t, stopped.Window, "a file that ended has its window")
	left := reports[queued.Digest]
	require.Equal(t, errRestoreConnectionEnded.Error(), left.Error)
	require.Nil(t, left.Window, "a file left as its connection ended has none")
	require.False(t, left.Ended.Before(stopped.Ended), "and ended after")
	conn.none(t)
	require.NotContains(t, s.cfg.restored.list(), whole.Digest, "a later hello doesn't name it merged")
	require.Zero(t, adapter.landing.Load(), "no whole is left landing")
	// A restore that arrives once the connection's end abandoned the files
	// left is queued no more: nothing would end its whole's landing.
	late := files.add("late", setFile(t, dagql.Pool(), part(5)))
	s.restorer.handleRestore(request(t, 3, protocol.TypeRestore, restoreOf("e", nil, &late)))
	require.Zero(t, adapter.landing.Load(), "no whole is left landing")
}

// setFileOf is a set file of the parts with their header entries' unretained
// roots, as the service cuts a root's closure into parts of its own.
func setFileOf(t *testing.T, parts []dagql.ValueBundle, unretained [][]dagql.TransferOrdinal) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer enc.Close()
	header := protocol.SetFileHeader{Pool: dagql.Pool()}
	var raw [][]byte
	var encoded bytes.Buffer
	for i, part := range parts {
		data, entry, err := protocol.EncodeSetFilePart(enc, &encoded, part)
		require.NoError(t, err)
		entry.Unretained = unretained[i]
		raw = append(raw, data)
		header.Parts = append(header.Parts, entry)
	}
	var buf bytes.Buffer
	require.NoError(t, protocol.WriteSetFile(&buf, header, raw))
	return buf.Bytes()
}

// Each part is merged with the roots its header entry leaves unretained,
// and the hold each committed part's merge took is released only when the
// file ends: after its last part, whether the file completed, a part
// stopped it, or the connection ended, so that a later part's held rows
// find an earlier part's records.
func TestRestoreHoldsEachPartUntilTheFileEnds(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"completed", "stopped", "disconnected"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter()
			var released atomic.Int32
			second := make(chan struct{})
			adapter.restore = func(ctx context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
				if part.Rows[0].Number == 2 {
					switch end {
					case "stopped":
						<-second
						return dagql.MergeReply{}, errors.New("refused: a held row is stale")
					case "disconnected":
						<-ctx.Done()
						return dagql.MergeReply{}, context.Cause(ctx)
					}
					<-second
				}
				reply := merged(part, time.Now())
				reply.Release = func(context.Context) error {
					released.Add(1)
					return nil
				}
				return reply, nil
			}
			s, conn := restoreSession(t, adapter)
			files := newFileServer(t)
			whole := files.add("whole", setFileOf(t, []dagql.ValueBundle{part(1), part(2)}, [][]dagql.TransferOrdinal{{1}, nil}))
			s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &whole)))

			require.Equal(t, []dagql.TransferOrdinal{1}, <-adapter.unretainedSeen, "the first part's root is merged unretained")
			require.Empty(t, <-adapter.unretainedSeen)
			require.Equal(t, []uint64{1, 2}, seen(t, adapter, 2))
			require.Zero(t, released.Load(), "the first part stays held while the second merges")
			if end == "disconnected" {
				s.cancel(errors.New("gone"))
			} else {
				close(second)
				file := decode[protocol.Restored](t, conn.next(t)).Files[0]
				require.Equal(t, end == "completed", file.Complete)
			}
			nextReport(t, adapter)
			want := int32(2)
			if end != "completed" {
				want = 1
			}
			require.Equal(t, want, released.Load(), "every committed part's hold is released when the file ends")
		})
	}
}

// A file's restore line says how its download began: how long the GET
// waited for a connection, whether that connection was new, and its time to
// the response's first byte. A head fetched in 1.1 s where its engine's
// other heads took 21 ms made a check miss its own results, and the line
// gave the download's total alone.
func TestRestoreLogsHowItsDownloadBegan(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn, logs := loggedSession(t, adapter)
	s.cfg.peakRSS = func() int64 { return 0 }
	// A transport of its own: the default one's idle connections are
	// shared with every test, which can close this one's.
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	s.cfg.getFile = getSetFile(&http.Client{Transport: transport}, restoreIdleTimeout)
	s.go_(s.restorer.run)
	files := newFileServer(t)
	slow := files.add("slow", setFile(t, dagql.Pool(), part(1)))
	gate := files.gate("slow")
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", &slow, nil)))
	// The store holds its first byte from the GET's arrival for held, so
	// the first byte comes at least held after the GET began.
	require.Eventually(t, func() bool { return files.getsOf("slow") == 1 }, 10*time.Second, time.Millisecond)
	const held = 200 * time.Millisecond
	time.Sleep(held)
	close(gate)
	require.True(t, decode[protocol.Restored](t, conn.next(t)).Files[0].Complete)

	fast := files.add("fast", setFile(t, dagql.Pool(), part(2)))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("d", &fast, nil)))
	require.True(t, decode[protocol.Restored](t, conn.next(t)).Files[0].Complete)

	lines := logs.waitLines(t, "remote cache restore", 2)
	byCheck := map[string]map[string]any{}
	for _, line := range lines {
		byCheck[line["check"].(string)] = line
	}
	first, second := byCheck["c"], byCheck["d"]
	require.GreaterOrEqual(t, logDuration(t, first, "fetch_ttfb"), held, "the first byte waited for the store")
	require.LessOrEqual(t, logDuration(t, first, "fetch_ttfb"), logDuration(t, first, "fetch"))
	require.Equal(t, true, first["fetch_new_conn"], "the store's first GET opens a connection")
	require.Equal(t, false, second["fetch_new_conn"], "the next GET reuses it")
	require.LessOrEqual(t, logDuration(t, second, "fetch_conn"), logDuration(t, second, "fetch_ttfb"))
}

// A complete file's reply names the entry each record it carries in full
// landed on, in the file's order: part by part, each record at its first
// appearance, held rows left out, and 0 for a record that landed nowhere;
// and the parts each of those entries had complete, by its place. A file
// that didn't complete names none.
func TestRestoreRepliesWithEachRecordsEntry(t *testing.T) {
	t.Parallel()
	first := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{
		{Ordinal: 1, Number: 12},
		{Ordinal: 2, Number: 11},
	}}
	second := dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{
		{Ordinal: 1, Number: 13},
		{Ordinal: 2, Number: 11},
		{Ordinal: 3, Number: 14, Held: &dagql.HeldRow{V: "xxh3:14"}},
		{Ordinal: 4, Number: 15},
	}}
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprint("refused=", refuse), func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter()
			adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
				if refuse && part.Rows[0].Number == 13 {
					return dagql.MergeReply{}, errors.New("refused")
				}
				reply := dagql.MergeReply{Committed: true, EngineTimeUnixNano: time.Now().UnixNano()}
				for _, value := range part.Rows {
					if value.Number == 15 {
						continue // landed nowhere
					}
					merged := dagql.MergedValue{Ordinal: value.Ordinal, Number: value.Number * 10}
					if value.Number == 11 {
						merged.Parts = []dagql.PersistedPartAddress{{Part: "metadata"}, {Part: "execMeta"}}
					}
					if value.Number == 13 {
						merged.Parts = []dagql.PersistedPartAddress{{Part: "metadata"}}
					}
					reply.Values = append(reply.Values, merged)
				}
				// A merge answers in its own order, not the bundle's.
				slices.Reverse(reply.Values)
				return reply, nil
			}
			s, conn := restoreSession(t, adapter)
			files := newFileServer(t)
			whole := files.add("whole", setFile(t, dagql.Pool(), first, second))
			s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("c", nil, &whole)))
			file := decode[protocol.Restored](t, conn.next(t)).Files[0]
			if refuse {
				require.False(t, file.Complete)
				require.Empty(t, file.Entries, "a file that didn't complete names no entries")
				require.Empty(t, file.CompleteParts)
				return
			}
			require.True(t, file.Complete)
			require.Equal(t, protocol.EntryNumbers{120, 110, 130, 0}, file.Entries)
			complete, err := protocol.UnpackCompleteParts(file.PartsTable, file.CompleteParts)
			require.NoError(t, err)
			require.Equal(t, map[int][]dagql.PersistedPartAddress{
				1: {{Part: "metadata"}, {Part: "execMeta"}},
				2: {{Part: "metadata"}},
			}, complete, "each entry's complete parts, at the place of its entry")
		})
	}
}

// A restore reports each part's own stages: its decode, the preparation and
// commit of its merge, and its merge's wait behind the merges that answer
// lookups. Each file's report has its window: what the engine did from the
// file's arrival to its end, the cache's counts among it. A whole is marked
// landing on the cache from its arrival to its end; a head isn't.
func TestRestoreReportsEachPartsStagesAndItsWindow(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.priorityWait = 5 * time.Millisecond
	var reads atomic.Int64
	adapter.work = func() CacheWork {
		n := reads.Add(1)
		return CacheWork{
			LookupLockWaits: dagql.LookupLockWaits{Landing: map[string]dagql.LockWaitStats{"part": {Waits: n, Total: time.Duration(n) * time.Millisecond}}},
			FirstUse:        dagql.FirstUseStats{Paths: map[string]dagql.FirstUsePath{"part": {Prepared: 10 * n, Total: time.Duration(n) * time.Second}}},
		}
	}
	landing := make(chan int64, 8)
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		landing <- adapter.landing.Load()
		reply := merged(part, time.Now())
		reply.PrepareLockWait, reply.PrepareLockWaits = 6*time.Millisecond, map[string]time.Duration{"restore": 6 * time.Millisecond}
		return reply, nil
	}
	s, _ := restoreSession(t, adapter)
	files := newFileServer(t)
	head := files.add("head", setFile(t, dagql.Pool(), part(10)))
	whole := files.add("whole", setFile(t, dagql.Pool(), part(11), part(12)))

	s.dispatch(request(t, 7, protocol.TypeRestore, restoreOf("test-base", &head, nil)))
	require.Equal(t, int64(0), <-landing, "a head isn't marked landing")
	headReport := nextReport(t, adapter)
	require.NotNil(t, headReport.Window, "a head has its window")
	s.dispatch(request(t, 8, protocol.TypeRestore, restoreOf("test-base", nil, &whole)))
	require.Equal(t, int64(1), <-landing, "a whole is marked landing as it merges")
	require.Equal(t, int64(1), <-landing)
	report := nextReport(t, adapter)
	require.Zero(t, adapter.landing.Load(), "and no longer once it ended")

	require.Len(t, report.Parts, 2)
	for _, p := range report.Parts {
		require.Positive(t, p.Decode, "the part's own decode")
		require.Equal(t, 3*time.Millisecond, p.Prepare, "its merge's preparation")
		require.Equal(t, 4*time.Millisecond, p.Commit, "and commit")
		require.Equal(t, 5*time.Millisecond, p.PriorityWait, "and its wait behind lookup merges")
		require.Equal(t, 6*time.Millisecond, p.PrepareLockWait, "and its preparation's wait for the cache's lock")
		require.Equal(t, map[string]time.Duration{"restore": 6 * time.Millisecond}, p.PrepareLockWaits, "by who let it in")
	}
	require.Equal(t, report.Parts[0].Decode+report.Parts[1].Decode, report.Decode)

	w := report.Window
	require.NotNil(t, w)
	require.GreaterOrEqual(t, w.Wall, report.Fetched.Sub(report.FetchStarted), "the window spans the download")
	require.GreaterOrEqual(t, w.CPU, time.Duration(0))
	waits := w.LookupLockWaits["part"].Waits
	require.Positive(t, waits, "the cache's counts grew between the window's readings")
	require.Equal(t, map[string]dagql.LockWaitStats{"part": {Waits: waits, Total: time.Duration(waits) * time.Millisecond}}, w.LookupLockWaits)
	require.Equal(t, map[string]dagql.FirstUsePath{"part": {Prepared: 10 * waits, Total: time.Duration(waits) * time.Second}}, w.FirstUses)
}

// A window's goroutine waits are the scheduler latency samples the runtime
// took in it, their time estimated from each bucket's middle, or its finite
// edge for an unbounded bucket.
func TestRestoreWindowEstimatesSchedulerWaits(t *testing.T) {
	t.Parallel()
	buckets := []float64{math.Inf(-1), 0, 0.001, 0.003, math.Inf(1)}
	start := &metrics.Float64Histogram{Buckets: buckets, Counts: []uint64{0, 5, 1, 0}}
	end := &metrics.Float64Histogram{Buckets: buckets, Counts: []uint64{0, 7, 3, 1}}
	n, total := histogramSince(end, start)
	require.Equal(t, int64(5), n)
	require.InDelta(t, float64(2*500*time.Microsecond+2*2*time.Millisecond+3*time.Millisecond), float64(total), float64(time.Microsecond))
	n, total = histogramSince(end, nil)
	require.Zero(t, n)
	require.Zero(t, total)
}

// The engine's threads' wait for a CPU is the sum of each thread's, the
// second field of its schedstat, over the threads whose counts read.
func TestRestoreWindowSumsThreadsRunqWait(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for task, stat := range map[string]string{
		"1":  "9000 1500 12\n",
		"7":  "100 250 3\n",
		"9":  "garbled\n",
		"12": "",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, task), 0o755))
		if stat != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, task, "schedstat"), []byte(stat), 0o644))
		}
	}
	waited, ok := threadsRunqWait(dir)
	require.True(t, ok)
	require.Equal(t, 1750*time.Nanosecond, waited)
	_, ok = threadsRunqWait(filepath.Join(dir, "missing"))
	require.False(t, ok)
}

// idleReports waits until the adapter has been told n times that the restores
// went idle, and checks that no further report follows: the report comes right
// after the last file's answer, so a wait for the connection to stay quiet
// lets a wrong second one in.
func idleReports(t *testing.T, adapter *fakeAdapter, conn *recordingConn, n int64) {
	t.Helper()
	require.Eventually(t, func() bool { return adapter.idles.Load() >= n }, 10*time.Second, time.Millisecond, "the restores' idleness was not reported")
	conn.none(t)
	require.Equal(t, n, adapter.idles.Load())
}

// The adapter is told when the restorer has no file left in flight, once the
// last file's reply is sent, so that the engine can give back the memory the
// restores held. A file whose merge is still going is in flight.
func TestRestoreReportsIdleOnceItsLastFileEnds(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 2 {
			<-release
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	whole := files.add("whole", setFile(t, dagql.Pool(), part(1), part(2)))

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", nil, &whole)))
	require.Equal(t, []uint64{1, 2}, seen(t, adapter, 2), "the second part's merge is going")
	conn.none(t)
	require.Zero(t, adapter.idles.Load())

	released.Do(func() { close(release) })
	require.Equal(t, uint64(1), conn.next(t).Re)
	idleReports(t, adapter, conn, 1)
}

// A head and a whole merge on lanes of their own, and the restorer is idle
// only once both lanes' files have ended, whichever ends first.
func TestRestoreReportsIdleOnlyOnceHeadsAndWholesHaveEnded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// held is the sender of the part whose merge waits for the test.
		held uint64
	}{
		{"the head ends first", 101},
		{"the whole ends first", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := newFakeAdapter()
			release := make(chan struct{})
			var released sync.Once
			adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
				if part.Rows[0].Number == tc.held {
					<-release
				}
				return merged(part, time.Now()), nil
			}
			s, conn := restoreSession(t, adapter)
			t.Cleanup(func() { released.Do(func() { close(release) }) })
			files := newFileServer(t)
			head := files.add("head", setFile(t, dagql.Pool(), part(1)))
			whole := files.add("whole", setFile(t, dagql.Pool(), part(101)))

			s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", &head, &whole)))
			require.ElementsMatch(t, []uint64{1, 101}, seen(t, adapter, 2))
			nextReport(t, adapter)
			conn.none(t)
			require.Zero(t, adapter.idles.Load(), "the other file is still merging")

			released.Do(func() { close(release) })
			require.Equal(t, uint64(1), conn.next(t).Re)
			idleReports(t, adapter, conn, 1)
		})
	}
}

// Each burst of restores is reported once, however many files it has: a
// restore that comes while another's file is in flight joins its burst, a
// restore that comes after the last file ended starts the next, and a file
// merged whole already, which starts no work, is no burst.
func TestRestoreReportsIdleOncePerBurst(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	release := make(chan struct{})
	var released sync.Once
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		if part.Rows[0].Number == 2 {
			<-release
		}
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	files := newFileServer(t)
	a := files.add("a", setFile(t, dagql.Pool(), part(1), part(2)))
	b := files.add("b", setFile(t, dagql.Pool(), part(11)))
	c := files.add("c", setFile(t, dagql.Pool(), part(21)))
	d := files.add("d", setFile(t, dagql.Pool(), part(31)))

	// b comes while a's second part is merging, and ends before it.
	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", nil, &a)))
	require.Equal(t, []uint64{1, 2}, seen(t, adapter, 2))
	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("b", nil, &b)))
	require.Equal(t, []uint64{11}, seen(t, adapter, 1))
	require.Equal(t, uint64(2), conn.next(t).Re)
	conn.none(t)
	require.Zero(t, adapter.idles.Load(), "a is still in flight")

	released.Do(func() { close(release) })
	require.Equal(t, uint64(1), conn.next(t).Re)
	idleReports(t, adapter, conn, 1)

	// c comes after: the next burst.
	s.dispatch(request(t, 3, protocol.TypeRestore, restoreOf("c", nil, &c)))
	require.Equal(t, []uint64{21}, seen(t, adapter, 1))
	require.Equal(t, uint64(3), conn.next(t).Re)
	idleReports(t, adapter, conn, 2)

	// b again is answered with no work, and reports nothing.
	s.dispatch(request(t, 4, protocol.TypeRestore, restoreOf("b", nil, &b)))
	require.True(t, decode[protocol.Restored](t, conn.next(t)).Files[0].Already)
	conn.none(t)
	require.EqualValues(t, 2, adapter.idles.Load())

	// And it leaves the next burst's end to be reported, as any other.
	s.dispatch(request(t, 5, protocol.TypeRestore, restoreOf("d", nil, &d)))
	require.Equal(t, []uint64{31}, seen(t, adapter, 1))
	require.Equal(t, uint64(5), conn.next(t).Re)
	idleReports(t, adapter, conn, 3)
}

// A connection that ends with files left, which no lane will merge, ends the
// burst too: the memory their restores held is the same. A connection that
// ends with no file in flight ends no burst, and reports nothing more.
func TestRestoreReportsIdleWhenItsConnectionEndsWithFilesLeft(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter()
	adapter.restore = func(_ context.Context, part dagql.ValueBundle, _ *dagql.KnownRows) (dagql.MergeReply, error) {
		return merged(part, time.Now()), nil
	}
	s, conn := restoreSession(t, adapter)
	files := newFileServer(t)
	done := files.add("done", setFile(t, dagql.Pool(), part(1)))
	queued := files.add("queued", setFile(t, dagql.Pool(), part(2)))
	files.gate("queued")

	s.dispatch(request(t, 1, protocol.TypeRestore, restoreOf("a", nil, &done)))
	require.Equal(t, uint64(1), conn.next(t).Re)
	idleReports(t, adapter, conn, 1)

	s.dispatch(request(t, 2, protocol.TypeRestore, restoreOf("b", nil, &queued)))
	require.Eventually(t, func() bool { return files.getsOf("queued") == 1 }, 10*time.Second, time.Millisecond)
	conn.none(t)
	require.EqualValues(t, 1, adapter.idles.Load(), "the file is still downloading")
	s.close()
	left := map[string]string{}
	for range 2 {
		report := nextReport(t, adapter)
		left[report.Check] = report.Error
	}
	require.Equal(t, errRestoreConnectionEnded.Error(), left["b"])
	require.EqualValues(t, 2, adapter.idles.Load(), "the file left ended the second burst")

	// A connection that ends with nothing left reports nothing.
	quiet := newFakeAdapter()
	other, _ := restoreSession(t, quiet)
	other.close()
	require.Zero(t, quiet.idles.Load())
}

// A later part's held row names a record an earlier part carried by the entry
// that record landed as.
func TestRestoreFileNamesAnEarlierPartsRecordByItsEntry(t *testing.T) {
	t.Parallel()
	f := &restoreFile{}
	f.noteEntries(
		dagql.ValueBundle{Rows: []dagql.TransferredValue{{Ordinal: 1, Number: 14}, {Ordinal: 2, Number: 15}}},
		dagql.MergeReply{Values: []dagql.MergedValue{{Ordinal: 1, Number: 42, Replacements: 3}}},
	)
	held, ok := f.heldAs(14)
	require.True(t, ok)
	require.Equal(t, dagql.PlacedRow{Number: 42, Replacements: 3}, held)
	// A record carried again stands as its later copy landed.
	f.noteEntries(
		dagql.ValueBundle{Rows: []dagql.TransferredValue{{Ordinal: 1, Number: 14}}},
		// The entry took a run before this merge, which adopts nothing, and
		// has restarted since, which keeps no Was: its count and the run's
		// name are all that say which record the run is for.
		dagql.MergeReply{Values: []dagql.MergedValue{{Ordinal: 1, Number: 43, Replacements: 1, Other: true, V: "xxh3:4567",
			Name: dagql.RowName{EntryName: protocol.EntryName{Value: "xxh3:4567", Run: &dagql.RunName{Cache: "c", Number: 7, Replacements: 3}}}}}},
	)
	held, ok = f.heldAs(14)
	require.True(t, ok)
	require.Equal(t, dagql.PlacedRow{Number: 43, Replacements: 1, Other: true}, held)
	require.Equal(t, []protocol.OtherValue{{Number: 43, Replacements: 1, EntryName: protocol.EntryName{Value: "xxh3:4567", Run: &dagql.RunName{Cache: "c", Number: 7, Replacements: 3}}}}, f.others())
	_, ok = f.heldAs(15)
	require.False(t, ok, "its record landed nowhere")
	_, ok = f.heldAs(16)
	require.False(t, ok, "no part carried it")
}
