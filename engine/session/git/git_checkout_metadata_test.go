package git

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// checkoutMetadata reads a checkout's metadata, and checks that it is of the
// state that a request for the digest alone reports.
func checkoutMetadata(t *testing.T, path string) *CheckoutMetadata {
	t.Helper()
	digest := checkoutDigest(t, path)
	resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{
		CheckoutPath:        path,
		WithMetadata:        true,
		ExpectedStateDigest: digest,
	})
	require.NoError(t, err)
	require.Nil(t, resp.GetError())
	require.Equal(t, digest, resp.GetStateDigest())
	require.Equal(t, digest, resp.GetMetadata().GetStateDigest())
	return resp.GetMetadata()
}

// advertisedRefs lists the refs of metadata as ls-remote lists a repository's:
// an annotated tag is followed by what it leads to.
func advertisedRefs(metadata *CheckoutMetadata) string {
	var lines []string
	for _, ref := range metadata.GetRefs() {
		lines = append(lines, ref.GetSha()+"\t"+ref.GetName())
		if ref.GetPeeledSha() != "" {
			lines = append(lines, ref.GetPeeledSha()+"\t"+ref.GetName()+"^{}")
		}
	}
	return strings.Join(lines, "\n")
}

func TestCheckoutMetadata(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first\n\nbody")
	first := gitCmd(t, home, repo, "rev-parse", "HEAD")
	gitCmd(t, home, repo, "tag", "light")
	gitCmd(t, home, repo, "tag", "-a", "-m", "annotated", "annotated")
	gitCmd(t, home, repo, "tag", "-a", "-m", "tag of a tag", "nested", "annotated")
	gitCmd(t, home, repo, "tag", "-a", "-m", "tag of a tag of a tag", "deeper", "nested")
	gitCmd(t, home, repo, "tag", "tree", "HEAD^{tree}")
	gitCmd(t, home, repo, "tag", "-a", "-m", "a file", "blob", "HEAD:a.txt")
	gitCmd(t, home, repo, "branch", "other")
	commitFile(t, repo, home, "b.txt", "two", "second")
	head := gitCmd(t, home, repo, "rev-parse", "HEAD")
	gitCmd(t, home, repo, "remote", "add", "origin", "https://example.com/repo")
	gitCmd(t, home, repo, "config", "branch.main.remote", "origin")
	gitCmd(t, home, repo, "config", "branch.main.merge", "refs/heads/main")
	rawHead := func() string {
		t.Helper()
		// Not trimmed: the message's own end of line is part of the object.
		cmd := exec.Command("git", "-C", repo, "cat-file", "commit", head)
		cmd.Env = append(gitEnv(home), "GIT_NO_REPLACE_OBJECTS=1")
		out, err := cmd.Output()
		require.NoError(t, err)
		return string(out)
	}

	metadata := checkoutMetadata(t, repo)
	require.Equal(t, head, metadata.GetHeadSha())
	require.Equal(t, "refs/heads/main", metadata.GetHeadRef())
	require.Equal(t, "sha1", metadata.GetObjectFormat())
	require.Equal(t, gitCmd(t, home, repo, "ls-remote", "--heads", "--tags", "."), advertisedRefs(metadata))
	types := map[string]string{}
	for _, ref := range metadata.GetRefs() {
		types[ref.GetName()] = strings.TrimSpace(ref.GetObjectType() + " " + ref.GetPeeledType())
	}
	require.Equal(t, map[string]string{
		"refs/heads/main":     "commit",
		"refs/heads/other":    "commit",
		"refs/tags/light":     "commit",
		"refs/tags/annotated": "tag commit",
		"refs/tags/nested":    "tag commit",
		"refs/tags/deeper":    "tag commit",
		"refs/tags/tree":      "tree",
		"refs/tags/blob":      "tag blob",
	}, types)
	require.Equal(t, rawHead(), string(metadata.GetHeadCommit()))
	require.Equal(t, "origin", metadata.GetUpstreamRemote())
	require.Len(t, metadata.GetRemotes(), 1)
	require.Equal(t, "https://example.com/repo", metadata.GetRemotes()[0].GetUrl())
	require.Empty(t, metadata.GetShallow())

	// A linked worktree has a HEAD of its own, and the refs of its repository.
	worktree := filepath.Join(t.TempDir(), "worktree")
	gitCmd(t, home, repo, "worktree", "add", "-q", "--detach", worktree, first)
	linked := checkoutMetadata(t, worktree)
	require.Equal(t, first, linked.GetHeadSha())
	require.Empty(t, linked.GetHeadRef())
	require.Equal(t, advertisedRefs(metadata), advertisedRefs(linked))

	// A replacement is the reader's own view of an object, which a pack leaves
	// out too.
	gitCmd(t, home, repo, "replace", head, first)
	gitCmd(t, home, repo, "replace", "-f", gitCmd(t, home, repo, "rev-parse", "annotated"), gitCmd(t, home, repo, "rev-parse", "blob"))
	replaced := checkoutMetadata(t, repo)
	require.Equal(t, string(metadata.GetHeadCommit()), string(replaced.GetHeadCommit()))
	require.Equal(t, advertisedRefs(metadata), advertisedRefs(replaced))
}

func TestCheckoutMetadataShallowClone(t *testing.T) {
	skipIfNoGit(t)

	full, home := initRepo(t, "main")
	commitFile(t, full, home, "a.txt", "one", "first")
	commitFile(t, full, home, "b.txt", "two", "second")
	head := gitCmd(t, home, full, "rev-parse", "HEAD")
	shallow := filepath.Join(t.TempDir(), "shallow")
	gitCmd(t, home, "", "clone", "-q", "--depth", "1", "file://"+full, shallow)
	require.Equal(t, []string{head}, checkoutMetadata(t, shallow).GetShallow())
}

