package readtracer

import (
	"sync"

	"github.com/dagger/dagger/engine/observer"
	"github.com/dagger/dagger/engine/slog"
)

// Lazy loads the programs at its first use, so that an engine that observes
// nothing runs none of them. Where they can't be loaded, every Observe fails,
// and the first says why in the log.
type Lazy struct {
	once   sync.Once
	tracer *Tracer
	err    error
}

var _ observer.Observer = (*Lazy)(nil)

// Observe records what is read of the overlay mounted at root.
func (l *Lazy) Observe(root string) (observer.Observation, error) {
	l.once.Do(func() {
		l.tracer, l.err = Load()
		if l.err != nil {
			slog.Warn("reads of observed directories can't be recorded here: execs that mount one run all the same, and their results are reused only for the same inputs", "error", l.err)
		}
	})
	if l.err != nil {
		return nil, l.err
	}
	return l.tracer.Observe(root)
}
