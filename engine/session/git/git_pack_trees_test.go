package git

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The handlers run git with the process environment, so the tests point it at
// a private HOME: no user or system configuration reaches them.
func isolateHostGit(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
}

func packTrees(t *testing.T, repo string, req *PackTreesRequest) *fakePackCheckoutServer {
	t.Helper()
	req.CheckoutPath = repo
	srv := &fakePackCheckoutServer{}
	require.NoError(t, GitAttachable{}.PackTrees(req, srv))
	return srv
}

// objectNames is the sorted object names of the commits, their trees and
// blobs, as rev-list names them in repo.
func objectNames(t *testing.T, home, repo string, commits ...string) []string {
	t.Helper()
	out := gitCmd(t, home, repo, append([]string{"rev-list", "--objects", "--no-walk"}, commits...)...)
	var names []string
	for _, line := range strings.Split(out, "\n") {
		name, _, _ := strings.Cut(line, " ")
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// importTreesPack indexes the streamed pack in an empty bare repository cut at
// the commits the pack holds, and returns the repository and the names of every
// object in it. The metadata does not list the commits of the pack: they are
// the commits it holds, as it holds no parent of any.
func importTreesPack(t *testing.T, home string, srv *fakePackCheckoutServer) (string, []string) {
	t.Helper()
	dest := t.TempDir()
	initArgs := []string{"init", "--bare"}
	if format := srv.metadata(t).ObjectFormat; format != "sha1" {
		initArgs = append(initArgs, "--object-format="+format)
	}
	gitCmd(t, home, dest, initArgs...)
	_, err := runHostGitBytes(t.Context(), dest, nil, bytes.NewReader(srv.bundleBytes()), "index-pack", "--stdin")
	require.NoError(t, err)
	var commits []string
	listing := gitCmd(t, home, dest, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	for _, line := range strings.Split(listing, "\n") {
		if name, kind, _ := strings.Cut(line, " "); kind == "commit" {
			commits = append(commits, name)
		}
	}
	slices.Sort(commits)
	require.NotEmpty(t, commits)
	require.NoError(t, os.WriteFile(filepath.Join(dest, "shallow"), []byte(strings.Join(commits, "\n")+"\n"), 0o600))
	// Refs to the commits make fsck check each is complete down to its blobs.
	for i, sha := range commits {
		gitCmd(t, home, dest, "update-ref", "refs/pack/"+strconv.Itoa(i), sha)
	}
	names := strings.Fields(gitCmd(t, home, dest, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)"))
	slices.Sort(names)
	return dest, names
}

// history makes n commits of data, each rewriting it, with a file that never
// changes beside it, and returns their names oldest first.
func history(t *testing.T, repo, home string, n int) []string {
	t.Helper()
	commitFile(t, repo, home, "stable", "same in every commit", "stable")
	var commits []string
	for i := 1; i <= n; i++ {
		commitFile(t, repo, home, "data", "version "+strconv.Itoa(i), "version "+strconv.Itoa(i))
		commits = append(commits, gitCmd(t, home, repo, "rev-parse", "HEAD"))
	}
	return commits
}

func TestPackTreesOnlyNamedTrees(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	commits := history(t, repo, home, 6)
	head, base, between := commits[5], commits[1], commits[3]
	gitCmd(t, home, repo, "tag", "release", base)
	gitCmd(t, home, repo, "tag", "-a", "-m", "annotated", "notes", between)
	notes := gitCmd(t, home, repo, "rev-parse", "refs/tags/notes")
	require.NotEqual(t, between, notes, "an annotated tag is an object of its own")
	gitCmd(t, home, repo, "branch", "other", between)
	state := checkoutDigest(t, repo)

	srv := packTrees(t, repo, &PackTreesRequest{CommitShas: []string{base}, ExpectedStateDigest: state})
	md := srv.metadata(t)
	require.Nil(t, md.Error)
	require.Equal(t, head, md.HeadSha)
	require.Equal(t, "refs/heads/main", md.HeadRef)
	require.Equal(t, "sha1", md.ObjectFormat)
	require.Equal(t, state, md.StateDigest)
	require.True(t, md.HasRemoteMetadata)
	require.False(t, md.RelativeToHaves)
	// The checkout's tags stand for its history, which the pack leaves out. Its
	// branches do not, and no cut: the checkout holds all its history.
	require.Equal(t, []*CheckoutRef{{Name: "refs/tags/notes", Sha: notes}, {Name: "refs/tags/release", Sha: base}}, md.Refs)
	require.Empty(t, md.Shallow)
	require.Equal(t, state, checkoutDigest(t, repo))

	dest, names := importTreesPack(t, home, srv)
	// Exactly the two commits with their trees and blobs: no other commit,
	// no tag, and no object only the commits between them have.
	require.Equal(t, objectNames(t, home, repo, head, base), names)
	require.NotContains(t, names, between)
	require.NotContains(t, names, commits[0])
	gitCmd(t, home, dest, "fsck", "--full")
	require.Equal(t, "version 6", gitCmd(t, home, dest, "show", head+":data"))
	require.Equal(t, "version 2", gitCmd(t, home, dest, "show", base+":data"))
	require.Equal(t, "1", gitCmd(t, home, dest, "rev-list", "--count", head))
}

func TestPackTreesHeadAloneAndRepeatedNames(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	commits := history(t, repo, home, 3)
	head := commits[2]

	for name, shas := range map[string][]string{
		"no names":   nil,
		"head named": {head},
		"head twice": {head, head},
	} {
		t.Run(name, func(t *testing.T) {
			srv := packTrees(t, repo, &PackTreesRequest{CommitShas: shas})
			require.Nil(t, srv.metadata(t).Error)
			_, names := importTreesPack(t, home, srv)
			require.Equal(t, objectNames(t, home, repo, head), names)
		})
	}

	t.Run("detached", func(t *testing.T) {
		gitCmd(t, home, repo, "checkout", "--detach", commits[1])
		srv := packTrees(t, repo, &PackTreesRequest{CommitShas: []string{head}})
		require.Nil(t, srv.metadata(t).Error)
		require.Equal(t, commits[1], srv.metadata(t).HeadSha)
		require.Empty(t, srv.metadata(t).HeadRef)
		_, names := importTreesPack(t, home, srv)
		require.Equal(t, objectNames(t, home, repo, commits[1], head), names)
	})
}

func TestPackTreesShallowCheckout(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	commits := history(t, repo, home, 5)
	clone := t.TempDir()
	gitCmd(t, home, "", "clone", "-q", "--depth", "1", "file://"+repo, clone)

	// The checkout's own history is cut at its HEAD, and that is no obstacle.
	// The cut is the checkout's, which the receiver cannot see in the pack.
	srv := packTrees(t, clone, &PackTreesRequest{})
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, []string{commits[4]}, srv.metadata(t).Shallow)
	cut := srv.metadata(t).StateDigest

	// A commit it never fetched is not there to pack.
	srv = packTrees(t, clone, &PackTreesRequest{CommitShas: []string{commits[1]}})
	require.NotNil(t, srv.metadata(t).Error)
	require.Equal(t, HISTORY_UNAVAILABLE, srv.metadata(t).Error.Type)
	require.Zero(t, srv.chunkCount())

	// Deepened, with the same HEAD, branches and remotes: the state moves, and
	// the metadata no longer says the history is cut.
	gitCmd(t, home, clone, "fetch", "-q", "--unshallow")
	srv = packTrees(t, clone, &PackTreesRequest{})
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, commits[4], srv.metadata(t).HeadSha)
	require.Empty(t, srv.metadata(t).Shallow)
	require.NotEqual(t, cut, srv.metadata(t).StateDigest)
}

func TestPackTreesRejectsRequests(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	commits := history(t, repo, home, 2)
	unborn, _ := initRepo(t, "main")
	tooMany := make([]string, maxPackTreesCommits+1)
	for i := range tooMany {
		tooMany[i] = strings.Repeat("a", 40)
	}

	for name, tc := range map[string]struct {
		path string
		req  *PackTreesRequest
		want ErrorInfo_ErrorType
	}{
		"no path":      {"", &PackTreesRequest{}, INVALID_REQUEST},
		"not a repo":   {t.TempDir(), &PackTreesRequest{}, NOT_A_REPO},
		"unborn":       {unborn, &PackTreesRequest{}, INVALID_REQUEST},
		"abbreviated":  {repo, &PackTreesRequest{CommitShas: []string{commits[0][:12]}}, INVALID_REQUEST},
		"uppercase":    {repo, &PackTreesRequest{CommitShas: []string{strings.ToUpper(commits[0])}}, INVALID_REQUEST},
		"a ref name":   {repo, &PackTreesRequest{CommitShas: []string{"main"}}, INVALID_REQUEST},
		"sha-256 name": {repo, &PackTreesRequest{CommitShas: []string{strings.Repeat("a", 64)}}, INVALID_REQUEST},
		"too many":     {repo, &PackTreesRequest{CommitShas: tooMany}, INVALID_REQUEST},
		"unknown":      {repo, &PackTreesRequest{CommitShas: []string{strings.Repeat("e", 40)}}, HISTORY_UNAVAILABLE},
		"a tree":       {repo, &PackTreesRequest{CommitShas: []string{gitCmd(t, home, repo, "rev-parse", "HEAD^{tree}")}}, HISTORY_UNAVAILABLE},
		"stale state":  {repo, &PackTreesRequest{ExpectedStateDigest: "stale"}, CHECKOUT_STATE_MISMATCH},
	} {
		t.Run(name, func(t *testing.T) {
			srv := &fakePackCheckoutServer{}
			tc.req.CheckoutPath = tc.path
			require.NoError(t, GitAttachable{}.PackTrees(tc.req, srv))
			require.NotNil(t, srv.metadata(t).Error)
			require.Equal(t, tc.want, srv.metadata(t).Error.Type, srv.metadata(t).Error.Message)
			require.Zero(t, srv.chunkCount())
		})
	}
}

// A checkout whose refs moved since the state the engine keyed the read under
// is reported, so the engine never reads one state's trees under another's key.
func TestPackTreesMovedCheckout(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	history(t, repo, home, 2)
	state := checkoutDigest(t, repo)
	gitCmd(t, home, repo, "commit", "--allow-empty", "-m", "moved")
	srv := &fakePackCheckoutServer{}
	require.NoError(t, GitAttachable{}.PackTrees(&PackTreesRequest{CheckoutPath: repo, ExpectedStateDigest: state}, srv))
	require.Equal(t, CHECKOUT_STATE_MISMATCH, srv.metadata(t).Error.Type)
}

// Streaming a pack can take a long time: the checkout lock must be free by
// then, or CheckoutState on the same checkout times out meanwhile.
func TestPackTreesStreamsUnlocked(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	history(t, repo, home, 2)
	sends := 0
	srv := &fakePackCheckoutServer{onSend: func(*PackCheckoutResponse) {
		sends++
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		unlock, err := gitCheckoutLocks.lock(ctx, filepath.Clean(repo))
		require.NoError(t, err, "checkout lock held while streaming")
		unlock()
	}}
	require.NoError(t, GitAttachable{}.PackTrees(&PackTreesRequest{CheckoutPath: repo}, srv))
	require.Nil(t, srv.metadata(t).Error)
	require.Positive(t, srv.chunkCount())
	require.Equal(t, 1+srv.chunkCount(), sends)
}

func TestPackTreesCancelled(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	history(t, repo, home, 2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv := &fakePackCheckoutServer{ctx: ctx}
	require.ErrorIs(t, GitAttachable{}.PackTrees(&PackTreesRequest{CheckoutPath: repo}, srv), context.Canceled)
}

// Without a promisor remote, a missing object is an error, not something to
// fetch from anywhere.
func TestPackTreesMissingObjectWithoutPromisor(t *testing.T) {
	skipIfNoGit(t)
	repo, home := initRepo(t, "main")
	isolateHostGit(t, home)
	history(t, repo, home, 2)
	blob := gitCmd(t, home, repo, "rev-parse", "HEAD:data")
	require.NoError(t, os.Remove(filepath.Join(repo, ".git", "objects", blob[:2], blob[2:])))
	srv := packTrees(t, repo, &PackTreesRequest{})
	require.NotNil(t, srv.metadata(t).Error)
	require.Equal(t, PACK_FAILED, srv.metadata(t).Error.Type)
	require.Contains(t, srv.metadata(t).Error.Message, "not a partial clone")
	require.Zero(t, srv.chunkCount())
}

// partialClone makes origin, with n versions of a file, and a clone of it that
// lacks the filtered objects: a checkout of nothing, so even HEAD's own blobs
// are missing.
func partialClone(t *testing.T, home, filter string, n int) (origin, clone string, commits []string) {
	t.Helper()
	origin, _ = initRepo(t, "main")
	commits = history(t, origin, home, n)
	gitCmd(t, home, origin, "config", "uploadpack.allowFilter", "true")
	gitCmd(t, home, origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	clone = t.TempDir()
	gitCmd(t, home, "", "clone", "-q", "--no-checkout", "--filter="+filter, "file://"+origin, clone)
	return origin, clone, commits
}

// fetchCount is the number of git fetch commands the git commands that wrote
// to the trace file ran.
func fetchCount(t *testing.T, trace string) int {
	t.Helper()
	data, err := os.ReadFile(trace)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(data), `"name":"fetch"`)
}

func TestPackTreesPartialCloneFetchesInOneBatch(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	_, clone, commits := partialClone(t, home, "blob:none", 12)
	base, skipped := commits[2], commits[5]
	baseBlob := gitCmd(t, home, clone, "rev-parse", base+":data")
	skippedBlob := gitCmd(t, home, clone, "rev-parse", skipped+":data")

	// A commit only the clone has, with a blob no remote has. Plumbing only,
	// so that nothing is fetched while it is made.
	local := func() string {
		blob := gitStdin(t, home, clone, "unpushed content", "hash-object", "-w", "--stdin")
		entries := gitCmd(t, home, clone, "ls-tree", "HEAD")
		var tree []string
		for _, line := range strings.Split(entries, "\n") {
			if !strings.HasSuffix(line, "\tdata") {
				tree = append(tree, line)
			}
		}
		tree = append(tree, "100644 blob "+blob+"\tdata")
		treeOID := gitStdin(t, home, clone, strings.Join(tree, "\n")+"\n", "mktree", "--missing")
		commit := gitCmd(t, home, clone, "commit-tree", treeOID, "-p", "HEAD", "-m", "unpushed")
		gitCmd(t, home, clone, "update-ref", "refs/heads/main", commit)
		return commit
	}()
	localData := gitCmd(t, home, clone, "rev-parse", local+":data")
	state := checkoutDigest(t, clone)

	// Nothing is known to be missing locally but what the clone filtered out.
	listing, err := runHostGitBytes(t.Context(), clone, []string{"GIT_NO_LAZY_FETCH=1"}, nil, "rev-list", "--objects", "--no-walk", "--missing=print", base, local)
	require.NoError(t, err)
	require.Contains(t, string(listing), "?"+baseBlob)
	require.NotContains(t, string(listing), "?"+localData)

	trace := filepath.Join(t.TempDir(), "trace2")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	srv := packTrees(t, clone, &PackTreesRequest{CommitShas: []string{base}, ExpectedStateDigest: state})
	t.Setenv("GIT_TRACE2_EVENT", "")
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, local, srv.metadata(t).HeadSha)
	require.Equal(t, 1, fetchCount(t, trace), "the blobs of both trees are fetched in one request")

	dest, names := importTreesPack(t, home, srv)
	require.Contains(t, names, localData)
	require.Contains(t, names, baseBlob)
	require.NotContains(t, names, skippedBlob)
	gitCmd(t, home, dest, "fsck", "--full")
	require.Equal(t, "unpushed content", gitCmd(t, home, dest, "show", local+":data"))
	require.Equal(t, "version 3", gitCmd(t, home, dest, "show", base+":data"))
	require.Equal(t, "same in every commit", gitCmd(t, home, dest, "show", base+":stable"))

	// The clone fetched what the pack holds and nothing more of the history,
	// and its refs are as they were.
	require.Equal(t, state, checkoutDigest(t, clone))
	_, err = runHostGitBytes(t.Context(), clone, []string{"GIT_NO_LAZY_FETCH=1"}, nil, "cat-file", "-e", skippedBlob)
	require.Error(t, err, "a blob of a commit no one named was fetched")
	_, err = runHostGitBytes(t.Context(), clone, []string{"GIT_NO_LAZY_FETCH=1"}, nil, "cat-file", "-e", baseBlob)
	require.NoError(t, err)

	// What is there is not fetched again.
	trace = filepath.Join(t.TempDir(), "trace2-again")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	srv = packTrees(t, clone, &PackTreesRequest{CommitShas: []string{base}})
	t.Setenv("GIT_TRACE2_EVENT", "")
	require.Nil(t, srv.metadata(t).Error)
	require.Zero(t, fetchCount(t, trace))
}

// The promisor remote is the one the clone names, whatever it is called, and
// either way git records it: extensions.partialClone, or remote.<name>.promisor
// alone as a clone made by a newer git does.
func TestPackTreesPromisorRemoteNotOrigin(t *testing.T) {
	skipIfNoGit(t)
	for _, mode := range []string{"promisor flag", "extension and flag"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			isolateHostGit(t, home)
			_, clone, commits := partialClone(t, home, "blob:none", 4)
			gitCmd(t, home, clone, "remote", "rename", "origin", "upstream")
			if mode == "extension and flag" {
				gitCmd(t, home, clone, "config", "extensions.partialClone", "upstream")
			}
			trace := filepath.Join(t.TempDir(), "trace2")
			t.Setenv("GIT_TRACE2_EVENT", trace)
			srv := packTrees(t, clone, &PackTreesRequest{CommitShas: []string{commits[1]}})
			t.Setenv("GIT_TRACE2_EVENT", "")
			require.Nil(t, srv.metadata(t).Error)
			require.Equal(t, 1, fetchCount(t, trace))
			dest, _ := importTreesPack(t, home, srv)
			require.Equal(t, "version 2", gitCmd(t, home, dest, "show", commits[1]+":data"))
		})
	}
}

