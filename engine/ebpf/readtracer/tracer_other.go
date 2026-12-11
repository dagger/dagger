//go:build !linux || !(amd64 || arm64)

package readtracer

import (
	"errors"

	"github.com/dagger/dagger/engine/observer"
)

// Tracer is only built for Linux on amd64 and arm64.
type Tracer struct{}

var _ observer.Observer = (*Tracer)(nil)

var errUnsupported = errors.New("reading is only observed on linux amd64 and arm64")

// Load fails: there is nothing to observe with here.
func Load() (*Tracer, error) {
	return nil, errUnsupported
}

// Observe fails.
func (*Tracer) Observe(string) (observer.Observation, error) {
	return nil, errUnsupported
}

// Close does nothing.
func (*Tracer) Close() error {
	return nil
}
