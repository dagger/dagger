package clientidentity

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/adrg/xdg"
	"github.com/stretchr/testify/require"
)

type proofStream struct {
	io.Reader
	io.Writer
}

func TestIdentityProof(t *testing.T) {
	key, err := loadOrCreate(filepath.Join(t.TempDir(), "ci"))
	require.NoError(t, err)
	fingerprint, err := Fingerprint(key.PublicKey())
	require.NoError(t, err)
	signer := Signer{key: key, required: true}
	const metadata = "session / client / token"
	challenge := NewChallenge()
	var wire bytes.Buffer
	require.NoError(t, signer.Respond(proofStream{bytes.NewReader([]byte{1}), &wire}, challenge, metadata))
	verify := func(data []byte, nonce, md string) (string, error) {
		var response bytes.Buffer
		got, err := Verify(proofStream{bytes.NewReader(data), &response}, nonce, md)
		if err != nil {
			require.Empty(t, response.Bytes())
			require.Empty(t, got)
		}
		return got, err
	}
	proof := wire.Bytes()
	got, err := verify(proof, challenge, metadata)
	require.NoError(t, err)
	require.Equal(t, fingerprint, got)
	// Neither a different connection nor different client metadata can reuse the proof.
	_, err = verify(proof, NewChallenge(), metadata)
	require.Error(t, err)
	_, err = verify(proof, challenge, "different session")
	require.Error(t, err)
	_, err = verify(proof[:len(proof)-1], challenge, metadata)
	require.Error(t, err)
	for _, i := range []int{0, 1, len(proof) - 1} {
		bad := bytes.Clone(proof)
		bad[i] ^= 1
		_, err = verify(bad, challenge, metadata)
		require.Error(t, err)
	}
}

func TestIdentityProofNegotiation(t *testing.T) {
	// No default file means an anonymous client. Connecting never creates a key.
	old := xdg.StateHome
	xdg.StateHome = t.TempDir()
	t.Cleanup(func() { xdg.StateHome = old })
	t.Setenv("DAGGER_IDENTITY", "")
	require.NoError(t, os.Unsetenv("DAGGER_IDENTITY"))
	anon, err := ForSession()
	require.NoError(t, err)
	require.False(t, anon.Enabled())
	require.NoFileExists(t, DefaultPath())
	var b bytes.Buffer
	require.Error(t, anon.Respond(&b, NewChallenge(), "metadata"))
	require.NoError(t, anon.Respond(&b, "", ""))
	require.Equal(t, []byte{0}, b.Bytes())
	id, err := Verify(&b, "", "")
	require.NoError(t, err)
	require.Empty(t, id)
	_, err = Load()
	require.NoError(t, err)
	optional, err := ForSession()
	require.NoError(t, err)
	require.True(t, optional.Enabled())
	require.NoError(t, optional.Respond(&b, "", "metadata"))
	require.Equal(t, []byte{0}, b.Bytes())
	b.Reset()
	t.Setenv("DAGGER_IDENTITY", DefaultPath())
	required, err := ForSession()
	require.NoError(t, err)
	require.Error(t, required.Respond(&b, "", "metadata"))
	require.Error(t, required.Respond(&b, "malformed", "metadata"))
	require.Empty(t, b.Bytes())
	require.Error(t, required.Respond(proofStream{bytes.NewReader(nil), io.Discard}, NewChallenge(), "metadata"))
	t.Setenv("DAGGER_IDENTITY", filepath.Join(t.TempDir(), "missing"))
	_, err = ForSession()
	require.ErrorContains(t, err, "DAGGER_IDENTITY")
}