// A remote that is only given a partial clone filter is a promisor remote to
// git, and so is one a configuration file marks that the checkout's own
// configuration does not.
func TestPackTreesPromisorRemoteFromFilterAlone(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	_, clone, commits := partialClone(t, home, "blob:none", 4)
	require.Equal(t, "blob:none", gitCmd(t, home, clone, "config", "remote.origin.partialclonefilter"))
	gitCmd(t, home, clone, "config", "--unset", "remote.origin.promisor")
	// A clone made by an older git also names the remote in the extension.
	_, _ = runHostGit(t.Context(), clone, "config", "--unset-all", "extensions.partialclone")
	require.Equal(t, []string{"origin"}, promisorRemotesOf(t, clone))

	trace := filepath.Join(t.TempDir(), "trace2")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	srv := packTrees(t, clone, &PackTreesRequest{CommitShas: []string{commits[1]}})
	t.Setenv("GIT_TRACE2_EVENT", "")
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, 1, fetchCount(t, trace))
	dest, _ := importTreesPack(t, home, srv)
	require.Equal(t, "version 2", gitCmd(t, home, dest, "show", commits[1]+":data"))
}

// A remote that cannot be reached does not fail the pack while another
// promisor remote has the objects: git's own lazy fetch asks them in turn.
func TestPackTreesPromisorFallsBackToNextRemote(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	_, clone, commits := partialClone(t, home, "blob:none", 4)
	// The cache comes second in the configuration, and the extension names
	// origin: origin is asked last, after the cache that cannot be reached.
	gitCmd(t, home, clone, "config", "remote.cache.url", "file://"+filepath.Join(t.TempDir(), "gone"))
	gitCmd(t, home, clone, "config", "remote.cache.promisor", "true")
	gitCmd(t, home, clone, "config", "extensions.partialClone", "origin")
	require.Equal(t, []string{"cache", "origin"}, promisorRemotesOf(t, clone))

	srv := packTrees(t, clone, &PackTreesRequest{CommitShas: []string{commits[1]}})
	require.Nil(t, srv.metadata(t).Error)
	dest, _ := importTreesPack(t, home, srv)
	gitCmd(t, home, dest, "fsck", "--full")
	require.Equal(t, "version 2", gitCmd(t, home, dest, "show", commits[1]+":data"))
	require.Equal(t, "version 4", gitCmd(t, home, dest, "show", commits[3]+":data"))
}

