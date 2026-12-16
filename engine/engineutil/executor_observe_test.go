package engineutil

import (
	"context"
	"fmt"
	"sync"
	"testing"

	telemetry "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/dagger/dagger/engine/observer"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/internal/buildkit/executor"
	"github.com/dagger/dagger/util/cleanups"
)

// stoppedObserver is an Observer whose recordings end with stop's answer.
type stoppedObserver struct {
	stop func(root string) (observer.Reads, error)
}

func (o stoppedObserver) Observe(root string) (observer.Observation, error) {
	return stoppedObservation{root, o.stop}, nil
}

type stoppedObservation struct {
	root string
	stop func(root string) (observer.Reads, error)
}

func (o stoppedObservation) Stop(context.Context) (observer.Reads, error) { return o.stop(o.root) }

// spanLines records the log records emitted through a context.
type spanLines struct {
	mu    sync.Mutex
	lines []spanLine
}

type spanLine struct {
	body      string
	humanOnly bool
}

func (r *spanLines) OnEmit(_ context.Context, rec *sdklog.Record) error {
	line := spanLine{body: rec.Body().AsString()}
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == telemetryattrs.LogHumanOnlyAttr {
			line.humanOnly = kv.Value.AsBool()
		}
		return true
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	return nil
}

func (r *spanLines) Shutdown(context.Context) error                         { return nil }
func (r *spanLines) ForceFlush(context.Context) error                       { return nil }
func (r *spanLines) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }

// observeAndEnd observes the mount at /src of an exec whose recording ends with
// stop's answer, ends the recording as the exec does when its process has
// exited, and returns what the mount's observation holds and what the exec's
// span logged.
func observeAndEnd(t *testing.T, stop func(root string) (observer.Reads, error)) (*executor.Observation, []spanLine) {
	t.Helper()
	rec := &spanLines{}
	ctx := telemetry.WithLoggerProvider(context.Background(), sdklog.NewLoggerProvider(sdklog.WithProcessor(rec)))
	// No colour codes in the lines.
	ctx = slog.ContextWithColorMode(ctx, true)

	into := &executor.Observation{}
	c := &Client{Opts: &Opts{Observer: stoppedObserver{stop}}}
	state := &execState{
		mounts:   []executor.Mount{{Dest: "/src", Observation: into}},
		cleanups: new(cleanups.Cleanups),
	}
	c.observeMount(ctx, state, "/src", t.TempDir())
	endObservations(state)
	return into, rec.lines
}

// A person whose exec runs again, where they expected it to be reused, reads on
// the exec's span that its reads were not all recorded, and why.
func TestIncompleteObservationSaysSoOnTheSpan(t *testing.T) {
	var root string
	into, lines := observeAndEnd(t, func(at string) (observer.Reads, error) {
		// The tracer names the mount by where the engine put it.
		root = at
		return observer.Reads{}, fmt.Errorf("%w: programs skipped events of the machine while %s was observed: ovl_lookup 2; kernel 6.12.121, preemption full (from uname -v)", observer.ErrIncomplete, at)
	})
	require.False(t, into.Complete)
	require.Len(t, lines, 1)
	require.True(t, lines[0].humanOnly, "an engine diagnostic for the person reading the trace")
	require.Contains(t, lines[0].body, "the reads of /src were not all recorded, so this exec's result won't be reused after /src changes")
	require.Contains(t, lines[0].body, "programs skipped events of the machine while /src was observed: ovl_lookup 2")
	require.Contains(t, lines[0].body, "kernel 6.12.121, preemption full (from uname -v)")
	require.NotContains(t, lines[0].body, root, "the engine's path of the mount is not for the person reading")
}

// Nothing is said of a recording that ended for another reason, such as an exec
// that was cancelled, or of one that saw every read.
func TestObservationSaysNothingOtherwise(t *testing.T) {
	into, lines := observeAndEnd(t, func(string) (observer.Reads, error) { return observer.Reads{}, context.Canceled })
	require.False(t, into.Complete)
	require.Empty(t, lines)

	into, lines = observeAndEnd(t, func(string) (observer.Reads, error) {
		return observer.Reads{Looked: []string{"a"}, Listed: []string{"."}}, nil
	})
	require.True(t, into.Complete)
	require.Equal(t, []string{"a"}, into.Looked)
	require.Empty(t, lines)
}
