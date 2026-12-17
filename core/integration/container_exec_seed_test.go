package core

import (
	"context"
	"crypto/rand"
	"sync"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/internal/testutil"
)

// TestWithExecSeed verifies that withExec(seedPath, seedKey):
//  1. carries CoW scratch state across cache-missing execs sharing seedKey,
//  2. never includes seedKey in cache identity (same call with different/empty seedKey),
//  3. discards seedPath from the output container (zero snapshot/distributed-cache bloat),
//  4. does not pollute the seed on exec failure, and
//  5. isolates concurrent execs sharing seedKey via private CoW mounts.
func (ContainerSuite) TestWithExecSeed(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nonce := rand.Text()
	keyA := "seed-a-" + nonce
	keyB := "seed-b-" + nonce

	runExec := func(script, tag, seedPath, seedKey string) (string, error) {
		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}](c, t, `query Run($script: String!, $tag: String!, $seedPath: String!, $seedKey: String!) {
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", $script, $tag], seedPath: $seedPath, seedKey: $seedKey) {
						stdout
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"script":   script,
			"tag":      tag,
			"seedPath": seedPath,
			"seedKey":  seedKey,
		}})
		if err != nil {
			return "", err
		}
		return res.Container.From.WithExec.Stdout, nil
	}

	// 1. First exec starts empty and leaves state for seedKey.
	out1, err := runExec(`cat /inc/state 2>/dev/null || echo empty; echo v1 > /inc/state`, "step1-"+nonce, "/inc", keyA)
	require.NoError(t, err)
	require.Equal(t, "empty\n", out1)

	// 2. Cache-key invariance: same args + seedPath with a different or empty
	// seedKey hits the exact same cached result.
	out1Other, err := runExec(`cat /inc/state 2>/dev/null || echo empty; echo v1 > /inc/state`, "step1-"+nonce, "/inc", keyB)
	require.NoError(t, err)
	require.Equal(t, out1, out1Other)

	out1Empty, err := runExec(`cat /inc/state 2>/dev/null || echo empty; echo v1 > /inc/state`, "step1-"+nonce, "/inc", "")
	require.NoError(t, err)
	require.Equal(t, out1, out1Empty)

	// 3. Second distinct exec with same seedKey inherits v1 via CoW and updates to v2.
	out2, err := runExec(`cat /inc/state 2>/dev/null || echo empty; echo v2 > /inc/state`, "step2-"+nonce, "/inc", keyA)
	require.NoError(t, err)
	require.Equal(t, "v1\n", out2)

	// 4. Failed exec must not pollute the stored seed.
	_, err = runExec(`echo corrupt > /inc/state; exit 1`, "fail-"+nonce, "/inc", keyA)
	require.Error(t, err)

	out3, err := runExec(`cat /inc/state 2>/dev/null || echo empty`, "step3-"+nonce, "/inc", keyA)
	require.NoError(t, err)
	require.Equal(t, "v2\n", out3)

	// 5. Output isolation: /inc/state is not kept in the output container rootfs.
	res, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithExec struct {
					Exists bool
				}
			}
		}
	}](c, t, `query CheckClean($tag: String!, $seedKey: String!) {
		container {
			from(address: "`+alpineImage+`") {
				withExec(args: ["sh", "-c", "echo secret > /inc/state", $tag], seedPath: "/inc", seedKey: $seedKey) {
					exists(path: "/inc/state")
				}
			}
		}
	}`, &testutil.QueryOptions{Variables: map[string]any{
		"tag":     "clean-" + nonce,
		"seedKey": keyA,
	}})
	require.NoError(t, err)
	require.False(t, res.Container.From.WithExec.Exists, "seedPath contents must not remain in output container")

	// 6. Concurrency isolation: two simultaneous execs with the same seedKey
	// each get a private CoW copy and cannot observe each other's writes.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	outs := make([]string, 2)
	for i, marker := range []string{"worker0", "worker1"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = runExec(
				`echo `+marker+` > /inc/mine; sleep 0.2; cat /inc/mine`,
				"conc-"+marker+"-"+nonce,
				"/inc",
				keyA,
			)
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, "worker0\n", outs[0])
	require.Equal(t, "worker1\n", outs[1])

	// 7. Argument validation: seedKey without seedPath and seedPath="/" are rejected.
	_, err = runExec(`echo ok`, "bad-empty-path-"+nonce, "", keyA)
	require.Error(t, err)
	require.Contains(t, err.Error(), "seedKey requires seedPath")

	_, err = runExec(`echo ok`, "bad-root-path-"+nonce, "/", keyA)
	require.Error(t, err)
	require.Contains(t, err.Error(), "seedPath cannot be /")
}
