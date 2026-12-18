package dangv2

import (
	"context"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// otherModuleReflect is a module's object that happens to be named as
// moduleReflect's.
type otherModuleReflect struct{}

func (*otherModuleReflect) Type() *ast.Type {
	return &ast.Type{NamedType: moduleReflectType, NonNull: true}
}

func (*otherModuleReflect) TypeDescription() string { return "" }

func TestReflectModReservesItsNames(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		install func(*dagql.Server)
		err     string
	}{
		{
			name:    "none taken",
			install: func(*dagql.Server) {},
		},
		{
			name: "type taken",
			install: func(srv *dagql.Server) {
				dagql.Fields[*otherModuleReflect]{}.Install(srv)
			},
			err: "type ModuleReflect is reserved",
		},
		{
			name: "field taken",
			install: func(srv *dagql.Server) {
				dagql.Fields[*core.Query]{
					dagql.Func(moduleReflectField, func(context.Context, *core.Query, struct{}) (dagql.String, error) {
						return "", nil
					}),
				}.Install(srv)
			},
			err: "field Query.moduleReflect is reserved",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := dagql.NewServer(ctx, &core.Query{})
			require.NoError(t, err)
			tc.install(srv)
			err = (&reflectMod{}).Install(ctx, srv)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			_, ok := srv.Root().ObjectType().FieldSpec(moduleReflectField, srv.View)
			require.True(t, ok)
		})
	}
}
