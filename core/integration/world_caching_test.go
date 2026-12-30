package core

// These tests cover what a module function reads beside its arguments, and which
// later calls its result still answers for it: a call whose key names all it read is
// answered in every session, and one that read its workspace in its own.
//
// See also:
// - cross_session_test.go: what the key of a function's call names.
// - checks_caching_test.go: how a check's result is cached.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// worldModule is a workspace of a module, in a directory of its own, whose
// functions say what they read and which run of theirs read it. It is unique to the
// test.
func worldModule(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.world]\nsource = \"./world\"\nmain = true\n").
		WithNewFile("world/dagger.json", `{"name":"world","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("world/main.go", `package main

import (
	"context"
	"crypto/rand"
	"errors"
	"os"

	"dagger/world/internal/dagger"
)

const nonce = "`+rand.Text()+`"

type World struct{}

// Own reads back a file that it wrote in its own container.
func (*World) Own(ctx context.Context) (string, error) {
	if err := os.WriteFile("own.txt", []byte("own"), 0o600); err != nil {
		return "", err
	}
	contents, err := dag.CurrentModule().WorkdirFile("own.txt").Contents(ctx)
	return contents + " " + rand.Text(), err
}

// Status reads a file of the workspace, which there may be none of.
func (*World) Status(ctx context.Context, ws *dagger.Workspace) string {
	contents, err := ws.File("status.txt").Contents(ctx)
	if err != nil {
		contents = "missing"
	}
	return contents + " " + rand.Text()
}

// Head is the commit that the workspace has checked out.
func (*World) Head(ctx context.Context, ws *dagger.Workspace) (string, error) {
	commit, err := ws.Git().Head().Commit(ctx)
	return commit + " " + rand.Text(), err
}

// Healthy checks the file.
// +check
func (*World) Healthy(ctx context.Context, ws *dagger.Workspace) error {
	contents, err := ws.File("status.txt").Contents(ctx)
	if err != nil {
		return err
	}
	if contents != "healthy" {
		return errors.New("the status is " + contents)
	}
	return nil
}
`)
}

func (ModuleSuite) TestFunctionsFollowWhatTheyRead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := worldModule(t, c)

	// call calls the function in a session of its own, and returns what it read and
	// which run read it.
	call := func(ctx context.Context, t *testctx.T, ctr *core.Container, function string) (read, run string) {
		t.Helper()
		out, err := ctr.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"dagger", "call", function}, core.ContainerWithExecOpts{DaggerInDaggerNewSession: true}).
			Stdout(ctx)
		require.NoError(t, err)
		read, run, ok := strings.Cut(strings.TrimSpace(out), " ")
		require.True(t, ok, out)
		return read, run
	}

	t.Run("its own container", func(ctx context.Context, t *testctx.T) {
		_, first := call(ctx, t, mod, "own")
		_, second := call(ctx, t, mod, "own")
		require.Equal(t, first, second, "a function that reads back what it wrote is answered in every session")
	})

	t.Run("its workspace", func(ctx context.Context, t *testctx.T) {
		for _, want := range []string{"missing", "healthy", "broken", "missing"} {
			ctr := mod
			if want != "missing" {
				ctr = mod.WithNewFile("status.txt", want)
			}
			read, _ := call(ctx, t, ctr, "status")
			require.Equal(t, want, read)
		}
	})

	t.Run("the commit of its workspace", func(ctx context.Context, t *testctx.T) {
		ctr := mod
		for _, change := range []string{"first", "second"} {
			ctr = ctr.
				WithNewFile("change.txt", change).
				WithExec([]string{"git", "add", "."}).
				WithExec([]string{"git", "commit", "-m", change})
			want, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
			require.NoError(t, err)
			read, _ := call(ctx, t, ctr, "head")
			require.Equal(t, strings.TrimSpace(want), read)
		}
	})
}

// A check of a module that two workspaces have runs in each, with the files of
// that one, whether the two are asked for together or one after the other.
func (ChecksSuite) TestCheckOfTwoWorkspaces(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := worldModule(t, c)
	workspace := func(status string) string {
		id, err := mod.WithNewFile("status.txt", status).Directory("/work").AsWorkspace().ID(ctx)
		require.NoError(t, err)
		return fmt.Sprintf(`node(id: %q) { ... on Workspace { artifacts { filterTypes(types: ["Check"]) { asChecks { sync { error { message } } } } } } }`, id)
	}
	healthy, broken := workspace("healthy"), workspace("broken")

	type outcome struct {
		Artifacts struct {
			FilterTypes struct {
				AsChecks []struct {
					Sync struct {
						Error *struct{ Message string }
					}
				}
			}
		}
	}
	requireOutcome := func(t *testctx.T, got outcome, want string) {
		t.Helper()
		require.Len(t, got.Artifacts.FilterTypes.AsChecks, 1)
		failure := got.Artifacts.FilterTypes.AsChecks[0].Sync.Error
		if want == "" {
			require.Nil(t, failure)
			return
		}
		require.NotNil(t, failure)
		require.Contains(t, failure.Message, want)
	}

	for range 2 {
		got, err := testutil.QueryWithClient[struct{ Healthy, Broken outcome }](c, t, "{ healthy: "+healthy+" broken: "+broken+" }", nil)
		require.NoError(t, err)
		requireOutcome(t, got.Healthy, "")
		requireOutcome(t, got.Broken, "the status is broken")
	}
	for _, one := range []struct{ query, want string }{{broken, "the status is broken"}, {healthy, ""}, {broken, "the status is broken"}} {
		got, err := testutil.QueryWithClient[struct{ Node outcome }](c, t, "{ "+one.query+" }", nil)
		require.NoError(t, err)
		requireOutcome(t, got.Node, one.want)
	}
}