// Every remote that cannot be reached is in the error.
func TestPackTreesAllPromisorRemotesUnreachable(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	origin, clone, _ := partialClone(t, home, "blob:none", 3)
	gitCmd(t, home, clone, "config", "remote.cache.url", "file://"+filepath.Join(t.TempDir(), "gone"))
	gitCmd(t, home, clone, "config", "remote.cache.promisor", "true")
	require.NoError(t, os.RemoveAll(origin))
	srv := packTrees(t, clone, &PackTreesRequest{})
	require.NotNil(t, srv.metadata(t).Error)
	require.Equal(t, PACK_FAILED, srv.metadata(t).Error.Type)
	require.Contains(t, srv.metadata(t).Error.Message, `from "origin"`)
	require.Contains(t, srv.metadata(t).Error.Message, `from "cache"`)
	require.Zero(t, srv.chunkCount())
}

func promisorRemotesOf(t *testing.T, repo string) []string {
	t.Helper()
	remotes, err := promisorRemotes(t.Context(), repo)
	require.NoError(t, err)
	return remotes
}

// The promisor remotes are those git reads, in the order it asks them.
func TestPromisorRemotes(t *testing.T) {
	skipIfNoGit(t)
	for name, tc := range map[string]struct {
		config [][2]string
		want   []string
	}{
		"none": {nil, nil},
		"not marked": {
			[][2]string{{"remote.a.url", "file:///a"}},
			nil,
		},
		"marked remotes in configuration order": {
			[][2]string{{"remote.b.promisor", "true"}, {"remote.a.promisor", "yes"}},
			[]string{"b", "a"},
		},
		"marked false": {
			[][2]string{{"remote.a.promisor", "false"}, {"remote.b.promisor", "1"}},
			[]string{"b"},
		},
		"a filter alone": {
			[][2]string{{"remote.a.partialclonefilter", "blob:none"}},
			[]string{"a"},
		},
		"a filter and a mark are one remote": {
			[][2]string{{"remote.a.promisor", "true"}, {"remote.b.promisor", "true"}, {"remote.a.partialclonefilter", "blob:none"}},
			[]string{"a", "b"},
		},
		"extension remote last": {
			[][2]string{{"remote.a.promisor", "true"}, {"remote.b.promisor", "true"}, {"extensions.partialclone", "a"}},
			[]string{"b", "a"},
		},
		"extension remote alone": {
			[][2]string{{"extensions.partialclone", "central"}},
			[]string{"central"},
		},
		"name with dots and capitals": {
			[][2]string{{"remote.Up.stream.promisor", "true"}},
			[]string{"Up.stream"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, home := initRepo(t, "main")
			isolateHostGit(t, home)
			for _, kv := range tc.config {
				gitCmd(t, home, repo, "config", "--add", kv[0], kv[1])
			}
			require.Equal(t, tc.want, promisorRemotesOf(t, repo))
		})
	}
}

