package git

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// These tests drive the CheckoutState and PackCheckout handlers against real
// local checkouts built with the host's git. They exercise the handlers'
// interaction with git directly rather than through the full session
// machinery, so PackCheckout is fed a fake server-streaming stream that just
// records what the handler sends.

// skipIfNoGit skips a test when git is not on PATH, matching how the handlers
// themselves degrade (they report NOT_FOUND) but keeping the suite green on
// machines without git.
func skipIfNoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed; skipping git handler tests")
	}
}

// gitEnv returns an isolated environment for invoking git: no system or user
// config leaks in (GIT_CONFIG_NOSYSTEM + a throwaway HOME), and a fixed author
// / committer identity so commits succeed on a bare CI account.
func gitEnv(home string) []string {
	return append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"HOME="+home,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Dagger Test",
		"GIT_AUTHOR_EMAIL=test@dagger.io",
		"GIT_COMMITTER_NAME=Dagger Test",
		"GIT_COMMITTER_EMAIL=test@dagger.io",
	)
}

// gitCmd runs a git command with the isolated environment, failing the test on
// error. When dir is non-empty it is passed via -C; leave it empty for
// commands like clone/init that take the target as an argument.
func gitCmd(t *testing.T, home, dir string, args ...string) string {
	t.Helper()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", full...)
	cmd.Env = gitEnv(home)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s failed: %s", strings.Join(full, " "), out)
	return strings.TrimSpace(string(out))
}

// initRepo creates a fresh repository in its own temp dir with its own HOME.
// A branch enables `git init -b <branch>`; an empty branch uses git's default.
func initRepo(t *testing.T, branch string) (repo, home string) {
	t.Helper()
	home = t.TempDir()
	repo = t.TempDir()
	if branch != "" {
		gitCmd(t, home, repo, "init", "-b", branch)
	} else {
		gitCmd(t, home, repo, "init")
	}
	return repo, home
}

// commitFile writes a file and commits it.
func commitFile(t *testing.T, repo, home, name, content, msg string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600))
	gitCmd(t, home, repo, "add", name)
	gitCmd(t, home, repo, "commit", "-m", msg)
}

// checkoutDigest calls CheckoutState and asserts a digest result, returning it.
func checkoutDigest(t *testing.T, path string) string {
	t.Helper()
	resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{CheckoutPath: path})
	require.NoError(t, err)
	if e := resp.GetError(); e != nil {
		t.Fatalf("unexpected error result: %s (%s)", e.GetType(), e.GetMessage())
	}
	digest := resp.GetStateDigest()
	require.NotEmpty(t, digest)
	return digest
}

func TestCheckoutStateNonRepo(t *testing.T) {
	skipIfNoGit(t)

	// A plain directory with no .git entry is the legitimate "not a git
	// checkout" state.
	dir := t.TempDir()
	resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{CheckoutPath: dir})
	require.NoError(t, err)
	require.Empty(t, resp.GetStateDigest())
	require.NotNil(t, resp.GetError())
	require.Equal(t, NOT_A_REPO, resp.GetError().GetType())
}

func TestCheckoutStateEmptyPath(t *testing.T) {
	skipIfNoGit(t)

	resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{CheckoutPath: ""})
	require.NoError(t, err)
	require.NotNil(t, resp.GetError())
	require.Equal(t, INVALID_REQUEST, resp.GetError().GetType())
}

func TestCheckoutStateDigestStableAndChanges(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")

	// A repository at rest reports the same digest every time it is read.
	first := checkoutDigest(t, repo)
	require.Equal(t, first, checkoutDigest(t, repo), "digest must be stable across reads")

	// Moving HEAD changes the digest.
	commitFile(t, repo, home, "b.txt", "two", "second")
	afterCommit := checkoutDigest(t, repo)
	require.NotEqual(t, first, afterCommit, "adding a commit must change the digest")

	// Creating a ref (a tag) changes the digest.
	gitCmd(t, home, repo, "tag", "v1")
	afterTag := checkoutDigest(t, repo)
	require.NotEqual(t, afterCommit, afterTag, "creating a tag must change the digest")

	// Losing the symbolic HEAD (detach) changes the digest.
	gitCmd(t, home, repo, "checkout", "--detach")
	afterDetach := checkoutDigest(t, repo)
	require.NotEqual(t, afterTag, afterDetach, "detaching HEAD must change the digest")
}

