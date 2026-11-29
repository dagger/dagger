package filesync

import (
	"encoding/hex"
	"os"
	"testing"

	fstypes "github.com/dagger/dagger/internal/fsutil/types"
	"gotest.tools/v3/assert"
)

func TestStatHashIgnoresUmaskWriteBits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mode uint32
		want uint32
	}{
		{name: "regular file", mode: 0o666, want: 0o644},
		{name: "directory", mode: uint32(os.ModeDir) | 0o777, want: uint32(os.ModeDir) | 0o755},
		{name: "symlink", mode: uint32(os.ModeSymlink) | 0o755, want: uint32(os.ModeSymlink) | 0o777},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newHashFromStat(&fstypes.Stat{Mode: tt.mode}).Sum(nil)
			want := newHashFromStat(&fstypes.Stat{Mode: tt.want}).Sum(nil)
			assert.Equal(t, hex.EncodeToString(got), hex.EncodeToString(want))
		})
	}
}