func TestCheckoutMetadataUnbornRepo(t *testing.T) {
	skipIfNoGit(t)

	repo, _ := initRepo(t, "main")
	metadata := checkoutMetadata(t, repo)
	require.Equal(t, "refs/heads/main", metadata.GetHeadRef())
	require.Empty(t, metadata.GetHeadSha())
	require.Empty(t, metadata.GetHeadCommit())
	require.Empty(t, metadata.GetRefs())
}

func TestCheckoutStateExpected(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	read := func(withMetadata bool, expected string) *CheckoutStateResponse {
		t.Helper()
		resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{
			CheckoutPath:        repo,
			WithMetadata:        withMetadata,
			ExpectedStateDigest: expected,
		})
		require.NoError(t, err)
		return resp
	}
	before := checkoutDigest(t, repo)
	require.Nil(t, read(false, before).GetMetadata(), "the metadata is sent on request only")

	commitFile(t, repo, home, "b.txt", "two", "second")
	moved := read(true, before)
	require.Equal(t, CHECKOUT_STATE_MISMATCH, moved.GetError().GetType())
	require.Nil(t, moved.GetMetadata())
}

// TestCheckoutMetadataWhileMoving checks that metadata read while the host
// commits is reported as moved, and never joins two states: HEAD and its branch
// are read by separate git commands.
func TestCheckoutMetadataWhileMoving(t *testing.T) {
	skipIfNoGit(t)

	repo, home := initRepo(t, "main")
	commitFile(t, repo, home, "a.txt", "one", "first")
	first := gitCmd(t, home, repo, "rev-parse", "HEAD")
	commitFile(t, repo, home, "b.txt", "two", "second")

	// A git in front of the real one moves the branch once, right after the
	// refs are listed.
	real, err := exec.LookPath("git")
	require.NoError(t, err)
	bin, moved := t.TempDir(), filepath.Join(t.TempDir(), "moved")
	script := `#!/bin/sh
"` + real + `" "$@"
status=$?
case "$*" in
*"for-each-ref --format=%(refname) %(objectname)"*)
	if [ ! -e "` + moved + `" ]; then
		: > "` + moved + `"
		"` + real + `" -C "` + repo + `" update-ref refs/heads/main ` + first + `
	fi ;;
esac
exit $status
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// The digest is of the branch before it moved and HEAD after.
	torn := checkoutDigest(t, repo)
	resp, err := GitAttachable{}.CheckoutState(context.Background(), &CheckoutStateRequest{CheckoutPath: repo, WithMetadata: true, ExpectedStateDigest: torn})
	require.NoError(t, err)
	require.Equal(t, CHECKOUT_STATE_MISMATCH, resp.GetError().GetType())

	metadata := checkoutMetadata(t, repo)
	require.Equal(t, first, metadata.GetHeadSha())
	require.Equal(t, first, metadata.GetRefs()[0].GetSha())
}

// TestCheckoutMetadataMessageLimits checks that a client describes a checkout only
// when the description passes the limits of the connection between the two, there
// and back in the request for a pack of a checkout that has moved.
func TestCheckoutMetadataMessageLimits(t *testing.T) {
	skipIfNoGit(t)

	// The limits of engine/client.NewSessionAttachablesServer and of the engine's
	// connection to it.
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	RegisterGitServer(server, GitAttachable{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:checkout",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxCheckoutStateResponse)))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	client := NewGitClient(conn)

	for name, test := range map[string]struct {
		message, refs int
		described     bool
		commit        bool
	}{
		"large commit":                           {message: 5 << 20, described: true, commit: true},
		"commit larger than the engine receives": {message: 17 << 20, described: true},
		// 20,000 names of 220 bytes.
		"refs larger than the client receives": {refs: 20_000},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo, home := initRepo(t, "main")
			commitFile(t, repo, home, "a.txt", "one", "first")
			if test.message > 0 {
				message := filepath.Join(t.TempDir(), "message")
				require.NoError(t, os.WriteFile(message, []byte(strings.Repeat("x", test.message)), 0o600))
				gitCmd(t, home, repo, "commit", "-q", "--allow-empty", "-F", message)
			}
			head := gitCmd(t, home, repo, "rev-parse", "HEAD")
			// Not every ref name is UTF-8.
			packed, long := new(bytes.Buffer), strings.Repeat("t", 205)
			fmt.Fprintf(packed, "# pack-refs with: sorted\n%s refs/heads/\xe9\n", head)
			for i := range test.refs {
				fmt.Fprintf(packed, "%s refs/tags/%05d%s\n", head, i, long)
			}
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "packed-refs"), packed.Bytes(), 0o600))

			resp, err := client.CheckoutState(ctx, &CheckoutStateRequest{CheckoutPath: repo, WithMetadata: true})
			require.NoError(t, err)
			require.Nil(t, resp.GetError())
			require.NotEmpty(t, resp.GetStateDigest())
			if !test.described {
				require.Nil(t, resp.GetMetadata())
				return
			}
			require.Equal(t, head, resp.GetMetadata().GetHeadSha())
			require.Equal(t, test.commit, len(resp.GetMetadata().GetHeadCommit()) > test.message)
			require.Equal(t, "refs/heads/\xe9", resp.GetMetadata().GetRefs()[1].GetName())

			commitFile(t, repo, home, "b.txt", "two", "second")
			stream, err := client.PackCheckout(ctx, EarlierCheckoutRequest(repo, resp.GetMetadata()))
			require.NoError(t, err)
			pack, err := stream.Recv()
			require.NoError(t, err)
			require.Nil(t, pack.GetMetadata().GetError())
			require.Equal(t, head, pack.GetMetadata().GetHeadSha())
		})
	}
}
