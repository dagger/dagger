package core

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/internal/buildkit/executor"
	bkgw "github.com/dagger/dagger/internal/buildkit/frontend/gateway/client"
	"github.com/stretchr/testify/require"
)

func TestConvertResizeChannel(t *testing.T) {
	t.Parallel()

	t.Run("nil input", func(t *testing.T) {
		t.Parallel()
		require.Nil(t, convertResizeChannel(t.Context(), nil))
	})

	for _, mode := range []string{"cancel blocked send", "closed input", "forward resize"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				in := make(chan bkgw.WinSize, 1)
				if mode == "closed input" {
					close(in)
				} else {
					in <- bkgw.WinSize{Rows: 24, Cols: 80}
				}
				out := convertResizeChannel(ctx, in)
				t.Cleanup(func() {
					cancel()
					// Release a broken forwarder's pending send even after a
					// failed assertion, then observe its deferred close.
					timer := time.NewTimer(5 * time.Second)
					defer timer.Stop()
					for {
						select {
						case _, open := <-out:
							if !open {
								return
							}
						case <-timer.C:
							t.Error("resize forwarder did not exit during cleanup")
							return
						}
					}
				})

				// With no output reader, the pending resize must reach its
				// blocked send before cancellation is tested.
				synctest.Wait()
				if mode == "forward resize" {
					select {
					case size, open := <-out:
						require.True(t, open)
						require.Equal(t, executor.WinSize{Rows: 24, Cols: 80}, size)
					case <-time.After(5 * time.Second):
						t.Fatal("resize forwarder did not deliver the resize")
					}
				}
				if mode != "closed input" {
					cancel()
				}
				synctest.Wait()
				select {
				case _, open := <-out:
					require.False(t, open, "resize forwarder must exit and close its output")
				default:
					t.Fatal("resize forwarder did not close its output")
				}
			})
		})
	}
}

func TestRecordServiceAliases(t *testing.T) {
	t.Parallel()

	const primary = "db.a.session.dagger.local"
	const replica = "db.b.session.dagger.local"
	binding := func(name, alias string, svc *Service) ServiceBinding {
		t.Helper()
		b := ServiceBinding{Hostname: name, Aliases: AliasSet{alias}}
		result, err := dagql.NewResultForCall(svc, moduleObjectTestSyntheticCall(alias, svc))
		require.NoError(t, err)
		b.Service.Result = result
		return b
	}

	t.Run("separate bindings with the same short name", func(t *testing.T) {
		md := &engineutil.ExecutionMetadata{}
		err := recordServiceAliases(t.Context(), md, ServiceBindings{
			binding("db", "primary", &Service{}),
			binding("db", "replica", &Service{}),
		}, []*RunningService{{Host: primary}, {Host: replica}})
		require.NoError(t, err)
		require.Equal(t, map[string][]string{primary: {"primary"}, replica: {"replica"}}, md.ServiceAliases)
	})

	t.Run("IP endpoints with the same short name", func(t *testing.T) {
		web := NewServiceEndpoint(&Socket{Kind: SocketKindServiceTCP, Port: 80})
		web.ForwardLevel = ForwardLevelIP
		pair := &Service{Composite: true, Endpoints: []NamedEndpoint{
			{Name: "primary", Endpoint: web},
			{Name: "replica", Endpoint: web},
		}}
		md := &engineutil.ExecutionMetadata{}
		err := recordServiceAliases(t.Context(), md, ServiceBindings{binding("svc", "pair", pair)},
			[]*RunningService{{Host: "svc.session.dagger.local", endpointFQDNs: map[string]string{
				"primary": primary, "replica": replica,
			}}})
		require.NoError(t, err)
		require.Equal(t, map[string][]string{primary: {"primary.pair"}, replica: {"replica.pair"}}, md.ServiceAliases)
	})

	t.Run("tunnels use their advertised name", func(t *testing.T) {
		md := &engineutil.ExecutionMetadata{}
		err := recordServiceAliases(t.Context(), md, ServiceBindings{binding("tunnel", "app", &Service{})},
			[]*RunningService{{Host: "127.0.0.1"}})
		require.NoError(t, err)
		require.Equal(t, map[string][]string{"tunnel": {"app"}}, md.ServiceAliases)
	})

	t.Run("does not mutate shared metadata or include missing services", func(t *testing.T) {
		shared := map[string][]string{"other": {"other-alias"}}
		md := &engineutil.ExecutionMetadata{ServiceAliases: shared}
		b := binding(primary, "db", &Service{})
		err := recordServiceAliases(t.Context(), md, ServiceBindings{b, b, b}, []*RunningService{{Host: primary}, nil})
		require.NoError(t, err)
		require.Equal(t, map[string][]string{primary: {"db"}}, md.ServiceAliases)
		require.Equal(t, map[string][]string{"other": {"other-alias"}}, shared)
		require.NoError(t, recordServiceAliases(t.Context(), nil, ServiceBindings{b}, nil))
	})
}
