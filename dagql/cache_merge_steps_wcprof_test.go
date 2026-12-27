package dagql

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/wcprof"
)

// TestMergeCommitRecordsItsSteps: a recording engine records a merge's commit
// as one op, whose ident counts its rows, and under it one op for each step
// of the commit's work under the graph lock, in order, each beginning where
// the one before ended, the first where the commit took the lock and the last
// as the commit lets it go, so that a long hold can be told by its steps.
func TestMergeCommitRecordsItsSteps(t *testing.T) {
	bundle := splitTestSource(t)
	ctx, engine := bareTestCache(t)
	p, err := engine.PrepareValueMerge(ctx, cloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)

	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	reply, err := engine.CommitValueMerge(ctx, p)
	require.NoError(t, err)
	require.True(t, reply.Committed)

	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	var commit *wcprof.DumpEvent
	var steps []wcprof.DumpEvent
	for i, ev := range events {
		if ev.Type != "op" {
			continue
		}
		switch class := header.Strings[ev.ClassID]; {
		case class == "remotecache.merge.commit":
			require.Nil(t, commit, "one commit op")
			commit = &events[i]
		case strings.HasPrefix(class, "remotecache.merge.commit."):
			steps = append(steps, ev)
		}
	}
	require.NotNil(t, commit, "the commit is recorded as an op")
	require.Equal(t, fmt.Sprintf("rows=%d installs=%d", len(bundle.Rows), len(bundle.Rows)), header.Strings[commit.IdentID])

	slices.SortFunc(steps, func(a, b wcprof.DumpEvent) int { return int(a.StartNS - b.StartNS) })
	var names []string
	for i, step := range steps {
		require.Equal(t, commit.OpID, step.ParentID, "a step is an op under the commit's")
		names = append(names, strings.TrimPrefix(header.Strings[step.ClassID], "remotecache.merge.commit."))
		if i == 0 {
			require.Equal(t, commit.StartNS, step.StartNS, "the first step begins as the commit takes the lock")
		} else {
			require.Equal(t, steps[i-1].EndNS, step.StartNS, "step %s begins where %s ended", names[i], names[i-1])
		}
	}
	require.Equal(t, []string{
		"targets", "attachments", "plan.stale", "plan.decide", "plan.maps", "plan.relocate", "plan.offers", "plan.check",
		"values", "dependencies", "requirements",
		"identities", "retention", "parts", "hold", "collect", "reply", "after",
	}, names)
	require.Equal(t, commit.EndNS, steps[len(steps)-1].EndNS, "the commit ends where its last step does")
}

// With nothing recording, a commit's steps are not timed: nothing is begun,
// and a step is a nil check.
func TestMergeStepsAreNotTimedWithoutARecorder(t *testing.T) {
	t.Cleanup(wcprof.SetActiveForTest(nil, false))
	steps := beginMergeSteps(context.Background(), time.Now())
	require.Nil(t, steps)
	steps.done("targets")
	steps.record(context.Background(), time.Now(), time.Second, nil, 0)
}
