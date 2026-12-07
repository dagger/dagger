package mac

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestTerminalProgressOptInOnWire(t *testing.T) {
	const argsTag = 5
	const progressTag = 12
	legacyWire := protowire.AppendTag(nil, argsTag, protowire.BytesType)
	legacyWire = protowire.AppendString(legacyWire, "/bin/zsh")
	var legacy TerminalStart
	require.NoError(t, legacy.Unmarshal(legacyWire))
	require.False(t, legacy.ReportProgress)

	legacy.ReportProgress = true
	negotiated, err := legacy.Marshal()
	require.NoError(t, err)
	want := protowire.AppendTag(legacyWire, progressTag, protowire.VarintType)
	want = protowire.AppendVarint(want, 1)
	require.Equal(t, want, negotiated)
}

func TestTerminalImageDownloadReportsChanges(t *testing.T) {
	var updates []*TerminalProgress
	ctx := withTerminalProgress(t.Context(), func(progress *TerminalProgress) { updates = append(updates, progress) })
	var download terminalImageDownload
	const gib = 1 << 30
	const phase = "Pulling example.invalid/image"
	for _, progress := range []*CuaRPCProgress{
		{Phase: "Getting ready"},
		{Phase: phase},
		{Phase: phase, BytesDone: 100},
		{Phase: phase, BytesDone: 3 * gib},
		{Phase: phase, BytesDone: 2 * gib, BytesTotal: 100 * gib},
		{Phase: phase, BytesDone: 4 * gib, BytesTotal: 100 * gib},
		{Phase: phase, BytesDone: 10 * gib, BytesTotal: 100 * gib},
	} {
		download.update(ctx, progress)
	}
	const label = "Downloading the macOS image"
	require.Equal(t, []*TerminalProgress{
		{Stage: label},
		{Stage: label, BytesDone: 3 * gib},
		{Stage: label, BytesDone: 3 * gib, BytesTotal: 100 * gib},
		{Stage: label, BytesDone: 10 * gib, BytesTotal: 100 * gib},
	}, updates)
}
