package core

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine/engineutil"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func TestReconstructGitRemoteMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		pack engineutil.GitCheckoutPack
		want []GitRemote
	}{
		{
			name: "all remotes without origin",
			pack: engineutil.GitCheckoutPack{HasRemoteMetadata: true, UpstreamRemote: "trunk", Remotes: []*gitsession.CheckoutRemote{
				{Name: "fork", Url: "https://example.com/fork"},
				{Name: "trunk", Url: "https://example.com/trunk", PushUrl: "ssh://git@example.com/trunk"},
			}},
			want: []GitRemote{{Name: "fork", URL: "https://example.com/fork"}, {Name: "trunk", URL: "https://example.com/trunk", PushURL: "ssh://git@example.com/trunk"}},
		},
		{name: "captured empty list", pack: engineutil.GitCheckoutPack{HasRemoteMetadata: true}},
		{name: "older client", want: []GitRemote{{Name: "origin", URL: "https://example.com/origin"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, reconstructGitDir(t.Context(), dir, &tc.pack, "https://example.com/origin"))
			git := gitutil.NewEngineGitCLI(gitutil.WithDir(dir))
			remotes, err := readGitConfigRemotes(t.Context(), git)
			require.NoError(t, err)
			if len(tc.want) == 0 {
				require.Empty(t, remotes)
			} else {
				require.Equal(t, tc.want, remotes)
			}
			if tc.pack.HasRemoteMetadata {
				out, err := git.Run(t.Context(), "config", "--get", "dagger.remotes")
				require.NoError(t, err)
				var captured []GitRemote
				require.NoError(t, json.Unmarshal(out, &captured))
				require.Equal(t, tc.want, MergeGitRemotes(nil, captured))
			}
		})
	}
}

// TestReconstructGitDirIncrementalMatchesFull checks that bringing an earlier
// reconstruction of a checkout to a later state, from only what the checkout
// gained, gives the same repository as reconstructing the later state from
// scratch: refs, HEAD, index and configuration.
func TestReconstructGitDirIncrementalMatchesFull(t *testing.T) {
	ctx := t.Context()
	host := t.TempDir()
	home := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	commit := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(host, name), []byte(content), 0o644))
		git(host, "add", name)
		git(host, "commit", "-qm", name)
	}
	// pack packs the host checkout's current state, relative to the ref
	// targets of the reconstruction at base when one is given.
	pack := func(base string) *engineutil.GitCheckoutPack {
		t.Helper()
		p := &engineutil.GitCheckoutPack{
			HeadSHA:           git(host, "rev-parse", "HEAD"),
			HasRemoteMetadata: true,
			Remotes:           []*gitsession.CheckoutRemote{{Name: "origin", Url: git(host, "remote", "get-url", "origin")}},
			UpstreamRemote:    "origin",
		}
		if ref, err := exec.CommandContext(ctx, "git", "-C", host, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
			p.HeadRef = strings.TrimSpace(string(ref))
		}
		args := []string{"--branches", "--tags", "HEAD"}
		if base != "" {
			p.RelativeToHaves = true
			for _, line := range strings.Split(git(host, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags"), "\n") {
				name, sha, _ := strings.Cut(line, " ")
				p.Refs = append(p.Refs, &gitsession.CheckoutRef{Name: name, Sha: sha})
			}
			haves := strings.Fields(git(base, "for-each-ref", "--format=%(objectname)"))
			haves = append(haves, git(base, "rev-parse", "HEAD"))
			missing := git(host, append([]string{"rev-list", "--objects"}, append(args, append([]string{"--not"}, haves...)...)...)...)
			if missing == "" {
				return p
			}
			args = append(args, append([]string{"--not"}, haves...)...)
		}
		p.BundlePath = filepath.Join(t.TempDir(), "checkout.bundle")
		git(host, append([]string{"bundle", "create", "-q", p.BundlePath}, args...)...)
		return p
	}
	describe := func(dir string) map[string]string {
		t.Helper()
		git(dir, "fsck", "--connectivity-only", "--no-dangling")
		head, err := exec.CommandContext(ctx, "git", "-C", dir, "symbolic-ref", "-q", "HEAD").Output()
		if err != nil {
			head = []byte("detached")
		}
		config := strings.Split(git(dir, "config", "--local", "--list"), "\n")
		slices.Sort(config)
		return map[string]string{
			"refs":   git(dir, "for-each-ref", "--format=%(refname) %(objectname)"),
			"head":   strings.TrimSpace(string(head)) + " " + git(dir, "rev-parse", "HEAD"),
			"index":  git(dir, "ls-files", "--stage"),
			"config": strings.Join(config, "\n"),
		}
	}
	// step reconstructs the host's current state both ways and compares.
	step := func(name, base string) string {
		t.Helper()
		incremental := t.TempDir()
		require.NoError(t, exec.CommandContext(ctx, "cp", "-a", base+"/.", incremental).Run())
		p := pack(base)
		require.NoError(t, reconstructGitDirIncremental(ctx, incremental, p, ""), name)
		full := t.TempDir()
		require.NoError(t, reconstructGitDir(ctx, full, pack(""), ""), name)
		require.Equal(t, describe(full), describe(incremental), name)
		return incremental
	}

	git(host, "init", "-q", "-b", "main")
	git(host, "remote", "add", "origin", "https://example.com/one")
	commit("a.txt", "one")
	git(host, "tag", "-a", "v1", "-m", "v1")
	git(host, "branch", "feature")
	base := t.TempDir()
	require.NoError(t, reconstructGitDir(ctx, base, pack(""), ""))

	// New commits, a deleted branch, a new tag and a changed remote.
	commit("b.txt", "two")
	git(host, "branch", "-D", "feature")
	git(host, "tag", "v2")
	git(host, "remote", "set-url", "origin", "https://example.com/two")
	base = step("new commits", base)

	// Nothing new to send: only a branch moves to a commit already there.
	git(host, "branch", "topic", "v1")
	base = step("refs only", base)

	// A branch replaced by one under its name.
	git(host, "branch", "-D", "topic")
	git(host, "branch", "topic/sub", "v1")
	base = step("namespace", base)

	// A detached HEAD on a new commit.
	git(host, "checkout", "-q", "--detach")
	commit("c.txt", "three")
	step("detached", base)
}

