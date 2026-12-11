package dagql

import "sync"

// A service that reads observed directories for itself, as one whose Dagger
// client queries the engine, does so for whoever asks it, at any time: no
// record tells what a caller learned from it, and a caller needs no result
// that depends on it to reach it. Work that ran while such a service of its
// session did therefore keeps no claim of what it didn't read
// (ObservedRecord.ReadsUnknown). The engine need not know who asked what.

// serviceReaders counts the services of one session that read for themselves.
// Guarded by Cache.serviceReadersMu.
type serviceReaders struct {
	running int
	started uint64
}

// ServiceReader is how one service says that it reads for itself.
type ServiceReader struct {
	c         *Cache
	sessionID string

	mu      sync.Mutex
	counted *serviceReaders
	closed  bool
}

// NewServiceReader returns the ServiceReader of a service of the session.
func (c *Cache) NewServiceReader(sessionID string) *ServiceReader {
	return &ServiceReader{c: c, sessionID: sessionID}
}

// Reads says that the service reads for itself from here until Close. It must
// be called before the service can pass on anything it read.
func (r *ServiceReader) Reads() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.counted != nil {
		return
	}
	r.c.serviceReadersMu.Lock()
	defer r.c.serviceReadersMu.Unlock()
	r.counted = r.c.serviceReadersLocked(r.sessionID)
	r.counted.running++
	r.counted.started++
}

// Close says that the service has exited.
func (r *ServiceReader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.counted == nil {
		return
	}
	r.c.serviceReadersMu.Lock()
	defer r.c.serviceReadersMu.Unlock()
	r.counted.running--
}

// ServiceReadersMark is what a session's ServiceReaders were when some work
// began.
type ServiceReadersMark struct {
	c       *Cache
	readers *serviceReaders
	running bool
	started uint64
}

// MarkServiceReaders is called as work of the session begins.
func (c *Cache) MarkServiceReaders(sessionID string) ServiceReadersMark {
	c.serviceReadersMu.Lock()
	defer c.serviceReadersMu.Unlock()
	readers := c.serviceReadersLocked(sessionID)
	return ServiceReadersMark{c: c, readers: readers, running: readers.running > 0, started: readers.started}
}

// Overlapped reports whether a service that reads for itself ran at some point
// since the mark.
func (m ServiceReadersMark) Overlapped() bool {
	m.c.serviceReadersMu.Lock()
	defer m.c.serviceReadersMu.Unlock()
	return m.running || m.readers.running > 0 || m.readers.started != m.started
}

func (c *Cache) serviceReadersLocked(sessionID string) *serviceReaders {
	readers := c.serviceReaders[sessionID]
	if readers == nil {
		if c.serviceReaders == nil {
			c.serviceReaders = make(map[string]*serviceReaders)
		}
		readers = &serviceReaders{}
		c.serviceReaders[sessionID] = readers
	}
	return readers
}

// releaseServiceReaders forgets a released session's services.
func (c *Cache) releaseServiceReaders(sessionID string) {
	c.serviceReadersMu.Lock()
	defer c.serviceReadersMu.Unlock()
	delete(c.serviceReaders, sessionID)
}