func TestCheckoutStateWorktree(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")

	// A linked worktree's .git is a pointer file, not a directory; host git
	// resolves it transparently.
	worktree := filepath.Join(t.TempDir(), "wt")
	gitCmd(t, home, repo, "worktree", "add", "-b", "feature", worktree)

	info, err := os.Lstat(filepath.Join(worktree, ".git"))
	require.NoError(t, err)
	require.False(t, info.IsDir(), "worktree .git should be a pointer file")

	before := checkoutDigest(t, worktree)

	// Committing in the worktree moves its branch, changing the digest.
	commitFile(t, worktree, home, "c.txt", "three", "in worktree")
	require.NotEqual(t, before, checkoutDigest(t, worktree), "worktree commit must change the digest")
}

func TestCheckoutStateUnbornRepo(t *testing.T) {
	skipIfNoGit(t)

	// A freshly initialized repository with no commits (unborn HEAD) is still
	// a readable repository and yields a digest.
	repo, _ := initRepo(t, "main")
	require.NotEmpty(t, checkoutDigest(t, repo))
}

// fakePackCheckoutServer is a stand-in for the generated Git_PackCheckoutServer
// server-streaming stream. It embeds grpc.ServerStream (so it satisfies the
// interface's method set) and overrides only Send and Context, which are the
// sole methods the PackCheckout handler touches. Mirrors the fake-stream
// pattern in engine/client/filesync_test.go.
type fakePackCheckoutServer struct {
	grpc.ServerStream
	ctx       context.Context
	responses []*PackCheckoutResponse
	// onSend, if set, runs before each message is recorded.
	onSend func(*PackCheckoutResponse)
}

var _ Git_PackCheckoutServer = (*fakePackCheckoutServer)(nil)

func (s *fakePackCheckoutServer) Context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *fakePackCheckoutServer) Send(resp *PackCheckoutResponse) error {
	if s.onSend != nil {
		s.onSend(resp)
	}
	// The handler streams every chunk out of a single reused read buffer,
	// exactly as a real gRPC stream tolerates (it serializes each message on
	// Send). Copy the chunk so our recorded slice does not get clobbered by
	// the next read.
	if chunk, ok := resp.Msg.(*PackCheckoutResponse_Chunk); ok {
		cp := make([]byte, len(chunk.Chunk))
		copy(cp, chunk.Chunk)
		resp = &PackCheckoutResponse{Msg: &PackCheckoutResponse_Chunk{Chunk: cp}}
	}
	s.responses = append(s.responses, resp)
	return nil
}

// metadata returns the first (metadata) message, asserting it is one.
func (s *fakePackCheckoutServer) metadata(t *testing.T) *PackCheckoutMetadata {
	t.Helper()
	require.NotEmpty(t, s.responses, "expected at least a metadata message")
	meta := s.responses[0].GetMetadata()
	require.NotNil(t, meta, "first message must be metadata")
	return meta
}

// chunkCount counts the streamed bundle chunk messages.
func (s *fakePackCheckoutServer) chunkCount() int {
	n := 0
	for _, resp := range s.responses {
		if resp.GetChunk() != nil {
			n++
		}
	}
	return n
}

// bundleBytes concatenates all streamed chunks into the bundle's bytes.
func (s *fakePackCheckoutServer) bundleBytes() []byte {
	var buf []byte
	for _, resp := range s.responses {
		if c := resp.GetChunk(); c != nil {
			buf = append(buf, c...)
		}
	}
	return buf
}

// writeBundle writes the streamed bundle bytes to a temp file and returns its
// path.
func (s *fakePackCheckoutServer) writeBundle(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "checkout.bundle")
	require.NoError(t, os.WriteFile(path, s.bundleBytes(), 0o600))
	return path
}

