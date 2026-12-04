package mac

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLumeDetachedBootReportsCapacity(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "owned.log")
	g := &guest{}
	const capacity = "ERROR: Failed to run VM error=The number of virtual machines exceeds the limit. The maximum supported number of active virtual machines has been reached."
	// The boot error can come after a successful detached launch and a large
	// volume of informational messages. No real VM or SSH probe is needed.
	log := strings.Repeat("INFO: waiting for virtualization setup\n", 2048) + capacity + "\n"
	require.NoError(t, os.WriteFile(logPath, []byte(log), 0600))
	err := g.waitForLumeSSH(t.Context(), logPath)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, "limit for active virtual machines")
}

func TestLumeBootLogWaitsThroughRecoverableErrors(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "owned.log")
	require.NoError(t, os.WriteFile(logPath, []byte("ERROR: network state is not ready\n"), 0600))
	require.NoError(t, lumeBootFailure(logPath))
	require.NoError(t, os.WriteFile(logPath, []byte("ERROR: Failed to run VM error=guest cannot start\n"), 0600))
	require.ErrorContains(t, lumeBootFailure(logPath), "boot Lume Mac: guest cannot start")
}
