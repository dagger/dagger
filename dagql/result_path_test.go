package dagql

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func TestResultPathMatchesRecipeIDAndResolveErrors(t *testing.T) {
	t.Parallel()

	// Chained receiver path matches idToPath(RecipeID).
	w := newAdoptTest(t, "")
	cur := w.sel(w.sel(nil, "x"), "lazy")
	for range 8 {
		cur = w.sel(cur, "pure")
	}
	objRes, ok := cur.(AnyObjectResult)
	require.True(t, ok)
	gotPath, ok := resultPath(w.ctx, objRes)
	require.True(t, ok)
	recID, err := objRes.RecipeID(w.ctx)
	require.NoError(t, err)
	require.Equal(t, idToPath(recID), gotPath)

	// resolvePath attaches list-element indices (Nth) matching idToPath(RecipeID)
	// and preserves an error's existing GraphQL path.
	e := newListItemTestEnv(t)
	var failElemRecipeID ast.Path
	Fields[*holderObj]{
		NodeFunc("fail", func(ctx context.Context, self ObjectResult[*holderObj], _ struct{}) (String, error) {
			if self.Self().Name == "b" {
				recID, err := self.RecipeID(ctx)
				if err != nil {
					return "", err
				}
				failElemRecipeID = idToPath(recID)
				return "", errors.New("boom")
			}
			return String(self.Self().Name), nil
		}),
		Func("presetPath", func(_ context.Context, _ *holderObj, _ struct{}) (String, error) {
			return "", &gqlerror.Error{
				Message: "already pathed",
				Path:    ast.Path{ast.PathName("custom"), ast.PathIndex(7)},
			}
		}),
	}.Install(e.srv)
	e.field("items", Array[*holderObj]{}, 0, func(ctx context.Context) (AnyResult, error) {
		return NewResultForCurrentCall(ctx, Array[*holderObj]{
			{Name: "a"},
			{Name: "b"},
		})
	})

	ctx := e.session("session-1")
	_, err = e.srv.Resolve(ctx, e.attach(ctx, "session-1"), Selection{
		Selector:      Selector{Field: "items"},
		Subselections: []Selection{{Selector: Selector{Field: "fail"}}},
	})
	require.ErrorContains(t, err, "boom")
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	require.NotEmpty(t, failElemRecipeID)
	require.Equal(t, append(failElemRecipeID, ast.PathName("fail")), gqlErr.Path)
	require.Contains(t, gqlErr.Path, ast.PathIndex(1))

	_, err = e.srv.Resolve(ctx, e.attach(ctx, "session-1"), Selection{
		Selector:      Selector{Field: "items"},
		Subselections: []Selection{{Selector: Selector{Field: "presetPath"}}},
	})
	gqlErr = nil
	require.ErrorAs(t, err, &gqlErr)
	require.Equal(t, ast.Path{ast.PathName("custom"), ast.PathIndex(7)}, gqlErr.Path)
}
