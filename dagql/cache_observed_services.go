package dagql

import "sync"

// A service of a session may tell the session's runs anything: data it copied
// out of an observed directory, or what it reads of one as it is asked. A run
// needs no result that depends on the service to reach it, by its address. So
// work that ran while a service of its session did keeps no claim of what it
// didn't read (ObservedRecord.ReadsUnknown), and no earlier run's record is
// taken while one runs. The engine need not know who asked what.

// sessionServices counts the services of one session. Guarded by
// Cache.sessionServicesMu.
type sessionServices struct {
	running int
	started uint64
}

// ServiceStarted counts a service of the session as running until the returned
// func is called.
func (c *Cache) ServiceStarted(sessionID string) (exited func()) {
	c.sessionServicesMu.Lock()
	defer c.sessionServicesMu.Unlock()
	services := c.sessionServicesLocked(sessionID)
	services.running++
	services.started++
	return sync.OnceFunc(func() {
		c.sessionServicesMu.Lock()
		defer c.sessionServicesMu.Unlock()
		services.running--
	})
}

// ServicesMark is what a session's services were when some work began.
type ServicesMark struct {
	c        *Cache
	services *sessionServices
	running  bool
	started  uint64
}

// MarkServices is called as work of the session begins.
func (c *Cache) MarkServices(sessionID string) ServicesMark {
	c.sessionServicesMu.Lock()
	defer c.sessionServicesMu.Unlock()
	services := c.sessionServicesLocked(sessionID)
	return ServicesMark{c: c, services: services, running: services.running > 0, started: services.started}
}

// Overlapped reports whether a service of the session ran at some point since
// the mark.
func (m ServicesMark) Overlapped() bool {
	m.c.sessionServicesMu.Lock()
	defer m.c.sessionServicesMu.Unlock()
	return m.running || m.services.running > 0 || m.services.started != m.started
}

func (c *Cache) sessionServicesLocked(sessionID string) *sessionServices {
	services := c.sessionServices[sessionID]
	if services == nil {
		if c.sessionServices == nil {
			c.sessionServices = make(map[string]*sessionServices)
		}
		services = &sessionServices{}
		c.sessionServices[sessionID] = services
	}
	return services
}

// releaseSessionServices forgets a released session's services.
func (c *Cache) releaseSessionServices(sessionID string) {
	c.sessionServicesMu.Lock()
	defer c.sessionServicesMu.Unlock()
	delete(c.sessionServices, sessionID)
}
