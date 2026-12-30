package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// keptFromContent keeps a planning field's results past their session when
// its call comes from a workspace identified by its content: only then can a
// later session's call have the same key. fromContent gets the receiver, the
// call's arguments and its context, and says whether it does. Planning through
// any other workspace is keyed per call (see currentWorkspace), so keeping it
// would only grow the cache. A kept result keeps its receiver too, so a
// receiver that no later session reuses keeps nothing.
func keptFromContent[T dagql.Typed, A any](field dagql.Field[T], fromContent func(context.Context, dagql.ObjectResult[T], A) bool) dagql.Field[T] {
	spec := *field.Spec
	spec.IsPersistable = true
	field.Spec = &spec
	resolve := field.Func
	field.Func = func(ctx context.Context, self dagql.ObjectResult[T], args map[string]dagql.Input, view call.View) (dagql.AnyResult, error) {
		var decoded A
		if err := spec.Args.Decode(args, &decoded, view); err != nil {
			return nil, err
		}
		if !fromContent(ctx, self, decoded) {
			dagql.DeclinePersistence(ctx)
		}
		return resolve(ctx, self, args, view)
	}
	return field
}

func workspaceFromContent(ws dagql.ObjectResult[*core.Workspace]) bool {
	return ws.Self() != nil && ws.Self().HasContentIdentity()
}

func artifactsFromContent(_ context.Context, a dagql.ObjectResult[*core.Artifacts], _ struct{}) bool {
	for _, entry := range a.Self().Entries {
		if !workspaceFromContent(entry.Workspace) {
			return false
		}
	}
	return len(a.Self().Entries) > 0
}
