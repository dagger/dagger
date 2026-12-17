package sockets

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/githttpauth"
	"dagger.io/dagger/core/registryauth"
	"dagger.io/dagger/core/socket"
	"dagger.io/dagger/engineconn"
	"dagger.io/dagger/engineconn/streams"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// The real engine validates the owner and stores the route on the socket.
type registrations struct {
	streams.UnimplementedSocketListenerServer
	routes sync.Map
}

func (r *registrations) Listen(stream streams.SocketListener_ListenServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if _, ok := r.routes.LoadOrStore(req.ListenerId, req.ServerId); ok {
		return errors.New("already registered")
	}
	defer r.routes.Delete(req.ListenerId)
	if err := stream.Send(&streams.Listening{}); err != nil {
		return err
	}
	_, err = stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (r *registrations) server(id string) string {
	value, _ := r.routes.Load(id)
	server, _ := value.(string)
	return server
}

// Two SDK processes can share a session. Only their own listeners may
// receive calls, even when one of the processes disconnects.
func TestReverseRouting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	router := new(Router)
	mux := http.NewServeMux()
	mux.Handle(streams.ServerPath, router)
	var created atomic.Int32
	nodeID := regexp.MustCompile(`node\(id:\s*"([^"]+)"`)
	mux.HandleFunc("/query", func(w http.ResponseWriter, r *http.Request) {
		require.Empty(t, r.Header.Get(streams.ObjectIDMetaKey))
		w.Header().Set("Content-Type", "application/json")

		var body struct{ Query string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(body.Query, "socketListener") {
			created.Add(1)
			fmt.Fprintf(w, `{"data":{"socketListener":%q}}`, rand.Text())
			return
		}
		m := nodeID.FindStringSubmatch(body.Query)
		if len(m) != 2 {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"data":{"node":{"id":%q}}}`, m[1])
	})
	routes := new(registrations)
	control := grpc.NewServer()
	defer control.Stop()
	streams.RegisterSocketListenerServer(control, routes)
	mux.Handle(streams.SocketListener_Listen_FullMethodName, control)
	session := httptest.NewUnstartedServer(mux)
	session.Config.Protocols = new(http.Protocols)
	session.Config.Protocols.SetHTTP1(true)
	session.Config.Protocols.SetUnencryptedHTTP2(true)
	session.Start()
	defer session.Close()
	t.Setenv("DAGGER_SESSION_PORT", strconv.Itoa(session.Listener.Addr().(*net.TCPAddr).Port))
	t.Setenv("DAGGER_SESSION_TOKEN", "test")
	client := func() *dagger.Client {
		env, ok, err := engineconn.FromSessionEnv()
		require.NoError(t, err)
		require.True(t, ok)
		c, err := dagger.Connect(ctx, dagger.WithConn(env))
		require.NoError(t, err)
		return c
	}
	a, b := client(), client()
	defer a.Close()
	defer b.Close()
	listen := func(c *dagger.Client, msg string) string {
		s, err := core.NewQuery(c).SocketListener(ctx)
		require.NoError(t, err)
		ln, err := socket.Listen(ctx, s, socket.WithClient(c))
		require.NoError(t, err)
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = io.WriteString(conn, msg)
				conn.Close()
			}
		}()
		id, err := s.ID(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, id)
		return string(id)
	}
	first, second, other := listen(a, "one"), listen(a, "two"), listen(b, "other")
	require.EqualValues(t, 3, created.Load())
	firstServer := routes.server(first)
	require.NotEmpty(t, firstServer)
	require.Equal(t, firstServer, routes.server(second))
	require.NotEqual(t, firstServer, routes.server(other))
	_, err := socket.Listen(ctx, core.Loaded[*core.SocketListener](core.NewQuery(b), core.ID(first)), socket.WithClient(b))
	require.ErrorContains(t, err, "already registered")
	serve := func(router *Router) *grpc.ClientConn {
		t.Helper()
		grpcServer := grpc.NewServer()
		router.Register(grpcServer)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		go func() { _ = grpcServer.Serve(l) }()
		t.Cleanup(grpcServer.Stop)
		cc, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { cc.Close() })
		return cc
	}
	direct := serve(router)
	cc := serve(&Router{Upstream: direct})
	check := func(id, msg string) {
		t.Helper()
		stream, err := Open(ctx, cc, id, routes.server(id))
		require.NoError(t, err)
		require.NoError(t, stream.CloseSend())
		got, err := stream.Recv()
		require.NoError(t, err)
		require.Equal(t, msg, string(got.Data))
		closed, err := stream.Recv()
		require.NoError(t, err)
		require.True(t, closed.CloseWrite)
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
	}
	check(first, "one")

	t.Run("typed services share the route but cannot receive each other's calls", func(t *testing.T) {
		listener := func(id string) *core.SocketListener {
			return core.Loaded[*core.SocketListener](core.NewQuery(a), core.ID(id))
		}
		git, err := githttpauth.Serve(ctx, listener("git"), func(ctx context.Context, url string) (string, string, error) {
			if url != "https://git.example/repo" {
				return "", "", errors.New("sensitive upstream failure")
			}
			return "app", "token", nil
		}, githttpauth.WithClient(a))
		require.NoError(t, err)
		defer git.Close()
		registry, err := registryauth.Serve(ctx, listener("registry"), func(ctx context.Context, host, repo string, push bool) (string, string, error) {
			if host != "example.com" || repo != "org/app" || !push {
				return "", "", errors.New("unexpected request")
			}
			return "user", "password", nil
		}, registryauth.WithClient(a))
		require.NoError(t, err)
		defer registry.Close()
		gitCtx := routeContext(ctx, "git", firstServer)
		regCtx := routeContext(ctx, "registry", firstServer)
		req := &streams.GitCredentialRequest{Url: "https://git.example/repo"}
		gitClient := streams.NewGitHTTPAuthClient(cc)
		got, err := gitClient.GetGitCredential(gitCtx, req)
		require.NoError(t, err)
		require.Equal(t, "token", got.Password)
		_, err = gitClient.GetGitCredential(regCtx, req)
		require.Error(t, err)
		_, err = gitClient.GetGitCredential(gitCtx, &streams.GitCredentialRequest{})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sensitive upstream failure")
		cred, err := streams.NewContainerRegistryAuthClient(cc).GetRegistryCredential(regCtx, &streams.RegistryCredentialRequest{Host: "example.com", Repository: "org/app", Push: true})
		require.NoError(t, err)
		require.Equal(t, "password", cred.Password)
	})

	// Hold one call open without accepting it. Calls on the same channel
	// and on a second SDK must still complete.
	stalled, err := core.NewQuery(a).SocketListener(ctx)
	require.NoError(t, err)
	ln, err := socket.Listen(ctx, stalled, socket.WithClient(a))
	require.NoError(t, err)
	defer ln.Close()
	stalledID, err := stalled.ID(ctx)
	require.NoError(t, err)
	pending, err := Open(ctx, cc, string(stalledID), firstServer)
	require.NoError(t, err)
	check(other, "other")
	check(second, "two")
	require.NoError(t, ln.Close())
	_, err = pending.Recv()
	require.ErrorContains(t, err, "listener closed")

	require.NoError(t, a.Close())
	require.Eventually(t, func() bool { return router.Lookup(firstServer) == nil }, time.Second, time.Millisecond)
	_, err = Open(ctx, cc, first, firstServer)
	require.ErrorContains(t, err, "no server")
	check(other, "other")
}
