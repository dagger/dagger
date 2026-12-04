//go:build darwin && arm64

package mac

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDefaultLumeTemplate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	_, err := resolveDefaultLume(t.Context())
	require.ErrorIs(t, err, errNoPreparedDefaultMac)
	// Discovery must never boot or change a VM.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lume"), []byte(`#!/bin/sh
[ "$*" = "ls --format json" ] || exit 45
printf '%s' "$LUME_TEST_LIST"
`), 0700))
	for _, tc := range []struct {
		name string
		list string
		code codes.Code
	}{
		{"unrelated", `[{"name":"personal","os":"macOS","status":"running"}]`, codes.NotFound},
		{"running", `[{"name":"dagger-mac","os":"macOS","status":"running"}]`, codes.FailedPrecondition},
		{"suspended", `[{"name":"dagger-mac","os":"macOS","status":"stopped","savedState":true}]`, codes.FailedPrecondition},
		{"linux", `[{"name":"dagger-mac","os":"linux","status":"stopped"}]`, codes.FailedPrecondition},
		{"duplicate", `[{"name":"dagger-mac","os":"macOS","status":"stopped"},{"name":"dagger-mac","os":"macOS","status":"stopped"}]`, codes.FailedPrecondition},
		{"prepared", `[{"name":"dagger-mac","os":"macOS","status":"stopped"}]`, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LUME_TEST_LIST", tc.list)
			m, err := resolveDefaultLume(t.Context())
			if tc.code == codes.NotFound {
				require.ErrorIs(t, err, errNoPreparedDefaultMac)
				return
			}
			require.Equal(t, tc.code, status.Code(err))
			if tc.code == codes.OK {
				require.Equal(t, defaultLumeTemplate, m.Image)
				require.Equal(t, defaultLumeTemplate, m.HostKeyAlias)
				require.True(t, m.AllowTerminal)
				require.False(t, m.AllowSystem)
				require.False(t, m.AllowRoot)
				require.False(t, m.stableRevision("client"))
			}
		})
	}
}
