package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func (CollectionsSuite) TestGeneratorCheckNames(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name, receiver, linkFormat, scope string
		flags                             []string
	}{
		{"module", "Collections", "dag://#Collections.%s.stale", "", []string{"--collections"}},
		{"collection", "Item", "dag://#CollectionsItem.%s.stale&collections-item=items.a", "items/**", []string{"--collections", "--collections-item=items.a"}},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			source := collectionGoSource + fmt.Sprintf(`
// +generate
func (*%s) Docs() *dagger.Changeset { panic("generator evaluated") }
// +generate
func (*%s) Clients() *dagger.Changeset { panic("generator evaluated") }
`, tc.receiver, tc.receiver)
			base := goGitBase(t, c).
				WithDirectory("/work", collectionSource(c).WithNewFile("collections/main.go", source)).
				WithWorkdir("/work")
			args := append([]string{"check", "-la", "-f=cli", "--check=stale"}, tc.flags...)
			if tc.scope != "" {
				args = append(args, tc.scope)
			}
			out, err := base.With(daggerExec(args...)).Stdout(ctx)
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(out), "\n")
			require.Len(t, lines, 2)
			for i, generator := range []string{"clients", "docs"} {
				want := fmt.Sprintf(tc.linkFormat, generator)
				args := collectionCLIFields(t, lines[i]+"\n", "dagger check")
				require.Equal(t, []string{want}, args)
				for _, command := range [][]string{{"check", "-la", "-f=link"}, {"list", "checks", "-a", "-f=link"}} {
					links, err := base.With(daggerExec(append(command, args...)...)).Stdout(ctx)
					require.NoError(t, err)
					require.Equal(t, want+"\n", links)
				}
			}
		})
	}
}