// TestReconstructGitDirShallow checks that the pack of a shallow clone
// reconstructs a repository whose history is cut where the clone's is, and
// that a checkout made from it, as LocalGitRef.Tree makes one, is cut there
// too.
func TestReconstructGitDirShallow(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	full := t.TempDir()
	git(full, "init", "-q", "-b", "main")
	for _, name := range []string{"a.txt", "b.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(full, name), []byte(name), 0o644))
		git(full, "add", name)
		git(full, "commit", "-qm", name)
	}
	shallow := filepath.Join(t.TempDir(), "shallow")
	git(full, "clone", "-q", "--depth", "1", "file://"+full, shallow)
	head := git(shallow, "rev-parse", "HEAD")

	pack := &engineutil.GitCheckoutPack{
		HeadSHA:           head,
		HeadRef:           "refs/heads/main",
		HasRemoteMetadata: true,
		Shallow:           []string{head},
		BundlePath:        filepath.Join(t.TempDir(), "checkout.bundle"),
	}
	git(shallow, "bundle", "create", "-q", pack.BundlePath, "--branches", "--tags", "HEAD")
	dir := t.TempDir()
	require.NoError(t, reconstructGitDir(ctx, dir, pack, ""))
	git(dir, "fsck", "--connectivity-only", "--no-dangling")
	require.Equal(t, "true", git(dir, "rev-parse", "--is-shallow-repository"))
	require.Equal(t, head, git(dir, "rev-parse", "HEAD"))
	require.Equal(t, git(shallow, "ls-tree", "-r", "HEAD"), git(dir, "ls-tree", "-r", "HEAD"))

	checkout := freshRetainedCheckout(t, dir, &gitutil.Ref{Name: "refs/heads/main", SHA: head})
	git(checkout, "fsck", "--connectivity-only", "--no-dangling")
	require.Equal(t, "true", git(checkout, "rev-parse", "--is-shallow-repository"))
	require.Equal(t, head, git(checkout, "log", "--format=%H"))
}

