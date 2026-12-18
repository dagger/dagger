package mac

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMacVMMessage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input, want string
	}{
		{"Cua is downloading ghcr.io/trycua/macos:26", "Mac VM runtime is downloading macOS image"},
		{"download failed at " + cuaDownloadURL, "download failed at <Mac VM release URL>"},
		{"download failed at " + gatewayReleaseURL, "download failed at <Mac VM release URL>"},
		{"stat /Users/name/Library/Caches/dagger/mac-cua-v1/lume: permission denied", "stat <Mac VM path>: permission denied"},
		{"dial unix /tmp/dagger-cua-501-aabb/cua.sock: connection refused", "dial unix <Mac VM path>: connection refused"},
		{"read '/Users/Full Name/mac-cua-v1/home': file missing", "read '<Mac VM path>': file missing"},
		{"Lume is starting", "Lume is starting"},
	} {
		require.Equal(t, tc.want, macVMMessage(tc.input))
	}
}

func TestMacVMError(t *testing.T) {
	t.Parallel()

	download := &url.Error{Op: "Get", URL: cuaDownloadURL, Err: os.ErrPermission}
	err := macVMError(fmt.Errorf("download the Mac VM runtime: %w", download))
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorAs(t, err, &download)
	require.NotContains(t, strings.ToLower(err.Error()), "cua")

	failure := status.Error(codes.Internal, "Cua: this Mac is already running its limit of macOS VMs")
	err = macVMError(failure)
	require.ErrorIs(t, err, failure)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, "Mac VM runtime: this Mac is already running its limit of macOS VMs", status.Convert(err).Message())
	require.NotContains(t, strings.ToLower(err.Error()), "cua")
}

func TestMacVMLocalNetworkError(t *testing.T) {
	t.Parallel()
	err := macVMError(status.Error(codes.Aborted, "Cua Spaces can't connect to macOS Spaces on this Mac. Allow Cua Spaces in System Settings › Privacy & Security › Local Network, then try again."))
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Contains(t, err.Error(), "Local Network")
	require.Contains(t, status.Convert(err).Message(), "app that started Dagger")
	require.NotContains(t, err.Error(), "Spaces")
}

func TestMacVMDownloadErrorOmitsRedirectURL(t *testing.T) {
	t.Parallel()

	download := &url.Error{Op: "Get", URL: "https://release-assets.example/signed", Err: os.ErrPermission}
	err := macVMDownloadError(download)
	require.ErrorIs(t, err, os.ErrPermission)
	require.EqualError(t, err, "Get: permission denied")
}

func TestMacVMErrorKeepsCapacityHolderNames(t *testing.T) {
	t.Parallel()

	err := status.Error(codes.Internal, "this Mac already runs 2 macOS VMs (cua-custom, existing-vm); Apple allows 2")
	failure := cuaBootFailure("", "starting-vm", time.Time{}, macVMError(err))
	capacity := macCapacityFailure(failure)
	require.NotNil(t, capacity)
	require.Equal(t, []string{"cua-custom", "existing-vm"}, capacity.holders)
	require.NotContains(t, strings.ToLower(failure.Error()), "cua")
}