func packCheckout(t *testing.T, path string) *fakePackCheckoutServer {
	t.Helper()
	srv := &fakePackCheckoutServer{ctx: context.Background()}
	require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{CheckoutPath: path}, srv))
	return srv
}

func TestPackCheckoutPlainRepo(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	head := gitCmd(t, home, repo, "rev-parse", "HEAD")

	srv := packCheckout(t, repo)
	meta := srv.metadata(t)
	require.Equal(t, head, meta.GetHeadSha())
	require.Equal(t, "refs/heads/main", meta.GetHeadRef())
	require.Equal(t, checkoutDigest(t, repo), meta.GetStateDigest())
	require.Positive(t, srv.chunkCount(), "expected bundle chunks")

	bundlePath := srv.writeBundle(t)

	// The bundle is a valid git bundle: verify it from within a fresh repo.
	verifyRepo := filepath.Join(t.TempDir(), "verify")
	gitCmd(t, home, "", "init", verifyRepo)
	gitCmd(t, home, verifyRepo, "bundle", "verify", bundlePath)

	// Cloning the bundle reproduces a repo whose HEAD is the packed commit.
	cloneDir := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, home, "", "clone", bundlePath, cloneDir)
	require.Equal(t, meta.GetHeadSha(), gitCmd(t, home, cloneDir, "rev-parse", "HEAD"))
}

func TestPackCheckoutRejectsUnexpectedState(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	expected := checkoutDigest(t, repo)
	commitFile(t, repo, home, "b.txt", "two", "second")

	srv := &fakePackCheckoutServer{ctx: context.Background()}
	require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{
		CheckoutPath:        repo,
		ExpectedStateDigest: expected,
	}, srv))
	require.Len(t, srv.responses, 1)
	require.Equal(t, CHECKOUT_STATE_MISMATCH, srv.metadata(t).GetError().GetType())
}

// TestPackCheckoutEarlierState checks that a checkout is packed as the client
// described it once it has left that state, for as long as its repository holds
// that state, and that the pack has nothing that came later.
func TestPackCheckoutEarlierState(t *testing.T) {
	skipIfNoGit(t)

	for name, test := range map[string]struct {
		format string
		move   func(git func(args ...string) string)
		lost   bool
	}{
		"commit":        {move: func(git func(args ...string) string) { git("commit", "-q", "--allow-empty", "-m", "later") }},
		"amend":         {move: func(git func(args ...string) string) { git("commit", "-q", "--amend", "-m", "later") }},
		"sha256":        {format: "sha256", move: func(git func(args ...string) string) { git("commit", "-q", "--amend", "-m", "later") }},
		"other remotes": {move: func(git func(args ...string) string) { git("remote", "set-url", "origin", "https://example.com/later") }},
		"other refs": {move: func(git func(args ...string) string) {
			git("checkout", "-q", "--detach")
			git("commit", "-q", "--allow-empty", "-m", "later")
			git("branch", "-D", "main", "topic")
			git("branch", "topic/sub")
			git("tag", "-d", "v1")
		}},
		"prune": {lost: true, move: func(git func(args ...string) string) {
			git("commit", "-q", "--amend", "-m", "later")
			git("reflog", "expire", "--expire=now", "--all")
			git("gc", "-q", "--prune=now")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			repo, home := t.TempDir(), t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				return gitCmd(t, home, repo, args...)
			}
			format := test.format
			if format == "" {
				format = "sha1"
			}
			git("init", "-q", "-b", "main", "--object-format="+format)
			git("remote", "add", "origin", "https://example.com/earlier")
			commitFile(t, repo, home, "a.txt", "one", "first")
			git("branch", "topic")
			git("tag", "-a", "-m", "annotated", "v1")
			git("tag", "tree", "HEAD^{tree}")
			commitFile(t, repo, home, "b.txt", "two", "second")
			earlier := checkoutMetadata(t, repo)
			refs := git("show-ref")
			history := git("log", "--format=%H", "main")

			test.move(git)
			later := git("rev-parse", "HEAD")
			after := git("for-each-ref")
			srv := &fakePackCheckoutServer{ctx: context.Background()}
			require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{
				CheckoutPath:        repo,
				ExpectedStateDigest: earlier.GetStateDigest(),
				State:               earlier,
			}, srv))
			require.Equal(t, after, git("for-each-ref"), "the checkout's own refs are left alone")
			packed := srv.metadata(t)
			if test.lost {
				require.Equal(t, CHECKOUT_STATE_MISMATCH, packed.GetError().GetType())
				require.Contains(t, packed.GetError().GetMessage(), earlier.GetHeadSha())
				return
			}
			require.Nil(t, packed.GetError())
			require.Equal(t, earlier.GetStateDigest(), packed.GetStateDigest())
			require.Equal(t, earlier.GetHeadSha(), packed.GetHeadSha())
			require.Equal(t, earlier.GetHeadRef(), packed.GetHeadRef())
			require.Equal(t, earlier.GetRemotes(), packed.GetRemotes())
			require.False(t, packed.GetRelativeToHaves())

			// The engine fetches the refs of the bundle, which checks that it has
			// all they lead to.
			dir := t.TempDir()
			gitCmd(t, home, dir, "init", "-q", "--bare", "-b", "unborn", "--object-format="+format)
			bundle := srv.writeBundle(t)
			require.Equal(t, earlier.GetHeadSha()+" HEAD", gitCmd(t, home, dir, "bundle", "list-heads", bundle, "HEAD"))
			gitCmd(t, home, dir, "fetch", "-q", bundle, "+refs/*:refs/*", "HEAD")
			require.Equal(t, refs, gitCmd(t, home, dir, "show-ref"))
			require.Equal(t, history, gitCmd(t, home, dir, "log", "--format=%H", "main"))
			if later != earlier.GetHeadSha() {
				require.Error(t, exec.Command("git", "-C", dir, "cat-file", "-e", later).Run(), "a later commit is no part of the pack")
			}
		})
	}
}

