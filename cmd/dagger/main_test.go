//go:build unix

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

func TestMacProviderClosesOnBrokenSSHOutput(t *testing.T) {
	const child = "DAGGER_TEST_PROVIDER_BROKEN_STDOUT"
	if os.Getenv(child) == "1" {
		os.Args = []string{os.Args[0], "internal-mac-provider"}
		main()
		os.Exit(0)
	}

	// Leave SSH input open while the provider writes its first HTTP/2
	// settings to a closed output pipe. Normal exit runs provider cleanup.
	read, write, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = write.Close() })
	require.NoError(t, read.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMacProviderClosesOnBrokenSSHOutput$")
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.Stdout = write
	input, feed, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer feed.Close()
	_, err = io.WriteString(feed, http2.ClientPreface)
	require.NoError(t, err)
	cmd.Stdin = input
	require.NoError(t, cmd.Run())
}
