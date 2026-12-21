package engineutil

import (
	"io"
	"os"
	"testing"

	"github.com/dagger/dagger/engine/session/git"
	"github.com/stretchr/testify/require"
)

type fakeCheckoutPackStream struct {
	responses []*git.PackCheckoutResponse
}

func (s *fakeCheckoutPackStream) Recv() (*git.PackCheckoutResponse, error) {
	if len(s.responses) == 0 {
		return nil, io.EOF
	}
	resp := s.responses[0]
	s.responses = s.responses[1:]
	return resp, nil
}

func treesPackStream(md *git.PackCheckoutMetadata, chunks ...string) *fakeCheckoutPackStream {
	stream := &fakeCheckoutPackStream{responses: []*git.PackCheckoutResponse{
		{Msg: &git.PackCheckoutResponse_Metadata{Metadata: md}},
	}}
	for _, chunk := range chunks {
		stream.responses = append(stream.responses, &git.PackCheckoutResponse{Msg: &git.PackCheckoutResponse_Chunk{Chunk: []byte(chunk)}})
	}
	return stream
}

func TestReceiveGitTreesPack(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	md := &git.PackCheckoutMetadata{
		HeadSha:      "b",
		HeadRef:      "refs/heads/main",
		ObjectFormat: "sha1",
		StateDigest:  "state",
		Shallow:      []string{"a", "b"},
	}

	t.Run("spools the pack", func(t *testing.T) {
		pack, err := receiveGitCheckoutPack(treesPackStream(md, "pa", "ck"), "state")
		require.NoError(t, err)
		require.NoError(t, checkGitTreesPack(pack, []string{"a"}))
		path := pack.BundlePath
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "pack", string(data))
		require.NoError(t, pack.Close())
		_, err = os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("another state than expected", func(t *testing.T) {
		_, err := receiveGitCheckoutPack(treesPackStream(md, "pack"), "other")
		require.ErrorIs(t, err, ErrGitCheckoutStateChanged)
	})

	t.Run("the client reports a moved checkout", func(t *testing.T) {
		moved := &git.PackCheckoutMetadata{Error: &git.ErrorInfo{Type: git.CHECKOUT_STATE_MISMATCH, Message: "moved"}}
		_, err := receiveGitCheckoutPack(treesPackStream(moved), "state")
		require.ErrorIs(t, err, ErrGitCheckoutStateChanged)
	})

	t.Run("the client reports an error", func(t *testing.T) {
		failed := &git.PackCheckoutMetadata{Error: &git.ErrorInfo{Type: git.HISTORY_UNAVAILABLE, Message: "no such commit"}}
		_, err := receiveGitCheckoutPack(treesPackStream(failed), "state")
		require.ErrorContains(t, err, "no such commit")
		require.NotErrorIs(t, err, ErrGitPackUnsupported)
	})

	t.Run("a pack without bytes", func(t *testing.T) {
		_, err := receiveGitCheckoutPack(treesPackStream(md), "state")
		require.ErrorContains(t, err, "missing bundle")
	})
}

func TestCheckGitTreesPack(t *testing.T) {
	pack := func(mutate func(*GitCheckoutPack)) *GitCheckoutPack {
		p := &GitCheckoutPack{HeadSHA: "b", BundlePath: "/pack", Shallow: []string{"a", "b"}}
		if mutate != nil {
			mutate(p)
		}
		return p
	}

	require.NoError(t, checkGitTreesPack(pack(nil), []string{"a"}))
	require.NoError(t, checkGitTreesPack(pack(nil), []string{"b", "a", "a"}), "names are sorted and repeated names count once")
	require.NoError(t, checkGitTreesPack(pack(func(p *GitCheckoutPack) { p.Shallow = []string{"b"} }), nil))

	for name, tc := range map[string]struct {
		pack    *GitCheckoutPack
		commits []string
	}{
		"a commit not asked for":  {pack(nil), nil},
		"a commit left out":       {pack(nil), []string{"a", "c"}},
		"no head":                 {pack(func(p *GitCheckoutPack) { p.HeadSHA = "" }), []string{"a"}},
		"no pack":                 {pack(func(p *GitCheckoutPack) { p.BundlePath = "" }), []string{"a"}},
		"relative to haves":       {pack(func(p *GitCheckoutPack) { p.RelativeToHaves = true }), []string{"a"}},
		"refs of the checkout":    {pack(func(p *GitCheckoutPack) { p.Refs = []*git.CheckoutRef{{Name: "refs/heads/x", Sha: "a"}} }), []string{"a"}},
		"unsorted shallow commit": {pack(func(p *GitCheckoutPack) { p.Shallow = []string{"b", "a"} }), []string{"a"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, checkGitTreesPack(tc.pack, tc.commits))
		})
	}
}