// TestPackCheckoutEarlierStateRefused checks that a state is never made up: one
// that isn't described, or whose history was cut elsewhere, is refused.
func TestPackCheckoutEarlierStateRefused(t *testing.T) {
	skipIfNoGit(t)

	source, home := initRepo(t, "main")
	commitFile(t, source, home, "a.txt", "one", "first")
	commitFile(t, source, home, "b.txt", "two", "second")
	commitFile(t, source, home, "c.txt", "three", "third")
	repo := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, home, "", "clone", "-q", "--depth=1", "file://"+source, repo)
	earlier := checkoutMetadata(t, repo)
	gitCmd(t, home, repo, "fetch", "-q", "--deepen=1")

	// Its history is cut where the checkout's is now, and it is of another state.
	other := *earlier
	other.StateDigest = checkoutDigest(t, source)
	other.Shallow = checkoutMetadata(t, repo).GetShallow()
	for name, state := range map[string]*CheckoutMetadata{
		"not described":         nil,
		"of another state":      &other,
		"history cut elsewhere": earlier,
	} {
		srv := &fakePackCheckoutServer{ctx: context.Background()}
		require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{
			CheckoutPath:        repo,
			ExpectedStateDigest: earlier.GetStateDigest(),
			State:               state,
		}, srv), name)
		require.Len(t, srv.responses, 1, name)
		require.Equal(t, CHECKOUT_STATE_MISMATCH, srv.metadata(t).GetError().GetType(), name)
	}
}

