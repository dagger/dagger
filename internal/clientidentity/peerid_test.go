package clientidentity

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPeerID(t *testing.T) {
	// Example from https://docs.syncthing.net/dev/device-ids.html
	const example = "MFZWI3D-BONSGYC-YLTMRWG-C43ENR5-QXGZDMM-FZWI3DP-BONSGYY-LTMRWAD"
	fp := "sha256:" + base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("asdl", 8)))
	id, err := PeerID(fp)
	require.NoError(t, err)
	require.Equal(t, example, id)
	for _, input := range []string{fp, id, strings.ToLower(id)} {
		decoded, err := ParsePeerID(input)
		require.NoError(t, err)
		require.Equal(t, fp, decoded)
	}
	for i := range id {
		replacement := "B"
		if id[i] == 'B' {
			replacement = "A"
		}
		_, err := ParsePeerID(id[:i] + replacement + id[i+1:])
		require.Error(t, err, "digit %d", i)
	}
	for _, invalid := range []string{"", "studio", id[:55], id + "-", "sha256:bad"} {
		_, err := ParsePeerID(invalid)
		require.Error(t, err)
	}
}
