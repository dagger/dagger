package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	vm "github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Exercise the guest, Cua port forward and gRPC relay together. The fixture
// accepts the nested session registration without starting a second engine.
func TestWindowsRelayLive(t *testing.T) {
	socket := os.Getenv("DAGGER_TEST_WINDOWS_SOCKET")
	if socket == "" {
		t.Skip("requires the Windows provider")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cc, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer cc.Close()
	plan := &vm.Plan{Exclusive: true, Commands: []*vm.Command{
		{Args: []string{"powershell.exe", "-NoProfile", "-Command", `$c=New-Object Net.WebClient; $c.Proxy=$null; if ($c.DownloadString("http://test-api:8081/probe") -ne "linux-data") {exit 8}`}, Listeners: []*vm.Listener{{Names: []string{"test-api"}, Port: 8081, Address: 1}}},
		{NestedClientId: "guest-test", NestedToken: "guest-token", Args: []string{"powershell.exe", "-NoProfile", "-Command", `if (!$env:DAGGER_SESSION_PORT -or !(Get-Command dagger.exe)) {exit 8}`}},
		{Terminal: true, Args: []string{"whoami.exe"}},
	}}
	stream, err := vm.NewProviderClient(cc).Run(ctx, grpc.WaitForReady(true))
	require.NoError(t, err)
	require.NoError(t, stream.Send(&vm.Input{Plan: plan}))
	require.NoError(t, stream.Send(&vm.Input{Uploaded: true}))
	console := make(chan string, 1)
	for i := range plan.Commands {
		msg, err := stream.Recv()
		require.NoError(t, err)
		require.NotNil(t, msg.Bridge)
		require.Equal(t, uint32(i), msg.Bridge.Step)
		t.Logf("running Windows step %d", i)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Logf("relay %d %s", i, r.URL.Path)
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			if r.URL.Path == "/resize" {
				io.WriteString(w, "[100,30]\n")
				return
			}
			if i == 2 {
				b, _ := io.ReadAll(r.Body)
				console <- string(b)
				return
			}
			req, err := http.ReadRequest(bufio.NewReader(r.Body))
			if err != nil {
				t.Errorf("read Windows request: %v", err)
				return
			}
			defer req.Body.Close()
			if i == 0 && req.URL.Path == "/probe" {
				io.WriteString(w, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nlinux-data")
				return
			}
			token, _, ok := req.BasicAuth()
			if i != 1 || req.URL.Path != "/sessionAttachables" || !ok || token != "guest-token" {
				t.Errorf("unexpected request on step %d", i)
				return
			}
			io.WriteString(w, "HTTP/1.1 101 Switching Protocols\r\n\r\n")
			w.(http.Flusher).Flush()
			io.Copy(io.Discard, r.Body)
		})
		require.NoError(t, vm.ServeCommand(ctx, stream, uint32(i), h))
	}
	require.NoError(t, stream.CloseSend())
	_, err = stream.Recv()
	require.NoError(t, err)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	select {
	case data := <-console:
		require.Contains(t, data, `\dg`)
	case <-ctx.Done():
		t.Fatal("no console output")
	}
}