// TestReconstructGitTreesDir checks the repository built from the pack of two
// commits' trees: its history is cut at both commits, HEAD is where the
// client's HEAD is, no branch or tag of the client is in it, and the engine's
// checkout of either commit works from it as LocalGitRef.Tree makes one.
func TestReconstructGitTreesDir(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+home,
			"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@a", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@a")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}

	// The client's checkout: four commits, a tag and a side branch that the
	// scoped repository must not carry.
	src := t.TempDir()
	git(src, "init", "-q", "-b", "main")
	var commits []string
	for _, content := range []string{"one", "two", "three", "four"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, "data.txt"), []byte(content), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(src, "same.txt"), []byte("same"), 0o644))
		git(src, "add", "-A")
		git(src, "commit", "-qm", content)
		commits = append(commits, git(src, "rev-parse", "HEAD"))
	}
	git(src, "tag", "second", commits[1])
	git(src, "branch", "other", commits[2])
	head, base := commits[3], commits[1]
	cut := []string{head, base}
	slices.Sort(cut)

	// What the client sends: the commits and everything their trees hold, as
	// one pack, with no parents.
	treesPack := func(revs ...string) string {
		t.Helper()
		listing := git(src, append([]string{"rev-list", "--objects", "--no-walk"}, revs...)...)
		cmd := exec.CommandContext(ctx, "git", "-C", src, "pack-objects", "--stdout", "--delta-base-offset")
		cmd.Stdin = strings.NewReader(listing + "\n")
		out, err := cmd.Output()
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "trees.pack")
		require.NoError(t, os.WriteFile(path, out, 0o644))
		return path
	}
	newPack := func(headRef, packPath string) *engineutil.GitCheckoutPack {
		return &engineutil.GitCheckoutPack{
			HeadSHA:           head,
			HeadRef:           headRef,
			ObjectFormat:      "sha1",
			HasRemoteMetadata: true,
			Remotes:           []*gitsession.CheckoutRemote{{Name: "origin", Url: "https://example.com/origin"}},
			BundlePath:        packPath,
		}
	}

	t.Run("on a branch", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, reconstructGitTreesDir(ctx, dir, newPack("refs/heads/main", treesPack(head, base)), []string{base}))
		git(dir, "fsck", "--connectivity-only", "--no-dangling")
		require.Equal(t, "true", git(dir, "rev-parse", "--is-shallow-repository"))
		boundary, err := os.ReadFile(filepath.Join(dir, ".git", "shallow"))
		require.NoError(t, err)
		require.Equal(t, strings.Join(cut, "\n")+"\n", string(boundary), "the history is cut at HEAD and the named commit")
		require.Equal(t, "refs/heads/main", git(dir, "symbolic-ref", "HEAD"))
		require.Equal(t, head, git(dir, "rev-parse", "HEAD"))
		require.Equal(t, head+" refs/heads/main", git(dir, "for-each-ref", "--format=%(objectname) %(refname)"),
			"neither the tag nor the side branch of the client is there")
		require.Equal(t, head, git(dir, "log", "--format=%H"), "the history stops at HEAD")
		for _, rev := range cut {
			// The repository handed to the caller is this one, with HEAD's
			// tree beside it (scopedHeadCheckout), so each commit named is in
			// the repository itself. A retained checkout of HEAD made from it
			// would keep HEAD alone.
			git(dir, "cat-file", "-e", rev+"^{commit}")
		}
		require.Equal(t, git(src, "ls-tree", "-r", base), git(dir, "ls-tree", "-r", base), "the tree of the other commit is there")
		require.Equal(t, git(src, "ls-tree", "-r", head), git(dir, "ls-tree", "-r", head))
		require.Equal(t, "https://example.com/origin", git(dir, "remote", "get-url", "origin"))
		require.Empty(t, git(dir, "diff-index", "--cached", "--name-only", "HEAD"), "the index matches HEAD")

		for _, rev := range []string{head, base} {
			checkout := freshRetainedCheckout(t, dir, &gitutil.Ref{Name: "refs/heads/main", SHA: rev})
			git(checkout, "fsck", "--connectivity-only", "--no-dangling")
			require.Equal(t, rev, git(checkout, "rev-parse", "HEAD"))
			require.Equal(t, git(src, "ls-tree", "-r", rev), git(checkout, "ls-tree", "-r", "HEAD"))
		}
	})

	t.Run("the commits are HEAD and those named, once each", func(t *testing.T) {
		for name, named := range map[string][]string{
			"head named":      {head, base},
			"head named last": {base, head},
		} {
			dir := t.TempDir()
			require.NoError(t, reconstructGitTreesDir(ctx, dir, newPack("refs/heads/main", treesPack(head, base)), named), name)
			boundary, err := os.ReadFile(filepath.Join(dir, ".git", "shallow"))
			require.NoError(t, err)
			require.Equal(t, strings.Join(cut, "\n")+"\n", string(boundary), name)
		}
		// HEAD alone.
		dir := t.TempDir()
		require.NoError(t, reconstructGitTreesDir(ctx, dir, newPack("refs/heads/main", treesPack(head)), nil))
		boundary, err := os.ReadFile(filepath.Join(dir, ".git", "shallow"))
		require.NoError(t, err)
		require.Equal(t, head+"\n", string(boundary))
	})

	// What the checkout's history is, besides the commits, is in the pack's
	// metadata and not in the pack: the checkout's tags, and where a shallow
	// clone's history is cut. The repository records both, so that what is read
	// from it is identified by them.
	t.Run("the history of the checkout", func(t *testing.T) {
		tag := &gitsession.CheckoutRef{Name: "refs/tags/second", Sha: commits[1]}
		build := func(mutate func(*engineutil.GitCheckoutPack)) (string, string) {
			t.Helper()
			p := newPack("refs/heads/main", treesPack(head, base))
			mutate(p)
			dir := t.TempDir()
			require.NoError(t, reconstructGitTreesDir(ctx, dir, p, []string{base}))
			info, err := os.Stat(filepath.Join(dir, ".git", "config"))
			require.NoError(t, err)
			require.True(t, info.ModTime().Equal(gitCheckoutTime), "the configuration is timed as every reconstruction of it is")
			return git(dir, "config", "--get", gitCheckoutHistoryKey), dir
		}
		none, _ := build(func(*engineutil.GitCheckoutPack) {})
		require.Equal(t, checkoutHistoryDigest(nil, nil).String(), none)
		// Neither the tag nor the side branch of the client is a ref of the
		// repository, whatever the metadata says of them.
		tagged, dir := build(func(p *engineutil.GitCheckoutPack) { p.Refs = []*gitsession.CheckoutRef{tag} })
		require.Equal(t, checkoutHistoryDigest(nil, []*gitsession.CheckoutRef{tag}).String(), tagged)
		require.NotEqual(t, none, tagged, "a tag is part of the history")
		require.Empty(t, git(dir, "tag", "--list"))
		cutAt, _ := build(func(p *engineutil.GitCheckoutPack) { p.Shallow = []string{commits[2]} })
		require.NotEqual(t, none, cutAt, "where the history of the checkout is cut is part of it")
		again, _ := build(func(p *engineutil.GitCheckoutPack) { p.Refs = []*gitsession.CheckoutRef{tag} })
		require.Equal(t, tagged, again)
		moved, _ := build(func(p *engineutil.GitCheckoutPack) {
			p.Refs = []*gitsession.CheckoutRef{{Name: tag.Name, Sha: commits[2]}}
		})
		require.NotEqual(t, tagged, moved, "a tag that moved")
	})

	t.Run("detached head", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, reconstructGitTreesDir(ctx, dir, newPack("", treesPack(head, base)), []string{base}))
		require.Equal(t, head, git(dir, "rev-parse", "HEAD"))
		require.Empty(t, git(dir, "for-each-ref"), "no ref but the detached HEAD")
		git(dir, "fsck", "--connectivity-only", "--no-dangling")
	})

	t.Run("a pack without the objects of a named commit", func(t *testing.T) {
		err := reconstructGitTreesDir(ctx, t.TempDir(), newPack("refs/heads/main", treesPack(head)), []string{base})
		require.ErrorContains(t, err, "trees pack is incomplete")
	})

	t.Run("a pack without the blobs of a tree", func(t *testing.T) {
		// A pack of the commit and its tree objects only, as a partial clone
		// would send if the client did not fetch the blobs it lacks.
		listing := git(src, "rev-list", "--objects", "--no-walk", "--filter=blob:none", head, base)
		cmd := exec.CommandContext(ctx, "git", "-C", src, "pack-objects", "--stdout")
		cmd.Stdin = strings.NewReader(listing + "\n")
		out, err := cmd.Output()
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "treeless.pack")
		require.NoError(t, os.WriteFile(path, out, 0o644))
		err = reconstructGitTreesDir(ctx, t.TempDir(), newPack("refs/heads/main", path), []string{base})
		require.ErrorContains(t, err, "trees pack is incomplete")
	})

	t.Run("missing parts", func(t *testing.T) {
		p := newPack("refs/heads/main", treesPack(head, base))
		p.HeadSHA = ""
		require.Error(t, reconstructGitTreesDir(ctx, t.TempDir(), p, []string{base}))
		p = newPack("refs/heads/main", "")
		require.Error(t, reconstructGitTreesDir(ctx, t.TempDir(), p, []string{base}))
	})
}

func TestValidateGitTreesCommits(t *testing.T) {
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	require.NoError(t, ValidateGitTreesCommits(nil))
	require.NoError(t, ValidateGitTreesCommits([]string{a, b}))
	require.NoError(t, ValidateGitTreesCommits([]string{strings.Repeat("c", 64)}))
	for name, commits := range map[string][]string{
		"short name":    {"abc"},
		"upper case":    {strings.Repeat("A", 40)},
		"not hex":       {strings.Repeat("g", 40)},
		"a revision":    {"HEAD"},
		"unsorted":      {b, a},
		"repeated name": {a, a},
	} {
		require.Error(t, ValidateGitTreesCommits(commits), name)
	}
}