// A clone that omits trees as well needs one fetch for the trees of a commit
// and one for the blobs they name.
func TestPackTreesTreelessClone(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	_, clone, commits := partialClone(t, home, "tree:0", 5)
	head, base := commits[4], commits[1]

	trace := filepath.Join(t.TempDir(), "trace2")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	srv := packTrees(t, clone, &PackTreesRequest{CommitShas: []string{base}})
	t.Setenv("GIT_TRACE2_EVENT", "")
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, 2, fetchCount(t, trace))
	dest, _ := importTreesPack(t, home, srv)
	gitCmd(t, home, dest, "fsck", "--full")
	require.Equal(t, "version 5", gitCmd(t, home, dest, "show", head+":data"))
	require.Equal(t, "version 2", gitCmd(t, home, dest, "show", base+":data"))
}

// A promisor remote that cannot be reached fails the pack, with git's reason.
func TestPackTreesPromisorUnreachable(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	origin, clone, _ := partialClone(t, home, "blob:none", 3)
	require.NoError(t, os.RemoveAll(origin))
	srv := packTrees(t, clone, &PackTreesRequest{})
	require.NotNil(t, srv.metadata(t).Error)
	require.Equal(t, PACK_FAILED, srv.metadata(t).Error.Type)
	require.Contains(t, srv.metadata(t).Error.Message, "fetch the missing objects")
	require.Zero(t, srv.chunkCount())
}

func TestPackTreesSHA256(t *testing.T) {
	skipIfNoGit(t)
	home := t.TempDir()
	isolateHostGit(t, home)
	repo := t.TempDir()
	if out, err := runHostGitBytes(t.Context(), repo, nil, nil, "init", "-q", "-b", "main", "--object-format=sha256"); err != nil {
		t.Skipf("git cannot make a sha256 repository: %v %s", err, out)
	}
	commits := history(t, repo, home, 3)
	require.Len(t, commits[0], 64)

	srv := packTrees(t, repo, &PackTreesRequest{CommitShas: []string{commits[0]}})
	require.Nil(t, srv.metadata(t).Error)
	require.Equal(t, "sha256", srv.metadata(t).ObjectFormat)
	_, names := importTreesPack(t, home, srv)
	require.Equal(t, objectNames(t, home, repo, commits[0], commits[2]), names)

	srv = packTrees(t, repo, &PackTreesRequest{CommitShas: []string{strings.Repeat("a", 40)}})
	require.Equal(t, INVALID_REQUEST, srv.metadata(t).Error.Type)
}

// gitStdin runs git in dir with the isolated environment and stdin, returning
// its trimmed output.
func gitStdin(t *testing.T, home, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv(home)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s failed: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}
