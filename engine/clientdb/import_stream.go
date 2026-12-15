package clientdb

import (
	"context"
	"errors"
	"fmt"
)

// TraceImport is a single attempt to stream a trace into the inspection
// registry. Its fields are guarded by owner.mu. Neither the network fetch
// nor disk I/O holds that lock, or a reference to the owning session DB.
type TraceImport struct {
	owner  *importedTraces
	id     string
	key    string
	cancel context.CancelFunc
	done   chan struct{}
	live   chan struct{}

	seen    idTable
	roots   map[string]importRoot
	count   int
	partial bool // some data was published before failure
	err     error
}

type importRoot struct {
	name, parent string
	running      bool
}

// FollowTrace starts one background load, or returns the existing attempt
// immediately. The session store cancels and joins its workers on close.
// load must respect cancellation and only return safe-to-display errors.
func (s *DB) FollowTrace(id string, load func(context.Context, *TraceImport) error) (stream *TraceImport, started bool, err error) {
	imports := &s.imports
	imports.mu.Lock()
	defer imports.mu.Unlock()
	if _, err := s.importRegistryLocked(); err != nil {
		return nil, false, err
	}
	if existing := imports.streams[id]; existing != nil {
		return existing, false, nil
	}
	if imports.loading[id] != nil || imports.ready[id] != "" {
		return nil, false, errors.New("trace already reserved for snapshot import")
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream = &TraceImport{
		owner: imports, id: id, key: fmt.Sprintf("import%d", imports.next),
		cancel: cancel, done: make(chan struct{}), live: make(chan struct{}),
		roots: make(map[string]importRoot),
	}
	imports.next++
	imports.streams[id] = stream
	imports.loading[id] = stream.done
	imports.workers.Go(func() {
		defer cancel()
		err := load(ctx, stream)
		if err == nil {
			err = ctx.Err()
		}
		imports.mu.Lock()
		if err == nil && stream.count == 0 {
			err = fmt.Errorf("trace %s contains no spans", id)
		}
		stream.err = err
		stream.cancel = nil
		delete(imports.loading, id)
		if err != nil {
			stream.partial = imports.ready[id] != ""
			delete(imports.ready, id)
			stream.roots = nil
		} else {
			stream.pruneRootsLocked()
		}
		stream.seen = idTable{}
		close(stream.done)
		imports.mu.Unlock()
		if err != nil {
			// Existing readers keep their references until they finish.
			_ = imports.reg.Retire(stream.key)
		}
	})
	return stream, true, nil
}

func (s *TraceImport) Done() <-chan struct{} { return s.done }

// Live signals the first unfinished parentless span, not necessarily the
// current state: a later snapshot may already have ended it.
func (s *TraceImport) Live() <-chan struct{} { return s.live }

type TraceImportStatus struct {
	Spans     int
	Roots     map[string]string
	Following bool
	Complete  bool
	Discarded bool
	Err       error
}

// Status observes a failure once before allowing a fresh attempt. Retain
// only the final count and roots after a successful load, so a status query
// never has to rebuild the store's indexes or scan the trace.
func (s *TraceImport) Status() TraceImportStatus {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	if s.err != nil {
		if s.owner.streams[s.id] == s {
			delete(s.owner.streams, s.id)
		}
		return TraceImportStatus{Spans: s.count, Discarded: s.partial, Err: s.err}
	}
	if s.cancel != nil {
		s.pruneRootsLocked()
	}
	status := TraceImportStatus{Spans: s.count, Complete: s.cancel == nil, Roots: make(map[string]string, len(s.roots))}
	for id, root := range s.roots {
		status.Roots[id] = root.name
		if root.running && !status.Complete {
			status.Following = true
		}
	}
	return status
}

// Use an append-only reference for each batch. In particular, neither an
// open connection nor incoming data keeps a reader's indexes alive.
func (s *TraceImport) AppendLogs(ctx context.Context, rows []Log) error {
	if len(rows) == 0 {
		return nil
	}
	db, err := s.owner.reg.OpenForAppend(ctx, s.key)
	if err != nil {
		return err
	}
	_, err = db.AppendLogs(rows)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	s.owner.mu.Lock()
	s.owner.ready[s.id] = s.key
	s.owner.mu.Unlock()
	return nil
}

func (s *TraceImport) AppendSpans(ctx context.Context, rows []Span) error {
	if len(rows) == 0 {
		return nil
	}
	db, err := s.owner.reg.OpenForAppend(ctx, s.key)
	if err != nil {
		return err
	}
	_, err = db.AppendSpans(rows)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	s.owner.ready[s.id] = s.key
	for _, row := range rows {
		s.seen.intern(row.SpanID)
		parent := row.ParentSpanID
		if _, known := s.seen.lookup(parent.String); parent.Valid && known {
			delete(s.roots, row.SpanID)
			continue
		}
		running := !parent.Valid && !row.EndTime.Valid
		s.roots[row.SpanID] = importRoot{name: row.Name, parent: parent.String, running: running}
		if running {
			select {
			case <-s.live:
			default:
				close(s.live)
			}
		}
	}
	s.count = s.seen.count()
	return nil
}

// Children can arrive before their parents. Until the parent arrives they
// are inspection roots, but not evidence of a running trace. Resolve these
// on demand, not by scanning all previous orphans for every batch.
func (s *TraceImport) pruneRootsLocked() {
	for id, root := range s.roots {
		if _, known := s.seen.lookup(root.parent); root.parent != "" && known {
			delete(s.roots, id)
		}
	}
}