// TestPackCheckoutRelativeToHaves checks that a pack relative to what the
// engine already holds carries only the objects the checkout gained, with the
// checkout's complete refs, and nothing at all when it gained none.
func TestPackCheckoutRelativeToHaves(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	first := gitCmd(t, home, repo, "rev-parse", "HEAD")
	gitCmd(t, home, repo, "tag", "-a", "v1", "-m", "v1")
	tag := gitCmd(t, home, repo, "rev-parse", "v1")
	commitFile(t, repo, home, "b.txt", "two", "second")
	second := gitCmd(t, home, repo, "rev-parse", "HEAD")
	gitCmd(t, home, repo, "branch", "old", first)
	wantRefs := []*CheckoutRef{
		{Name: "refs/heads/main", Sha: second},
		{Name: "refs/heads/old", Sha: first},
		{Name: "refs/tags/v1", Sha: tag},
	}
	pack := func(haves ...string) *fakePackCheckoutServer {
		t.Helper()
		srv := &fakePackCheckoutServer{ctx: context.Background()}
		require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{CheckoutPath: repo, HaveShas: haves}, srv))
		return srv
	}

	// The engine holds the first state: only the second commit is sent.
	srv := pack(first, tag, strings.Repeat("0", 40))
	meta := srv.metadata(t)
	require.True(t, meta.GetRelativeToHaves())
	require.Equal(t, second, meta.GetHeadSha())
	require.Equal(t, wantRefs, meta.GetRefs())
	verifyRepo := filepath.Join(t.TempDir(), "verify")
	gitCmd(t, home, "", "init", verifyRepo)
	require.Error(t, exec.Command("git", "-C", verifyRepo, "bundle", "verify", srv.writeBundle(t)).Run(),
		"the bundle must require the commit the engine holds")
	gitCmd(t, home, verifyRepo, "fetch", "-q", repo, "refs/heads/old")
	gitCmd(t, home, verifyRepo, "bundle", "unbundle", srv.writeBundle(t))
	gitCmd(t, home, verifyRepo, "cat-file", "-e", second)

	// The engine holds everything: no bundle at all.
	srv = pack(second, tag)
	meta = srv.metadata(t)
	require.True(t, meta.GetRelativeToHaves())
	require.Equal(t, wantRefs, meta.GetRefs())
	require.Zero(t, srv.chunkCount())

	// Nothing the engine holds is in the checkout: a complete pack.
	srv = pack(strings.Repeat("0", 40))
	meta = srv.metadata(t)
	require.False(t, meta.GetRelativeToHaves())
	require.Empty(t, meta.GetRefs())
	cloneDir := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, home, "", "clone", "-q", srv.writeBundle(t), cloneDir)
	require.Equal(t, second, gitCmd(t, home, cloneDir, "rev-parse", "HEAD"))
}

func TestPackCheckoutWorktree(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")

	worktree := filepath.Join(t.TempDir(), "wt")
	gitCmd(t, home, repo, "worktree", "add", "-b", "feature", worktree)
	commitFile(t, worktree, home, "c.txt", "three", "in worktree")
	wtHead := gitCmd(t, home, worktree, "rev-parse", "HEAD")

	srv := packCheckout(t, worktree)
	meta := srv.metadata(t)
	require.Equal(t, wtHead, meta.GetHeadSha())
	require.Equal(t, "refs/heads/feature", meta.GetHeadRef())
	require.Positive(t, srv.chunkCount())

	bundlePath := srv.writeBundle(t)
	cloneDir := filepath.Join(t.TempDir(), "clone")
	gitCmd(t, home, "", "clone", bundlePath, cloneDir)
	require.Equal(t, wtHead, gitCmd(t, home, cloneDir, "rev-parse", "HEAD"))
}

func TestPackCheckoutDetachedHead(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	head := gitCmd(t, home, repo, "rev-parse", "HEAD")
	gitCmd(t, home, repo, "checkout", "--detach")

	srv := packCheckout(t, repo)
	meta := srv.metadata(t)
	require.Equal(t, head, meta.GetHeadSha())
	require.Empty(t, meta.GetHeadRef(), "detached HEAD has no symbolic ref")
	require.Positive(t, srv.chunkCount())

	// A bundle from a detached HEAD does not clone cleanly (no branch to check
	// out), so fetch HEAD into a fresh repo and confirm it resolves.
	bundlePath := srv.writeBundle(t)
	fetchDir := filepath.Join(t.TempDir(), "fetch")
	gitCmd(t, home, "", "init", fetchDir)
	gitCmd(t, home, fetchDir, "fetch", bundlePath, "HEAD")
	require.Equal(t, head, gitCmd(t, home, fetchDir, "rev-parse", "FETCH_HEAD"))
}

