package daggercmd

import (
	"context"
	"errors"
	"sync"
	"testing"

	"dagger.io/dagger/core"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestCheckGroupCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"all pass", nil},
		{"one fails", errors.New("test failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			_, span := provider.Tracer("test").Start(t.Context(), "collection")
			group := &checkGroup{span: span, remaining: 3}
			var jobs sync.WaitGroup
			for i := range 3 {
				jobs.Go(func() {
					var err error
					if i == 0 {
						err = tc.err
					}
					group.finish(err)
				})
			}
			jobs.Wait()
			checkGroups{{matrix: "collection"}: group}.close()
			ended := recorder.Ended()
			require.Len(t, ended, 1, "one collection produces one final summary")
			if tc.err != nil {
				require.Equal(t, codes.Error, ended[0].Status().Code)
			} else {
				require.Equal(t, codes.Ok, ended[0].Status().Code)
			}
		})
	}
}

func TestCheckGroupCancelledBeforeItemsRun(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	_, span := provider.Tracer("test").Start(t.Context(), "collection")
	group := &checkGroup{span: span, remaining: 3}
	groups := checkGroups{{matrix: "collection"}: group}
	groups.close()
	groups.close()
	group.finish(nil)
	ended := recorder.Ended()
	require.Len(t, ended, 1)
	require.Equal(t, codes.Error, ended[0].Status().Code)
}

func TestCheckGroupsKeepWorkspacesSeparate(t *testing.T) {
	first := artifactExecutionItem{TypeName: "Check", URI: "dag://#Case.check&case=one", Workspace: &struct{ ID core.ID }{ID: "first"}}
	second := first
	second.Workspace = &struct{ ID core.ID }{ID: "second"}
	items := []artifactExecutionItem{first, first, second, {TypeName: "Check", URI: "dag://#Root.lint"}}
	groups := newCheckGroups(t.Context(), items)
	defer groups.close()
	require.Len(t, groups, 2, "ordinary checks do not create a group")
	require.Equal(t, 2, groups[items[0].checkGroupKey()].remaining)
	require.Equal(t, 1, groups[items[2].checkGroupKey()].remaining)
}
