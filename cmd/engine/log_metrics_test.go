package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/internal/buildkit/util/bklog"
)

// recordHook sends the entries a logger logs, as they come.
type recordHook struct{ entries chan *logrus.Entry }

func (recordHook) Levels() []logrus.Level { return logrus.AllLevels }

func (h recordHook) Fire(e *logrus.Entry) error {
	select {
	case h.entries <- e:
	default:
	}
	return nil
}

// logMetrics logs "engine metrics" when it starts, not a minute later, so the
// counters of the first minute have a baseline. The line has the controller's
// stats, and logMetrics ends with its context.
func TestLogMetricsLogsAtStart(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	hook := recordHook{entries: make(chan *logrus.Entry, 4)}
	logger.AddHook(hook)
	ctx, cancel := context.WithCancel(bklog.WithLogger(context.Background(), logrus.NewEntry(logger)))
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		logMetrics(ctx, t.TempDir(), func(l *logrus.Entry) *logrus.Entry {
			return l.WithField("controller-stat", "from the controller")
		})
	}()

	// The first tick is a minute away, so only a line at the start comes
	// within this wait, which only ends a failing test.
	select {
	case e := <-hook.entries:
		require.Equal(t, "engine metrics", e.Message)
		require.Equal(t, "from the controller", e.Data["controller-stat"])
		require.Contains(t, e.Data, "goroutine-count")
	case <-time.After(30 * time.Second):
		t.Fatal("no engine metrics line at the engine's start")
	}

	cancel()
	<-done
}
