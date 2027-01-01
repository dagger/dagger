package core

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/util/gitutil"
)

// gitTagTestSource is a repository of three commits, main's two and one that
// only side has, with tags of every kind.
func gitTagTestSource(t *testing.T) (dir, base, tip string, tags GitTags) {
	t.Helper()
	dir = historyRepo(t, "sha1")
	base = historyCommit(t, dir, "file", "base")
	gitMirrorTestRun(t, dir, "tag", "light-base", base)
	gitMirrorTestRun(t, dir, "tag", "-a", "-m", "base", "base", base)
	gitMirrorTestRun(t, dir, "tag", "-a", "-m", "tag of a tag", "nested", "base")
	gitMirrorTestRun(t, dir, "tag", "-a", "-m", "tree", "tree", base+"^{tree}")
	gitMirrorTestRun(t, dir, "tag", "blob", base+":file")
	gitMirrorTestRun(t, dir, "checkout", "--quiet", "-b", "side")
	side := historyCommit(t, dir, "side", "side")
	gitMirrorTestRun(t, dir, "tag", "light-side", side)
	gitMirrorTestRun(t, dir, "tag", "-a", "-m", "side", "side-annotated", side)
	gitMirrorTestRun(t, dir, "tag", "side-blob", side+":side")
	gitMirrorTestRun(t, dir, "checkout", "--quiet", "main")
	tip = historyCommit(t, dir, "file", "tip")
	gitMirrorTestRun(t, dir, "tag", "-a", "-m", "tip", "tip", tip)
	remote, err := gitutil.NewEngineGitCLI(gitutil.WithDir(dir)).LsRemote(t.Context(), dir)
	require.NoError(t, err)
	tags = ListGitTags(remote)
	require.Len(t, tags, 9)
	return dir, base, tip, tags
}

func gitTagTestNames(tags GitTags) []string {
	names := []string{}
	for _, tag := range tags {
		names = append(names, strings.TrimPrefix(tag.Name, gitTagRefPrefix))
	}
	return names
}

// Which tags a checkout has doesn't depend on how it was made: one that keeps the
// objects of the repository it is a copy of has no more of them than a fresh one,
// and a shallow one has those within its boundary.
func TestGitTagsPointingInto(t *testing.T) {
	source, base, tip, tags := gitTagTestSource(t)
	inBase := []string{"base", "blob", "light-base", "nested", "tree"}
	inTip := []string{"base", "blob", "light-base", "nested", "tip", "tree"}
	for _, tc := range []struct {
		name  string
		sha   string
		depth string
		want  []string
	}{
		{"full history", tip, "", inTip},
		{"older commit", base, "", inBase},
		{"one commit", tip, "1", []string{"tip"}},
		{"two commits", tip, "2", inTip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := t.TempDir()
			gitMirrorTestRun(t, fresh, "init", "--quiet")
			fetch := []string{"fetch", "--quiet", "--no-tags"}
			if tc.depth != "" {
				fetch = append(fetch, "--depth="+tc.depth)
			}
			gitMirrorTestRun(t, fresh, append(fetch, "file://"+source, tc.sha)...)
			gitMirrorTestRun(t, fresh, "checkout", "--quiet", "--detach", "FETCH_HEAD")

			copied := cowCopy(t, source)
			gitMirrorTestRun(t, copied, "checkout", "--quiet", "--detach", tc.sha)
			if shallow, err := os.ReadFile(filepath.Join(fresh, ".git", "shallow")); err == nil {
				require.NoError(t, os.WriteFile(filepath.Join(copied, ".git", "shallow"), shallow, 0644))
			}
			for name, root := range map[string]string{"fresh": fresh, "copy": copied} {
				got, err := tags.pointingInto(t.Context(), gitutil.NewEngineGitCLI(gitCheckoutAt(root)...))
				require.NoError(t, err, name)
				require.Equal(t, tc.want, gitTagTestNames(got), name)
			}
		})
	}
	none, err := GitTags(nil).pointingInto(t.Context(), gitutil.NewEngineGitCLI(gitCheckoutAt(source)...))
	require.NoError(t, err)
	require.Empty(t, none)
}

// The tags are written as the repository listed them, with every tag object on
// the way to what they point at, beside files of the checkout that stay as they
// are.
func TestGitTagsWriteTo(t *testing.T) {
	ctx := t.Context()
	source, _, tip, listed := gitTagTestSource(t)
	unsupported := func(git *gitutil.GitCLI) *gitutil.GitCLI {
		rejected := false
		return git.New(gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			if slices.Contains(cmd.Args, "fetch") && !rejected {
				rejected = true
				return gitutil.ErrSHAFetchUnsupported
			}
			return cmd.Run()
		}))
	}
	for name, client := range map[string]func(*gitutil.GitCLI) *gitutil.GitCLI{
		"by object ID": func(git *gitutil.GitCLI) *gitutil.GitCLI { return git },
		"by name":      unsupported,
	} {
		t.Run(name, func(t *testing.T) {
			root := freshRetainedCheckout(t, source, &gitutil.Ref{SHA: tip})
			require.Empty(t, gitMirrorTestRun(t, root, "tag"), "a checkout is made without tags")
			before := localTreeSnapshot(t, root)
			inherited := objectFiles(t, filepath.Join(root, ".git", "objects"))
			git := gitutil.NewEngineGitCLI(gitCheckoutAt(root)...)
			tags, err := listed.pointingInto(ctx, git)
			require.NoError(t, err)
			var asked []string
			require.NoError(t, tags.writeTo(ctx, root, git, func(missing GitTags) error {
				asked = gitTagTestNames(missing)
				return copyGitTagObjects(ctx, client(git), "file://"+source, missing)
			}))
			require.Equal(t, []string{"base", "nested", "tip", "tree"}, asked, "only the tag objects are missing")

			after := localTreeSnapshot(t, root)
			for path, was := range withoutObjects(maps.Clone(before)) {
				require.Equal(t, was, after[path], path)
			}
			now := objectFiles(t, filepath.Join(root, ".git", "objects"))
			for path, was := range inherited {
				require.Equal(t, was, now[path], "%s would be copied up", path)
			}
			maps.DeleteFunc(after, func(path, _ string) bool { return before[path] != "" })
			require.NotEmpty(t, after)
			for path := range after {
				info, err := os.Lstat(filepath.Join(root, path))
				require.NoError(t, err)
				require.Equal(t, gitCheckoutTime.Unix(), info.ModTime().Unix(), path)
				require.Regexp(t, `^\.git/(refs/tags/|objects/pack/)`, path)
			}

			remote, err := git.LsRemote(ctx, root)
			require.NoError(t, err)
			require.Equal(t, tags, ListGitTags(remote), "each tag points at the object it was listed with")
			gitMirrorTestRun(t, root, "fsck", "--strict", "--no-dangling")
			require.Equal(t, "tip", gitMirrorTestRun(t, root, "describe", "--exact-match"))
			require.Empty(t, gitMirrorTestRun(t, root, "status", "--porcelain"))
		})
	}

	t.Run("object gone", func(t *testing.T) {
		root := freshRetainedCheckout(t, source, &gitutil.Ref{SHA: tip})
		gone := GitTags{{Name: "refs/tags/v1", Object: strings.Repeat("1", 40), Peeled: tip}}
		err := gone.writeTo(ctx, root, gitutil.NewEngineGitCLI(gitCheckoutAt(root)...), func(GitTags) error { return nil })
		require.ErrorContains(t, err, "refs/tags/v1")
		require.Empty(t, gitMirrorTestRun(t, root, "tag"))
	})
}
