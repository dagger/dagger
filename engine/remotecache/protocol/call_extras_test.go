package protocol

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func TestCallExtras(t *testing.T) {
	t.Parallel()
	for _, extras := range [][]ExtraDigest{
		nil,
		{},
	} {
		payload, err := EncodeCallExtras(extras)
		require.NoError(t, err)
		require.Equal(t, "[]", payload)
		decoded, err := DecodeCallExtras(payload)
		require.NoError(t, err)
		require.Empty(t, decoded)
	}

	extras := []ExtraDigest{
		{Digest: digest.FromString("content"), Label: ExtraDigestLabelContent},
		{Digest: digest.FromString("unlabeled")},
	}
	payload, err := EncodeCallExtras(extras)
	require.NoError(t, err)
	decoded, err := DecodeCallExtras(payload)
	require.NoError(t, err)
	require.Equal(t, extras, decoded)

	_, err = DecodeCallExtras("{")
	require.ErrorContains(t, err, "call extras")
}