// TestPackCheckoutShallowClone checks that the pack of a shallow clone says
// where its history is cut, so that a repository that knows it can fetch the
// bundle; that the checkout's state changes when its history is deepened; and
// that its pack is whole even when the engine names what it holds.
func TestPackCheckoutShallowClone(t *testing.T) {
	skipIfNoGit(t)

	full, home := initRepo(t, "main")
	commitFile(t, full, home, "a.txt", "one", "first")
	commitFile(t, full, home, "b.txt", "two", "second")
	second := gitCmd(t, home, full, "rev-parse", "HEAD")
	commitFile(t, full, home, "c.txt", "three", "third")
	third := gitCmd(t, home, full, "rev-parse", "HEAD")
	require.Empty(t, packCheckout(t, full).metadata(t).GetShallow(), "a complete history is cut nowhere")

	shallow := filepath.Join(t.TempDir(), "shallow")
	gitCmd(t, home, "", "clone", "-q", "--depth", "1", "file://"+full, shallow)
	srv := packCheckout(t, shallow)
	meta := srv.metadata(t)
	require.Equal(t, third, meta.GetHeadSha())
	require.Equal(t, []string{third}, meta.GetShallow())

	// Fetched as the engine fetches it, into an empty repository: it fails
	// on the missing parent unless the repository knows where the history
	// is cut.
	bundlePath := srv.writeBundle(t)
	fetch := func(boundary []string) error {
		dir := filepath.Join(t.TempDir(), "fetch")
		gitCmd(t, home, "", "init", "-q", dir)
		if len(boundary) > 0 {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "shallow"), []byte(strings.Join(boundary, "\n")+"\n"), 0o644))
		}
		cmd := exec.Command("git", "-C", dir, "fetch", "-q", bundlePath, "+refs/*:refs/*", "HEAD")
		cmd.Env = gitEnv(home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	require.Error(t, fetch(nil))
	require.NoError(t, fetch(meta.GetShallow()))

	// What the engine holds does not bound the pack of a shallow clone.
	srv = &fakePackCheckoutServer{ctx: context.Background()}
	require.NoError(t, GitAttachable{}.PackCheckout(&PackCheckoutRequest{CheckoutPath: shallow, HaveShas: []string{third}}, srv))
	require.False(t, srv.metadata(t).GetRelativeToHaves())
	require.Positive(t, srv.chunkCount())

	// Deepening moves no ref, but it is another state of the checkout.
	before := checkoutDigest(t, shallow)
	gitCmd(t, home, shallow, "fetch", "-q", "--deepen=1")
	require.NotEqual(t, before, checkoutDigest(t, shallow))
	require.Equal(t, []string{second}, packCheckout(t, shallow).metadata(t).GetShallow())
	gitCmd(t, home, shallow, "fetch", "-q", "--unshallow")
	require.Empty(t, packCheckout(t, shallow).metadata(t).GetShallow())
}

func TestPackCheckoutUnbornRepo(t *testing.T) {
	skipIfNoGit(t)

	// No commits yet: metadata names the unborn branch, carries no HEAD, and
	// no bundle chunks follow.
	repo, _ := initRepo(t, "main")

	srv := packCheckout(t, repo)
	meta := srv.metadata(t)
	require.Empty(t, meta.GetHeadSha())
	require.Equal(t, "refs/heads/main", meta.GetHeadRef())
	require.Zero(t, srv.chunkCount(), "an unborn repo has nothing to pack")
	require.Len(t, srv.responses, 1, "only the metadata message is sent")
}

func TestPackCheckoutNonRepo(t *testing.T) {
	skipIfNoGit(t)

	// A plain directory reports NOT_A_REPO as a single metadata message.
	dir := t.TempDir()
	srv := packCheckout(t, dir)
	require.Len(t, srv.responses, 1)
	meta := srv.metadata(t)
	require.NotNil(t, meta.GetError())
	require.Equal(t, NOT_A_REPO, meta.GetError().GetType())
}
