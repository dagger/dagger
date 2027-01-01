package core

// These tests cover the GraphQL Container object: image selection, execs,
// filesystems, environment, mounts, exports, and other container operations.
//
// See also:
// - services_test.go: service lifecycle around containers.
// - platform_test.go: platform-aware container execution.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkcore "dagger.io/dagger/core"
	"dagger.io/dagger/core/registryauth"

	"github.com/containerd/platforms"
	engineconfig "github.com/dagger/dagger/engine/config"
	"github.com/dagger/dagger/engine/telemetryattrs"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	resolverconfig "github.com/dagger/dagger/internal/buildkit/util/resolver/config"
	telemetry "github.com/dagger/otel-go"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"dagger.io/dagger"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/schema"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
)

type ContainerSuite struct{}

func TestContainer(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(ContainerSuite{})
}

func (ContainerSuite) TestScratch(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			ID     string
			Rootfs struct {
				Entries []string
			}
		}
	}](t,
		`{
			container {
				id
				rootfs {
					entries
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Empty(t, res.Container.Rootfs.Entries)
}

func (ContainerSuite) TestFrom(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				File struct {
					Contents string
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
                    file(path: "/etc/alpine-release") {
                        contents
                    }
				}
			}
		}`, nil)
	require.NoError(t, err)

	releaseStr := res.Container.From.File.Contents
	require.Equal(t, distconsts.AlpineVersion, strings.TrimSpace(releaseStr))
}

func (ContainerSuite) TestWithRootFS(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	alpine316 := sdkcore.NewQuery(c).Container().From(alpineImage)

	alpine316ReleaseStr, err := alpine316.File("/etc/alpine-release").Contents(ctx)
	require.NoError(t, err)

	alpine316ReleaseStr = strings.TrimSpace(alpine316ReleaseStr)
	dir := alpine316.Rootfs()
	_, err = sdkcore.NewQuery(c).Container().WithEnvVariable("ALPINE_RELEASE", alpine316ReleaseStr).WithRootfs(dir).WithExec([]string{
		"/bin/sh",
		"-c",
		"test -f /etc/alpine-release && test \"$(head -n 1 /etc/alpine-release)\" = \"$ALPINE_RELEASE\"",
	}).Sync(ctx)

	require.NoError(t, err)

	alpine315 := sdkcore.NewQuery(c).Container().From(alpineImage)

	varVal := "testing123"

	alpine315WithVar := alpine315.WithEnvVariable("DAGGER_TEST", varVal)
	varValResp, err := alpine315WithVar.EnvVariable(ctx, "DAGGER_TEST")
	require.NoError(t, err)

	require.Equal(t, varVal, varValResp)

	alpine315ReplacedFS := alpine315WithVar.WithRootfs(dir)

	varValResp, err = alpine315ReplacedFS.EnvVariable(ctx, "DAGGER_TEST")
	require.NoError(t, err)
	require.Equal(t, varVal, varValResp)

	releaseStr, err := alpine315ReplacedFS.File("/etc/alpine-release").Contents(ctx)
	require.NoError(t, err)

	require.Equal(t, distconsts.AlpineVersion, strings.TrimSpace(releaseStr))
}

func (ContainerSuite) TestScratchRootFSDoesNotAliasSelectedDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	entries, err := sdkcore.NewQuery(c).Container().Rootfs().Entries(ctx)
	require.NoError(t, err)
	require.Empty(t, entries)

	withFile := sdkcore.NewQuery(c).Container().Rootfs().WithNewFile("foo", "bar")
	contents, err := withFile.File("foo").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "bar", contents)

	entries, err = sdkcore.NewQuery(c).Container().Rootfs().Entries(ctx)
	require.NoError(t, err)
	require.Empty(t, entries)
}

//go:embed testdata/hello.go
var helloSrc string

func (ContainerSuite) TestWithRootFSSubdir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	hello := sdkcore.NewQuery(c).Directory().WithNewFile("main.go", helloSrc).File("main.go")

	ctr := sdkcore.NewQuery(c).Container().
		From(golangImage).
		WithMountedFile("/src/main.go", hello).
		WithEnvVariable("CGO_ENABLED", "0").
		WithExec([]string{"go", "build", "-o", "/out/hello", "/src/main.go"})

	out, err := sdkcore.NewQuery(c).Container().
		WithRootfs(ctr.Directory("/out")).
		WithExec([]string{"/hello"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "Hello, world!\n", out)
}

// An image holds the root that withExec sees, also when that root is a directory
// below the snapshot it lives in.
func (ContainerSuite) TestWithRootFSSubdirImage(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The snapshot around /image holds the whole of another filesystem.
	image := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", "mkdir /image && cp -a /bin /lib /image/ && echo below > /image/marker"}).
		Directory("/image")

	ctr := sdkcore.NewQuery(c).Container().
		WithRootfs(image).
		WithExec([]string{"/bin/sh", "-c", "echo on-top > /added"})
	check := []string{"/bin/sh", "-c", "test ! -e /image && cat /marker /added"}
	const want = "below\non-top\n"

	out, err := ctr.WithExec(check).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, want, out)

	t.Run("tarball", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().Import(ctr.AsTarball()).WithExec(check).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, want, out)
	})

	t.Run("publish", func(ctx context.Context, t *testctx.T) {
		pushedRef, err := ctr.Publish(ctx, registryRef("container-withrootfs-subdir"))
		require.NoError(t, err)

		out, err := sdkcore.NewQuery(c).Container().From(pushedRef).WithExec(check).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, want, out)

		parsedRef, err := name.ParseReference(pushedRef, name.Insecure)
		require.NoError(t, err)
		imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
		require.NoError(t, err)
		img, err := imgDesc.Image()
		require.NoError(t, err)
		manifest, err := img.Manifest()
		require.NoError(t, err)
		require.Len(t, manifest.Layers, 2, "one layer for the root and one for the exec on top of it")
	})
}

// A rootfs taken from a subdirectory is that directory as it is: its entries'
// metadata, its own mode and owner, and links that leave it, unfollowed.
func (ContainerSuite) TestWithRootFSSubdirKeepsDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	tools := sdkcore.NewQuery(c).Container().From(alpineImage).WithExec([]string{"apk", "add", "--no-cache", "attr"})
	image := tools.
		WithExec([]string{"sh", "-ec", `
			mkdir -p /image/sub /outside
			echo outside > /outside/file
			cp -a /bin /lib /image/
			cd /image
			echo a > file
			ln file hard
			ln -s file rel
			ln -s /outside/file abs
			ln -s ../outside/file up
			ln -s nowhere dangling
			chown 1000:1001 sub file
			chmod 0741 sub
			setfattr -n user.probe -v onfile file
			setfattr -n user.probe -v onsub sub
			touch -h -d @1600000000 file rel abs up dangling sub
			chown 1002:1003 .
			chmod 0750 .
			touch -d @1600000001 .
		`}).
		Directory("/image")

	// Mounting a directory shows it without the mount points that an exec adds
	// to its root. Of the root's own metadata, a mount shows only the owner that
	// every directory with a snapshot of its own keeps, so its mode is read
	// below.
	list := func(dir *sdkcore.Directory) string {
		out, err := tools.
			WithMountedDirectory("/m", dir).
			WithExec([]string{"sh", "-ec", `
				cd /m
				ls -A
				stat -c '%u:%g' .
				stat -c '%n %F %a %u:%g %Y' file hard rel abs up dangling sub
				test "$(stat -c %i file)" = "$(stat -c %i hard)"
				for l in rel abs up dangling; do readlink $l; done
				getfattr -h -d -m - file sub
			`}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	rootfs := sdkcore.NewQuery(c).Container().WithRootfs(image).Rootfs()
	want := list(image)
	require.Contains(t, want, "\n1002:1003\n")
	require.Contains(t, want, `user.probe="onfile"`)
	require.Equal(t, want, list(rootfs))
	stat, err := rootfs.Stat(ctx, ".")
	require.NoError(t, err)
	mode, err := stat.Permissions(ctx)
	require.NoError(t, err)
	require.Equal(t, 0o750, mode)

	_, err = sdkcore.NewQuery(c).Container().
		WithRootfs(image).
		WithExec([]string{"/bin/sh", "-c", "test ! -e /abs && test ! -e /up && test ! -e /outside"}).
		Sync(ctx)
	require.NoError(t, err)
}

func (ContainerSuite) TestExecSync(ctx context.Context, t *testctx.T) {
	// A successful sync doesn't prove anything. As soon as you call other
	// leaves to check things, they could be the ones triggering execution.
	// Still, sync can be useful for short-circuiting.
	_, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithExec struct {
					Sync string
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["false"]) {
						sync
					}
				}
			}
		}`, nil)
	requireErrOut(t, err, "exit code: 1")
}

func (ContainerSuite) TestError(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name        string
		query       string
		expectedErr *string
	}{
		{
			"with error message",
			`
			{
				container {
					from(address: "` + alpineImage + `") {
						withError(err: "error raised") {
							sync
						}
					}
				}
			}`,
			ptr("error raised"),
		},
		{
			"with empty error message",
			`
			{
				container {
					from(address: "` + alpineImage + `") {
						withError(err: "") {
							sync
						}
					}
				}
			}`,
			nil,
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := testutil.Query[struct {
				Container struct {
					From struct {
						WithError struct {
							Sync string
						}
					}
				}
			}](t, tc.query, nil)
			if tc.expectedErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, *tc.expectedErr)
			}
		})
	}
}

func (ContainerSuite) TestExecStdoutStderr(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("stdout", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"echo", "hello"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", out)
	})

	t.Run("stderr", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"sh", "-c", "echo goodbye > /dev/stderr"}).
			Stderr(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", out)
	})

	t.Run("stdout without exec", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			Stdout(ctx)
		requireErrOut(t, err, "no command has been set")
	})

	t.Run("stderr without exec", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			Stderr(ctx)
		requireErrOut(t, err, "no command has been set")
	})
}

func (ContainerSuite) TestExecCombinedOutput(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithNewFile("/test.sh", `echo "out"
echo "err" >&2
`).
		WithExec([]string{"sh", "/test.sh"})
	out, err := ctr.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, out, "out\n")

	out, err = ctr.Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "err\n")

	out, err = ctr.CombinedOutput(ctx)
	require.NoError(t, err)
	// order is not guarantee, but we can ensure both expected lines are present
	require.Contains(t, out, "out\n")
	require.Contains(t, out, "err\n")
}

func (ContainerSuite) TestExecStdin(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithExec struct {
					Stdout string
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["cat"], stdin: "hello") {
						stdout
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.WithExec.Stdout, "hello")
}

func (ContainerSuite) TestExecRedirectStdin(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().WithNewFile("input.txt", "redirected stdin")
	execWithMount := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedDirectory("/mnt", dir).
		WithExec([]string{"cat"}, sdkcore.ContainerWithExecOpts{
			RedirectStdin:  "/mnt/input.txt",
			RedirectStdout: "/mnt/out",
		})

	stdout, err := execWithMount.File("/mnt/out").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "redirected stdin", stdout)
}

func (ContainerSuite) TestExecRedirectStdinSecret(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	secret := sdkcore.NewQuery(c).SetSecret("my-secret", "secret stdin")
	execWithSecret := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedSecret("/mnt/secret", secret).
		WithExec([]string{"sh", "-c", "cat | tr '[a-z]' '[A-Z]'"}, sdkcore.ContainerWithExecOpts{
			RedirectStdin:  "/mnt/secret",
			RedirectStdout: "/mnt/out",
		})

	stdout, err := execWithSecret.File("/mnt/out").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "SECRET STDIN", stdout)
}

func (ContainerSuite) TestExecRedirectStdoutStderr(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("exec", func(ctx context.Context, t *testctx.T) {
		exec := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"sh", "-c", "echo hello; echo goodbye >/dev/stderr"}, sdkcore.ContainerWithExecOpts{
				RedirectStdout: "out",
				RedirectStderr: "err",
			})

		stdout, err := exec.File("out").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", stdout)
		stderr, err := exec.File("err").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", stderr)

		stdout, err = exec.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", stdout)

		stderr, err = exec.Stderr(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", stderr)
	})

	t.Run("exec with mount", func(ctx context.Context, t *testctx.T) {
		// same as above, but with a mounted directory instead
		exec := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedDirectory("/mnt", sdkcore.NewQuery(c).Directory()).
			WithExec([]string{"sh", "-c", "echo hello; echo goodbye >/dev/stderr"}, sdkcore.ContainerWithExecOpts{
				RedirectStdout: "/mnt/out",
				RedirectStderr: "/mnt/err",
			})

		stdout, err := exec.File("/mnt/out").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", stdout)
		stderr, err := exec.File("/mnt/err").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", stderr)

		stdout, err = exec.Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", stdout)

		stderr, err = exec.Stderr(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", stderr)
	})
}

// TestExecRedirectNotLogged: a stream redirected to a file goes only to that
// file, not to the exec's logs, while the other stream is still logged.
// Container.stdout/stderr keep returning the redirected output. Clients on API
// views before v1.0.0 keep the old behavior of logging the redirected stream
// too.
func (ContainerSuite) TestExecRedirectNotLogged(ctx context.Context, t *testctx.T) {
	// The markers are upper-cased by the exec so they only ever appear in its
	// output, never in its args.
	execs := func(c *dagger.Client, cacheBuster string) (redirectOut, redirectErr *sdkcore.Container) {
		base := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("CACHEBUST", cacheBuster)
		redirectOut = base.WithExec([]string{"sh", "-c",
			"echo out-redirected | tr a-z A-Z; echo err-logged | tr a-z A-Z >&2",
		}, sdkcore.ContainerWithExecOpts{
			RedirectStdout: "/out",
		})
		redirectErr = base.WithExec([]string{"sh", "-c",
			"echo out-logged | tr a-z A-Z; echo err-redirected | tr a-z A-Z >&2",
		}, sdkcore.ContainerWithExecOpts{
			RedirectStderr: "/err",
		})
		return redirectOut, redirectErr
	}

	// execLogs runs both execs in a fresh traced session and returns every log
	// record body the session emitted.
	execLogs := func(t *testctx.T, cfg engineconn.Config, cacheBuster string) string {
		c, sink := connectWithTrace(ctx, t, cfg)
		redirectOut, redirectErr := execs(c, cacheBuster)

		// Only sync here: reading the output back (File.contents,
		// Container.stdout) would put it in the logs as call results.
		_, err := redirectOut.Sync(ctx)
		require.NoError(t, err)
		_, err = redirectErr.Sync(ctx)
		require.NoError(t, err)

		require.NoError(t, c.Close()) // close + flush logs

		_, logReqs := sink.capture()
		var logs strings.Builder
		for _, req := range logReqs {
			for _, rl := range req.GetResourceLogs() {
				for _, sl := range rl.GetScopeLogs() {
					for _, rec := range sl.GetLogRecords() {
						logs.WriteString(rec.GetBody().GetStringValue())
						logs.Write(rec.GetBody().GetBytesValue())
					}
				}
			}
		}
		return logs.String()
	}

	t.Run("legacy view logs redirected output", func(ctx context.Context, t *testctx.T) {
		logs := execLogs(t, engineconn.Config{VersionOverride: "v0.21.5"}, rand.Text())
		require.Contains(t, logs, "ERR-LOGGED")
		require.Contains(t, logs, "OUT-LOGGED")
		require.Contains(t, logs, "OUT-REDIRECTED")
		require.Contains(t, logs, "ERR-REDIRECTED")
	})

	cacheBuster := rand.Text()
	logs := execLogs(t, engineconn.Config{}, cacheBuster)
	require.Contains(t, logs, "ERR-LOGGED")
	require.Contains(t, logs, "OUT-LOGGED")
	require.NotContains(t, logs, "OUT-REDIRECTED")
	require.NotContains(t, logs, "ERR-REDIRECTED")

	// The redirected output still lands in the file and in Container.stdout
	// and stderr. Read it back from a separate session.
	redirectOut, redirectErr := execs(connect(ctx, t), cacheBuster)

	out, err := redirectOut.File("/out").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "OUT-REDIRECTED\n", out)
	out, err = redirectOut.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "OUT-REDIRECTED\n", out)

	errOut, err := redirectErr.File("/err").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "ERR-REDIRECTED\n", errOut)
	errOut, err = redirectErr.Stderr(ctx)
	require.NoError(t, err)
	require.Equal(t, "ERR-REDIRECTED\n", errOut)
}

// Each exec stacks a layer on the container's root filesystem. However many
// stack, the root directory keeps its owner, and every exec's files.
func (ContainerSuite) TestLongExecChain(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const execs = 140
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"chown", "1000:1000", "/"})
	for i := range execs {
		ctr = ctr.WithExec([]string{"touch", fmt.Sprintf("/f%03d", i)})
		if i%20 == 19 {
			// Evaluate as the chain grows, so each query stays small.
			var err error
			ctr, err = ctr.Sync(ctx)
			require.NoError(t, err)
		}
	}
	out, err := ctr.WithExec([]string{"sh", "-c", "stat -c %u:%g / && ls / | grep -c '^f[0-9]'"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("1000:1000\n%d\n", execs), out)
}

func (ContainerSuite) TestExecWithWorkdir(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithWorkdir struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					withWorkdir(path: "/usr") {
						withExec(args: ["pwd"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.WithWorkdir.WithExec.Stdout, "/usr\n")
}

func (ContainerSuite) TestExecWithoutWorkdir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	res, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/usr").
		WithoutWorkdir().
		WithExec([]string{"pwd"}).
		Stdout(ctx)

	require.NoError(t, err)
	require.Equal(t, "/\n", res)
}

func (ContainerSuite) TestExecWithUser(ctx context.Context, t *testctx.T) {
	type resType struct {
		Container struct {
			From struct {
				User string

				WithUser struct {
					User     string
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}

	t.Run("user name", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[resType](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					user
					withUser(name: "daemon") {
						user
						withExec(args: ["whoami"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, "", res.Container.From.User)
		require.Equal(t, "daemon", res.Container.From.WithUser.User)
		require.Equal(t, "daemon\n", res.Container.From.WithUser.WithExec.Stdout)
	})

	t.Run("user and group name", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[resType](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					user
					withUser(name: "daemon:floppy") {
						user
						withExec(args: ["sh", "-c", "whoami; groups"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, "", res.Container.From.User)
		require.Equal(t, "daemon:floppy", res.Container.From.WithUser.User)
		require.Equal(t, "daemon\nfloppy\n", res.Container.From.WithUser.WithExec.Stdout)
	})

	t.Run("user ID", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[resType](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					user
					withUser(name: "2") {
						user
						withExec(args: ["whoami"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, "", res.Container.From.User)
		require.Equal(t, "2", res.Container.From.WithUser.User)
		require.Equal(t, "daemon\n", res.Container.From.WithUser.WithExec.Stdout)
	})

	t.Run("user and group ID", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[resType](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					user
					withUser(name: "2:11") {
						user
						withExec(args: ["sh", "-c", "whoami; groups"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, "", res.Container.From.User)
		require.Equal(t, "2:11", res.Container.From.WithUser.User)
		require.Equal(t, "daemon\nfloppy\n", res.Container.From.WithUser.WithExec.Stdout)
	})

	t.Run("stdin", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[resType](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withUser(name: "daemon") {
						withExec(args: ["sh"], stdin: "whoami") {
							stdout
						}
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, "daemon\n", res.Container.From.WithUser.WithExec.Stdout)
	})
}

func (ContainerSuite) TestExecWithoutUser(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	res, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithUser("daemon").
		WithoutUser().
		WithExec([]string{"whoami"}).
		Stdout(ctx)

	require.NoError(t, err)
	require.Equal(t, "root\n", res)
}

func (ContainerSuite) TestExecWithEntrypoint(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := sdkcore.NewQuery(c).Container().From(alpineImage)
	withEntry := base.WithEntrypoint([]string{"sh"})

	t.Run("before", func(ctx context.Context, t *testctx.T) {
		before, err := base.Entrypoint(ctx)
		require.NoError(t, err)
		require.Empty(t, before)
	})

	t.Run("after", func(ctx context.Context, t *testctx.T) {
		after, err := withEntry.Entrypoint(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"sh"}, after)
	})

	t.Run("used", func(ctx context.Context, t *testctx.T) {
		used, err := withEntry.WithExec([]string{"-c", "echo $HOME"}, sdkcore.ContainerWithExecOpts{
			UseEntrypoint: true,
		}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/root\n", used)
	})

	t.Run("prepended to exec", func(ctx context.Context, t *testctx.T) {
		_, err := withEntry.WithExec([]string{"sh", "-c", "echo $HOME"}, sdkcore.ContainerWithExecOpts{
			UseEntrypoint: true,
		}).Sync(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "can't open 'sh'")
	})

	t.Run("skipped", func(ctx context.Context, t *testctx.T) {
		skipped, err := withEntry.WithExec([]string{"sh", "-c", "echo $HOME"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/root\n", skipped)
	})

	t.Run("unset default args", func(ctx context.Context, t *testctx.T) {
		removed, err := base.
			WithDefaultArgs([]string{"foobar"}).
			WithEntrypoint([]string{"echo"}).
			WithExec(nil, sdkcore.ContainerWithExecOpts{
				UseEntrypoint: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "\n", removed)
	})

	t.Run("kept default args", func(ctx context.Context, t *testctx.T) {
		kept, err := base.
			WithDefaultArgs([]string{"foobar"}).
			WithEntrypoint([]string{"echo"}, sdkcore.ContainerWithEntrypointOpts{
				KeepDefaultArgs: true,
			}).
			WithExec(nil, sdkcore.ContainerWithExecOpts{
				UseEntrypoint: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foobar\n", kept)
	})

	t.Run("cleared", func(ctx context.Context, t *testctx.T) {
		withoutEntry := withEntry.WithEntrypoint(nil)
		removed, err := withoutEntry.Entrypoint(ctx)
		require.NoError(t, err)
		require.Empty(t, removed)
	})
}

func (ContainerSuite) TestExecWithoutEntrypoint(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("cleared entrypoint", func(ctx context.Context, t *testctx.T) {
		res, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			// if not unset this would return an error
			WithEntrypoint([]string{"foo"}).
			WithoutEntrypoint().
			WithExec([]string{"echo", "-n", "foobar"}, sdkcore.ContainerWithExecOpts{
				UseEntrypoint: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foobar", res)
	})

	t.Run("cleared entrypoint with default args", func(ctx context.Context, t *testctx.T) {
		res, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEntrypoint([]string{"foo"}).
			WithDefaultArgs([]string{"echo", "-n", "foobar"}).
			WithoutEntrypoint().
			Stdout(ctx)
		requireErrOut(t, err, "no command has been set")
		require.Empty(t, res)
	})

	t.Run("cleared entrypoint without default args", func(ctx context.Context, t *testctx.T) {
		res, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEntrypoint([]string{"foo"}).
			WithDefaultArgs([]string{"echo", "-n", "foobar"}).
			WithoutEntrypoint(sdkcore.ContainerWithoutEntrypointOpts{
				KeepDefaultArgs: true,
			}).
			WithExec(nil).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "foobar", res)
	})
}

func (ContainerSuite) TestWithDefaultArgs(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				Entrypoint  []string
				DefaultArgs []string
				WithExec    struct {
					Stdout string
				}
				WithDefaultArgs struct {
					Entrypoint  []string
					DefaultArgs []string
				}
				WithEntrypoint struct {
					Entrypoint  []string
					DefaultArgs []string
					WithExec    struct {
						Stdout string
					}
					WithDefaultArgs struct {
						Entrypoint  []string
						DefaultArgs []string
						WithExec    struct {
							Stdout string
						}
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					entrypoint
					defaultArgs
					withDefaultArgs(args: []) {
						entrypoint
						defaultArgs
					}

					withEntrypoint(args: ["sh", "-c"]) {
						entrypoint
						defaultArgs

						withExec(args: ["echo $HOME"], useEntrypoint: true) {
							stdout
						}

						withDefaultArgs(args: ["id"]) {
							entrypoint
							defaultArgs

							withExec(args: [], useEntrypoint: true) {
								stdout
							}
						}
					}
				}
			}
		}`, nil)
	t.Run("default alpine (no entrypoint)", func(ctx context.Context, t *testctx.T) {
		require.NoError(t, err)
		require.Empty(t, res.Container.From.Entrypoint)
		require.Equal(t, []string{"/bin/sh"}, res.Container.From.DefaultArgs)
	})

	t.Run("with nil default args", func(ctx context.Context, t *testctx.T) {
		require.Empty(t, res.Container.From.WithDefaultArgs.Entrypoint)
		require.Empty(t, res.Container.From.WithDefaultArgs.DefaultArgs)
	})

	t.Run("with entrypoint set", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, []string{"sh", "-c"}, res.Container.From.WithEntrypoint.Entrypoint)
		require.Empty(t, res.Container.From.WithEntrypoint.DefaultArgs)
	})

	t.Run("with exec args", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "/root\n", res.Container.From.WithEntrypoint.WithExec.Stdout)
	})

	t.Run("with default args set", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, []string{"sh", "-c"}, res.Container.From.WithEntrypoint.WithDefaultArgs.Entrypoint)
		require.Equal(t, []string{"id"}, res.Container.From.WithEntrypoint.WithDefaultArgs.DefaultArgs)

		require.Equal(t, "uid=0(root) gid=0(root) groups=0(root),1(bin),2(daemon),3(sys),4(adm),6(disk),10(wheel),11(floppy),20(dialout),26(tape),27(video)\n", res.Container.From.WithEntrypoint.WithDefaultArgs.WithExec.Stdout)
	})
}

func (ContainerSuite) TestExecWithoutDefaultArgs(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	res, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithEntrypoint([]string{"echo", "-n"}).
		WithDefaultArgs([]string{"foo"}).
		WithoutDefaultArgs().
		WithExec(nil, sdkcore.ContainerWithExecOpts{
			UseEntrypoint: true,
		}).
		Stdout(ctx)

	require.NoError(t, err)
	require.Equal(t, "", res)
}

func (ContainerSuite) TestExecWithEnvVariable(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithEnvVariable struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					withEnvVariable(name: "FOO", value: "bar") {
						withExec(args: ["env"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Contains(t, res.Container.From.WithEnvVariable.WithExec.Stdout, "FOO=bar\n")
}

func (ContainerSuite) TestVariables(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				EnvVariables []core.EnvVariable
				WithExec     struct {
					Stdout string
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					envVariables {
						name
						value
					}
					withExec(args: ["env"]) {
						stdout
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, []core.EnvVariable{
		{Name: "PATH", Value: "/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		{Name: "GOLANG_VERSION", Value: "1.18.2"},
		{Name: "GOPATH", Value: "/go"},
	}, res.Container.From.EnvVariables)
	require.Contains(t, res.Container.From.WithExec.Stdout, "GOPATH=/go\n")
}

func (ContainerSuite) TestVariable(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	res, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				EnvVariable *string
			}
		}
	}](c, t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					envVariable(name: "GOLANG_VERSION")
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.NotNil(t, res.Container.From.EnvVariable)
	require.Equal(t, "1.18.2", *res.Container.From.EnvVariable)

	res, err = testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				EnvVariable *string
			}
		}
	}](c, t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					envVariable(name: "UNKNOWN")
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Nil(t, res.Container.From.EnvVariable)
}

func (ContainerSuite) TestWithoutVariable(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithoutEnvVariable struct {
					EnvVariables []core.EnvVariable
					WithExec     struct {
						Stdout string
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					withoutEnvVariable(name: "GOLANG_VERSION") {
						envVariables {
							name
							value
						}
						withExec(args: ["env"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.WithoutEnvVariable.EnvVariables, []core.EnvVariable{
		{Name: "PATH", Value: "/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		{Name: "GOPATH", Value: "/go"},
	})
	require.NotContains(t, res.Container.From.WithoutEnvVariable.WithExec.Stdout, "GOLANG_VERSION")
}

func (ContainerSuite) TestEnvVariablesReplace(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithEnvVariable struct {
					EnvVariables []core.EnvVariable
					WithExec     struct {
						Stdout string
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					withEnvVariable(name: "GOPATH", value: "/gone") {
						envVariables {
							name
							value
						}
						withExec(args: ["env"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.WithEnvVariable.EnvVariables, []core.EnvVariable{
		{Name: "PATH", Value: "/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		{Name: "GOLANG_VERSION", Value: "1.18.2"},
		{Name: "GOPATH", Value: "/gone"},
	})
	require.Contains(t, res.Container.From.WithEnvVariable.WithExec.Stdout, "GOPATH=/gone\n")
}

func (ContainerSuite) TestWithEnvVariableExpand(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("add env var without expansion", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("FOO", "foo:$PATH").
			WithExec([]string{"printenv", "FOO"}).
			Stdout(ctx)

		require.NoError(t, err)
		require.Equal(t, "foo:$PATH\n", out)
	})

	t.Run("add env var with expansion", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("USER_PATH", "/opt").
			WithEnvVariable(
				"PATH",
				"${USER_PATH}/bin:$PATH",
				sdkcore.ContainerWithEnvVariableOpts{
					Expand: true,
				},
			).
			WithExec([]string{"printenv", "PATH"}).
			Stdout(ctx)

		require.NoError(t, err)
		require.Equal(t,
			"/opt/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/dev/.dagger\n",
			out,
		)
	})
}

func (ContainerSuite) TestVolatileVariables(ctx context.Context, t *testctx.T) {
	t.Run("cache ignores value changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		base := sdkcore.NewQuery(c).Container().From(alpineImage)

		run := func(runID string) string {
			out, err := base.
				WithVolatileVariable("RUN_ID", runID).
				WithExec([]string{"sh", "-c", "head -c 32 /dev/random | sha256sum | cut -d ' ' -f1"}).
				Stdout(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}

		out1 := run(rand.Text())
		out2 := run(rand.Text())
		require.Equal(t, out1, out2, "execution was re-run when only a volatile variable changed")
	})

	t.Run("cache ignores value changes through from", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		run := func(runID string) string {
			out, err := sdkcore.NewQuery(c).Container().
				WithVolatileVariable("RUN_ID", runID).
				From(alpineImage).
				WithExec([]string{"sh", "-c", "head -c 32 /dev/random | sha256sum | cut -d ' ' -f1"}).
				Stdout(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}

		out1 := run(rand.Text())
		out2 := run(rand.Text())
		require.Equal(t, out1, out2, "execution was re-run when only a volatile variable changed below from")
	})

	t.Run("rerun sees latest value when another input changes", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		run := func(marker, runID string) string {
			out, err := sdkcore.NewQuery(c).Container().
				From(alpineImage).
				WithNewFile("/marker", marker).
				WithVolatileVariable("RUN_ID", runID).
				WithExec([]string{"sh", "-c", `printf '%s:%s' "$RUN_ID" "$(cat /marker)"`}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}

		out1 := run("a", "one")
		out2 := run("b", "two")
		require.Equal(t, "one:a", out1)
		require.Equal(t, "two:b", out2)
	})

	t.Run("visibility excludes volatile vars", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("PERSIST", "persist").
			WithVolatileVariable("VOL", "volatile")

		vars, err := ctr.EnvVariables(ctx)
		require.NoError(t, err)
		for _, envVar := range vars {
			name, err := envVar.Name(ctx)
			require.NoError(t, err)
			require.NotEqual(t, "VOL", name)
		}

		persistentVal, err := ctr.EnvVariable(ctx, "PERSIST")
		require.NoError(t, err)
		require.Equal(t, "persist", persistentVal)

		volatileVal, err := ctr.EnvVariable(ctx, "VOL")
		require.NoError(t, err)
		require.Empty(t, volatileVal)

		out, err := ctr.WithExec([]string{"sh", "-c", `printf '%s:%s' "$PERSIST" "$VOL"`}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "persist:volatile", out)
	})

	t.Run("volatile value overrides persistent env and can be removed", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("FOO", "persist").
			WithVolatileVariable("FOO", "first").
			WithVolatileVariable("FOO", "second")

		envVal, err := ctr.EnvVariable(ctx, "FOO")
		require.NoError(t, err)
		require.Equal(t, "persist", envVal)

		out, err := ctr.WithExec([]string{"sh", "-c", `printf '%s' "$FOO"`}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "second", out)

		out, err = ctr.
			WithoutVolatileVariable("FOO").
			WithExec([]string{"sh", "-c", `printf '%s' "$FOO"`}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "persist", out)
	})

	t.Run("removing a volatile variable with no persistent fallback unsets it", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		out, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithVolatileVariable("FOO", "volatile").
			WithoutVolatileVariable("FOO").
			WithExec([]string{"sh", "-c", `printf '%s' "${FOO-unset}"`}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "unset", out)
	})

	t.Run("service start does not see volatile vars", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		svc := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithDefaultArgs([]string{"sh", "-c", `test -z "$VOL" && sleep 1`}).
			WithVolatileVariable("VOL", "volatile").
			AsService()

		_, err := svc.Start(ctx)
		require.NoError(t, err)
	})

	t.Run("export excludes volatile vars", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		imagePath := filepath.Join(t.TempDir(), rand.Text()+".tar")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("PERSIST", "persist").
			WithVolatileVariable("VOL", "volatile")

		actual, err := ctr.Export(ctx, imagePath)
		require.NoError(t, err)
		require.Equal(t, imagePath, actual)

		dockerManifestBytes := readTarFile(t, imagePath, "manifest.json")
		var dockerManifest []struct {
			Config string
		}
		require.NoError(t, json.Unmarshal(dockerManifestBytes, &dockerManifest))
		require.Len(t, dockerManifest, 1)

		configBytes := readTarFile(t, imagePath, dockerManifest[0].Config)
		var img ocispecs.Image
		require.NoError(t, json.Unmarshal(configBytes, &img))
		require.Contains(t, img.Config.Env, "PERSIST=persist")
		require.NotContains(t, img.Config.Env, "VOL=volatile")
	})

	t.Run("expand rejects volatile vars", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithVolatileVariable("RUN_ID", "123").
			WithExec([]string{"sh", "-c", `test "${RUN_ID}" = "123"`}, sdkcore.ContainerWithExecOpts{Expand: true}).
			Sync(ctx)

		requireErrOut(t, err, `expand cannot be used with volatile env variable "RUN_ID"`)
	})

	t.Run("with env variable expand rejects volatile vars", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithVolatileVariable("RUN_ID", "123").
			WithEnvVariable("COPY", "$RUN_ID", sdkcore.ContainerWithEnvVariableOpts{Expand: true}).
			Sync(ctx)

		requireErrOut(t, err, `expand cannot be used with volatile env variable "RUN_ID"`)
	})
}

// A new value of a label runs no command again: not the command after the
// label, not the one after that, and not one on another container that a file of
// the result was copied into. The container still has the new value.
func (ContainerSuite) TestExecRunsBelowImageMetadata(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	// Each command's output is random, so two sessions share one only if the
	// command ran once.
	random := func(path string) []string {
		return []string{"sh", "-c", "head -c 16 /dev/urandom | od -An -tx1 > " + path}
	}
	type outputs struct{ First, Second, Third, Label, ImageLabel, Mounts string }
	build := func(label string) (out outputs) {
		q := sdkcore.NewQuery(connect(ctx, t))
		// Mounts are made again under the commands: of files, and of a cache
		// volume with the volume's own owner and with an owner that has to be
		// looked up.
		owned := q.CacheVolume("owned-"+seed, sdkcore.CacheVolumeOpts{
			Owner:   "1000:1000",
			Sharing: sdkcore.CacheSharingModePrivate,
		})
		input := q.Directory().WithNewFile("f", seed).File("f")
		ctr := q.Container().From(alpineImage).
			WithEnvVariable("SEED", seed).
			WithLabel("build", label).
			// A write of files between the label and the command runs below the
			// label too.
			WithNewFile("/input", seed).
			WithFiles("/inputs", []*sdkcore.File{input}).
			WithMountedFiles("/mounted", []*sdkcore.File{input}).
			WithMountedCache("/owned", owned).
			WithMountedCache("/named", q.CacheVolume("named-"+seed), sdkcore.ContainerWithMountedCacheOpts{Owner: "nobody"}).
			WithExec(random("/first")).
			WithExec(random("/second"))
		other := q.Container().From(alpineImage).
			WithFile("/second", ctr.File("/second")).
			WithExec(random("/third"))
		var err error
		out.First, err = ctr.File("/first").Contents(ctx)
		require.NoError(t, err)
		out.Second, err = other.File("/second").Contents(ctx)
		require.NoError(t, err)
		out.Third, err = other.File("/third").Contents(ctx)
		require.NoError(t, err)
		out.Label, err = ctr.Label(ctx, "build")
		require.NoError(t, err)
		out.Mounts, err = ctr.WithExec([]string{"sh", "-c", "stat -c %u /owned /named && cat /mounted/f"}).Stdout(ctx)
		require.NoError(t, err)
		// The image that is made of the result has the label too.
		out.ImageLabel, err = q.Container().Import(ctr.AsTarball()).Label(ctx, "build")
		require.NoError(t, err)
		return out
	}

	first := build("1")
	require.Equal(t, "1", first.Label)
	require.Equal(t, "1", first.ImageLabel)
	require.Equal(t, "1000\n65534\n"+seed, first.Mounts)
	second := build("2")
	first.Label, first.ImageLabel = "2", "2"
	require.Equal(t, first, second)
}

// The entrypoint and the shell are image metadata too, except to a command that
// is made of them. Such a command finds what it reads behind the metadata that
// an earlier command's result took from the caller's container, so it also runs
// once for every value of a label, and again for another entrypoint.
func (ContainerSuite) TestExecReadsCommandBelowImageMetadata(ctx context.Context, t *testctx.T) {
	seed := rand.Text()
	random := "head -c 16 /dev/urandom | od -An -tx1"
	type outputs struct {
		Own, Entrypoint, Script, Label string
		Set                            []string
	}
	build := func(label string, entrypoint ...string) (out outputs) {
		ctr := sdkcore.NewQuery(connect(ctx, t)).Container().From(alpineImage).
			WithEnvVariable("SEED", seed).
			WithEntrypoint(entrypoint).
			WithShell([]string{"sh", "-c"}).
			WithLabel("build", label).
			WithExec([]string{"sh", "-c", random + " > /own"}).
			WithExec([]string{random + " > /entrypoint"}, sdkcore.ContainerWithExecOpts{UseEntrypoint: true}).
			WithRun(random + " > /script")
		var err error
		out.Own, err = ctr.File("/own").Contents(ctx)
		require.NoError(t, err)
		out.Entrypoint, err = ctr.File("/entrypoint").Contents(ctx)
		require.NoError(t, err)
		out.Script, err = ctr.File("/script").Contents(ctx)
		require.NoError(t, err)
		out.Label, err = ctr.Label(ctx, "build")
		require.NoError(t, err)
		out.Set, err = ctr.Entrypoint(ctx)
		require.NoError(t, err)
		return out
	}

	first := build("1", "sh", "-c")
	require.Equal(t, "1", first.Label)
	require.Equal(t, []string{"sh", "-c"}, first.Set)
	relabeled := build("2", "sh", "-c")
	first.Label = "2"
	require.Equal(t, first, relabeled)
	other := build("2", "sh", "-e", "-c")
	require.Equal(t, []string{"sh", "-e", "-c"}, other.Set)
	require.Equal(t, first.Own, other.Own, "the command with its own args doesn't read the entrypoint")
	require.NotEqual(t, first.Entrypoint, other.Entrypoint)
}

// A command that runs below image metadata shows in the trace as the call that
// the session made: as cached where the command did not run, with the digest of
// the run that it stands for, with the command's memory readings, and with the
// output and the error of a command that fails. The command also shows there in
// a session that a cache hit answers, where it first runs for a call after it.
func (ContainerSuite) TestExecBelowImageMetadataTrace(ctx context.Context, t *testctx.T) {
	base := func(c *dagger.Client, seed, label string) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("SEED", seed).
			WithLabel("build", label)
	}

	t.Run("cached", func(ctx context.Context, t *testctx.T) {
		seed := rand.Text()
		run := func(label string, configs ...engineconn.Config) (exec, script *tracepb.Span) {
			c, sink := connectWithTrace(ctx, t, configs...)
			_, err := base(c, seed, label).WithExec([]string{"true"}).Sync(ctx)
			require.NoError(t, err)
			_, err = base(c, seed, label).WithRun("echo script").Sync(ctx)
			require.NoError(t, err)
			require.NoError(t, c.Close())
			// The script's own withExec comes after the session's.
			execs, scripts := sink.shownSpans("Container.withExec"), sink.shownSpans("Container.withRun")
			require.NotEmpty(t, execs)
			require.Len(t, scripts, 1)
			return execs[0], scripts[0]
		}
		cached := func(span *tracepb.Span) bool {
			return spanAttr(span, telemetry.CachedAttr).GetBoolValue()
		}
		digest := func(span *tracepb.Span) string {
			return spanAttr(span, telemetryattrs.DagContentPreferredDigestAttr).GetStringValue()
		}

		readings, peakMemoryCalls := receivePeakMemory(t)
		first, script := run("1", readings)
		require.False(t, cached(first))
		require.False(t, cached(script))
		require.NotEmpty(t, digest(first))
		// The readings of the command that ran name the session's call.
		require.Contains(t, peakMemoryCalls(), spanAttr(first, telemetry.DagDigestAttr).GetStringValue())
		// A new value of the label, then the same one again.
		for _, label := range []string{"2", "2"} {
			again, script := run(label)
			require.True(t, cached(again))
			require.True(t, cached(script))
			require.Equal(t, digest(first), digest(again))
		}
	})

	// The output is not in the command's args.
	fail := []string{"sh", "-c", `printf 'ran-%s\n' "$SEED" >&2; exit 3`}
	// The failing command is that of the oldest of the session's calls of the
	// given name.
	requireShownUnderIt := func(t *testctx.T, sink *agentTraceSink, name, seed string, failure error) {
		calls := sink.shownSpans(name)
		require.NotEmpty(t, calls)
		span := hex.EncodeToString(calls[0].SpanId)
		require.ErrorContains(t, failure, span)
		// The error's path names no call that the session didn't make.
		var pathErr *gqlerror.Error
		require.ErrorAs(t, failure, &pathErr)
		require.NotEmpty(t, pathErr.Path)
		require.NotContains(t, pathErr.Path.String(), "__")
		under := sink.spansWithLog("ran-" + seed)
		require.NotEmpty(t, under)
		for _, id := range under {
			require.Equal(t, span, id)
		}
	}

	t.Run("failed command", func(ctx context.Context, t *testctx.T) {
		seed := rand.Text()
		c, sink := connectWithTrace(ctx, t)
		_, failure := base(c, seed, "1").WithExec(fail).Sync(ctx)
		require.Error(t, failure)
		require.NoError(t, c.Close())
		requireShownUnderIt(t, sink, "Container.withExec", seed, failure)
	})

	t.Run("failed command that another session left pending", func(ctx context.Context, t *testctx.T) {
		seed := rand.Text()
		// This session reads the label alone, which runs no command, and stays.
		_, err := base(connect(ctx, t), seed, "1").WithExec(fail).Label(ctx, "build")
		require.NoError(t, err)

		c, sink := connectWithTrace(ctx, t)
		_, failure := base(c, seed, "1").WithExec(fail).WithExec([]string{"true"}).Sync(ctx)
		require.Error(t, failure)
		require.NoError(t, c.Close())
		requireShownUnderIt(t, sink, "Container.withExec", seed, failure)
	})

	// A script's command is run below two calls made to run below: withRun and
	// its withExec. The shell stays under the first and not under the second.
	t.Run("failed script that another session left pending", func(ctx context.Context, t *testctx.T) {
		seed := rand.Text()
		script := func(c *dagger.Client) *sdkcore.Container {
			return sdkcore.NewQuery(c).Container().From(alpineImage).
				WithEnvVariable("SEED", seed).
				WithShell([]string{"sh"}).
				WithLabel("build", "1").
				WithRun(`printf 'ran-%s\n' "$SEED" >&2; exit 3`)
		}
		_, err := script(connect(ctx, t)).Label(ctx, "build")
		require.NoError(t, err)

		c, sink := connectWithTrace(ctx, t)
		_, failure := script(c).WithExec([]string{"true"}).Sync(ctx)
		require.Error(t, failure)
		require.NoError(t, c.Close())
		requireShownUnderIt(t, sink, "Container.withRun", seed, failure)
	})
}

// receivePeakMemory serves the metrics that a session with the returned config
// forwards, and returns the calls that its readings of peak memory name.
func receivePeakMemory(t *testctx.T) (engineconn.Config, func() []string) {
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var export colmetricspb.ExportMetricsServiceRequest
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = proto.Unmarshal(body, &export)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range export.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != telemetry.MemoryPeakBytes {
						continue
					}
					for _, point := range metric.GetGauge().GetDataPoints() {
						for _, attr := range point.Attributes {
							if attr.Key == telemetry.DagDigestAttr {
								calls = append(calls, attr.Value.GetStringValue())
							}
						}
					}
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	config := engineconn.Config{ExtraEnv: []string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=" + server.URL + "/v1/metrics"}}
	return config, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// shownSpans returns the spans of the given name that the session shows, as they
// ended, oldest first.
func (sink *agentTraceSink) shownSpans(name string) []*tracepb.Span {
	batches, _ := sink.capture()
	ended := map[string]*tracepb.Span{}
	for _, batch := range batches {
		for _, resource := range batch.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					if span.Name == name && span.EndTimeUnixNano >= span.StartTimeUnixNano &&
						!spanAttr(span, telemetry.UIInternalAttr).GetBoolValue() &&
						!spanAttr(span, telemetry.UIPassthroughAttr).GetBoolValue() {
						ended[string(span.SpanId)] = span
					}
				}
			}
		}
	}
	return slices.SortedFunc(maps.Values(ended), func(a, b *tracepb.Span) int {
		return cmp.Compare(a.StartTimeUnixNano, b.StartTimeUnixNano)
	})
}

// spansWithLog returns the IDs of the spans that the session's log records
// holding text were written under.
func (sink *agentTraceSink) spansWithLog(text string) (ids []string) {
	_, batches := sink.capture()
	for _, batch := range batches {
		for _, resource := range batch.ResourceLogs {
			for _, scope := range resource.ScopeLogs {
				for _, record := range scope.LogRecords {
					if strings.Contains(record.GetBody().GetStringValue(), text) {
						ids = append(ids, hex.EncodeToString(record.SpanId))
					}
				}
			}
		}
	}
	return ids
}

func spanAttr(span *tracepb.Span, key string) *commonpb.AnyValue {
	for _, attr := range span.Attributes {
		if attr.Key == key {
			return attr.Value
		}
	}
	return nil
}

func (ContainerSuite) TestLabel(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("container with new label", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().From(alpineImage).WithLabel("FOO", "BAR").Label(ctx, "FOO")

		require.NoError(t, err)
		require.Contains(t, label, "BAR")
	})

	// implementing this test as GraphQL query until
	// https://github.com/dagger/dagger/issues/4398 gets resolved
	t.Run("container labels", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					Labels []schema.Label
				}
			}
		}](c, t,
			`{
				container {
				  from(address: "nginx") {
					labels {
					  name
					  value
					}
				  }
				}
			  }`, nil)
		require.NoError(t, err)
		require.Equal(t, []schema.Label{
			{Name: "maintainer", Value: "NGINX Docker Maintainers <docker-maint@nginx.com>"},
		}, res.Container.From.Labels)
	})

	t.Run("container without label", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().From("nginx").WithoutLabel("maintainer").Label(ctx, "maintainer")

		require.NoError(t, err)
		require.Empty(t, label)
	})

	t.Run("container replace label", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().From("nginx").WithLabel("maintainer", "bar").Label(ctx, "maintainer")

		require.NoError(t, err)
		require.Contains(t, label, "bar")
	})

	t.Run("container with new label - nil panics", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().WithLabel("FOO", "BAR").Label(ctx, "FOO")

		require.NoError(t, err)
		require.Contains(t, label, "BAR")
	})

	t.Run("container label - nil panics", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().Label(ctx, "FOO")

		require.NoError(t, err)
		require.Empty(t, label)
	})

	t.Run("container without label - nil panics", func(ctx context.Context, t *testctx.T) {
		label, err := sdkcore.NewQuery(c).Container().WithoutLabel("maintainer").Label(ctx, "maintainer")

		require.NoError(t, err)
		require.Empty(t, label)
	})

	// implementing this test as GraphQL query until
	// https://github.com/dagger/dagger/issues/4398 gets resolved
	t.Run("container labels - nil panics", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					Labels []schema.Label
				}
			}
		}](c, t,
			`{
				container {
				  labels {
					name
					value
				  }
				}
			  }`, nil)
		require.NoError(t, err)
		require.Empty(t, res.Container.From.Labels)
	})
}

func (ContainerSuite) TestWorkdir(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				Workdir  string
				WithExec struct {
					Stdout string
				}
			}
		}
	}](t,
		`{
			container {
			  from(address: "golang:1.18.2-alpine") {
				workdir
				withExec(args: ["pwd"]) {
				  stdout
				}
			  }
			}
		  }`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.Workdir, "/go")
	require.Equal(t, res.Container.From.WithExec.Stdout, "/go\n")
}

func (ContainerSuite) TestWithWorkdir(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			From struct {
				WithWorkdir struct {
					Workdir  string
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](t,
		`{
			container {
				from(address: "golang:1.18.2-alpine") {
					withWorkdir(path: "/usr") {
						workdir
						withExec(args: ["pwd"]) {
							stdout
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.From.WithWorkdir.Workdir, "/usr")
	require.Equal(t, res.Container.From.WithWorkdir.WithExec.Stdout, "/usr\n")
}

func (ContainerSuite) TestWithMountedDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					ID string
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.WithNewFile.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout string

						WithExec struct {
							Stdout string
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt", source: $id) {
						withExec(args: ["cat", "/mnt/some-file"]) {
							stdout

							withExec(args: ["cat", "/mnt/some-dir/sub-file"]) {
								stdout
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)
	require.Equal(t, "some-content", execRes.Container.From.WithMountedDirectory.WithExec.Stdout)
	require.Equal(t, "sub-content", execRes.Container.From.WithMountedDirectory.WithExec.WithExec.Stdout)
}

func (ContainerSuite) TestWithMountedDirectoryReadOnly(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				ID string
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					id
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout   string
						WithExec struct {
							Stdout string
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt", source: $id, readOnly: true) {
						withExec(args: ["cat", "/mnt/some-file"]) {
							stdout
							withExec(args: ["sh", "-lc", "if touch /mnt/should-fail 2>/dev/null; then echo writable; else echo readonly; fi"]) {
								stdout
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)
	require.Equal(t, "some-content", execRes.Container.From.WithMountedDirectory.WithExec.Stdout)
	require.Equal(t, "readonly\n", execRes.Container.From.WithMountedDirectory.WithExec.WithExec.Stdout)
}

func (ContainerSuite) TestWithMountedDirectorySourcePath(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					Directory struct {
						ID string
					}
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
						directory(path: "some-dir") {
							id
						}
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.WithNewFile.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						WithExec struct {
							Stdout string
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt", source: $id) {
						withExec(args: ["sh", "-c", "echo >> /mnt/sub-file; echo -n more-content >> /mnt/sub-file"]) {
							withExec(args: ["cat", "/mnt/sub-file"]) {
								stdout
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)
	require.Equal(t, "sub-content\nmore-content", execRes.Container.From.WithMountedDirectory.WithExec.WithExec.Stdout)
}

func (ContainerSuite) TestWithMountedDirectoryPropagation(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				ID core.DirectoryID
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					id
				}
			}
		}`, &testutil.QueryOptions{})
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout   string
						WithExec struct {
							WithExec struct {
								Stdout               string
								WithMountedDirectory struct {
									WithExec struct {
										Stdout   string
										WithExec struct {
											Stdout string
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt", source: $id) {
						withExec(args: ["cat", "/mnt/some-file"]) {
							# original content
							stdout
							withExec(args: ["sh", "-c", "echo >> /mnt/some-file; echo -n more-content >> /mnt/some-file"]) {
								withExec(args: ["cat", "/mnt/some-file"]) {
									# modified content should propagate
									stdout
									withMountedDirectory(path: "/mnt", source: $id) {
										withExec(args: ["cat", "/mnt/some-file"]) {
											# should be back to the original content
											stdout

											withExec(args: ["cat", "/mnt/some-file"]) {
												# original content override should propagate
												stdout
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{
			Variables: map[string]any{
				"id": id,
			},
		})
	require.NoError(t, err)

	require.Equal(t,
		"some-content",
		execRes.Container.From.WithMountedDirectory.WithExec.Stdout)

	require.Equal(t,
		"some-content\nmore-content",
		execRes.Container.From.WithMountedDirectory.WithExec.WithExec.WithExec.Stdout)

	require.Equal(t,
		"some-content",
		execRes.Container.From.WithMountedDirectory.WithExec.WithExec.WithExec.WithMountedDirectory.WithExec.Stdout)

	require.Equal(t,
		"some-content",
		execRes.Container.From.WithMountedDirectory.WithExec.WithExec.WithExec.WithMountedDirectory.WithExec.WithExec.Stdout)
}

func (ContainerSuite) TestWithMountedFileReadOnly(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	file := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "some-content").File("some-file")
	write := []string{"sh", "-c", "if echo more >> /mnt/some-file 2>/dev/null; then echo writable; else echo readonly; fi; cat /mnt/some-file"}

	t.Run("read-only", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile("/mnt/some-file", file, sdkcore.ContainerWithMountedFileOpts{ReadOnly: true}).
			WithExec(write).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "readonly\nsome-content", out)
	})

	t.Run("writable by default", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile("/mnt/some-file", file).
			WithExec(write).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "writable\nsome-contentmore\n", out)
	})

	t.Run("source unchanged", func(ctx context.Context, t *testctx.T) {
		contents, err := file.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "some-content", contents)
	})
}

func (ContainerSuite) TestWithMountedReadOnlyFromExecOutput(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"sh", "-c", "mkdir -p /out/sub && echo dir-content > /out/sub/f && echo file-content > /out/g"})
	dir := out.Directory("/out/sub")
	file := out.File("/out/g")
	check := []string{"sh", "-c", "cat /d/f /g; if touch /d/x 2>/dev/null; then echo writable; else echo readonly; fi"}

	reader := func(n string) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEnvVariable("N", n).
			WithMountedDirectory("/d", dir, sdkcore.ContainerWithMountedDirectoryOpts{ReadOnly: true}).
			WithMountedFile("/g", file, sdkcore.ContainerWithMountedFileOpts{ReadOnly: true}).
			WithExec(check)
	}

	// Readers of the same snapshot at once, and after them.
	var eg errgroup.Group
	for _, n := range []string{"1", "2", "3"} {
		eg.Go(func() error {
			got, err := reader(n).Stdout(ctx)
			if err != nil {
				return err
			}
			if got != "dir-content\nfile-content\nreadonly\n" {
				return fmt.Errorf("reader %s: %q", n, got)
			}
			return nil
		})
	}
	require.NoError(t, eg.Wait())
	got, err := reader("4").Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dir-content\nfile-content\nreadonly\n", got)

	contents, err := dir.File("f").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "dir-content\n", contents)
}

func (ContainerSuite) TestWithMountedFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("a/one.txt", "one").
		WithNewFile("b/two.txt", "two").
		WithNewFile("c/one.txt", "another one")
	one, two := dir.File("a/one.txt"), dir.File("b/two.txt")
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage)

	t.Run("each file under its name", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one, two}).
			WithExec([]string{"sh", "-c", "ls -A /mnt/files; cat /mnt/files/one.txt /mnt/files/two.txt"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "one.txt\ntwo.txt\nonetwo", out)
	})

	t.Run("read-only", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one}).
			WithExec([]string{"sh", "-c", `
				if echo more >> /mnt/files/one.txt 2>/dev/null; then echo wrote-file; fi
				if touch /mnt/files/new 2>/dev/null; then echo created-file; fi
				if rm /mnt/files/one.txt 2>/dev/null; then echo removed-file; fi
				cat /mnt/files/one.txt`}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "one", out)

		contents, err := one.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "one", contents)
	})

	t.Run("files of a layered snapshot, read again", func(ctx context.Context, t *testctx.T) {
		// One file changed in the snapshot's topmost layer, shadowing its old
		// contents below, and one only in a layer below. The second read of each
		// finds its layer already known.
		layered := ctr.
			WithExec([]string{"sh", "-c", "mkdir /out; echo old > /out/changed; echo kept > /out/kept; chmod 640 /out/changed /out/kept"}).
			WithExec([]string{"sh", "-c", "echo new > /out/changed; chmod 640 /out/changed"})
		files := []*sdkcore.File{layered.File("/out/changed"), layered.File("/out/kept")}
		mounted := ctr.WithMountedFiles("/mnt/files", files)
		for _, read := range []string{"first", "second"} {
			out, err := mounted.
				WithExec([]string{"sh", "-c", "echo " + read + "; cat /mnt/files/changed /mnt/files/kept; stat -c %a /mnt/files/changed /mnt/files/kept"}).
				Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, read+"\nnew\nkept\n640\n640\n", out)
		}
	})

	t.Run("empty list", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{}).
			WithExec([]string{"sh", "-c", "test -d /mnt/files && ls -A /mnt/files"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Empty(t, out)
	})

	t.Run("root is an error", func(ctx context.Context, t *testctx.T) {
		for _, root := range []string{"/", "/work/.."} {
			_, err := ctr.WithMountedFiles(root, []*sdkcore.File{one}).Sync(ctx)
			requireErrOut(t, err, "cannot mount files at the container's root")
		}
	})

	t.Run("duplicate names are an error", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one, dir.File("c/one.txt")}).Sync(ctx)
		requireErrOut(t, err, `have the same name "one.txt"`)
	})

	t.Run("missing file is an error", func(ctx context.Context, t *testctx.T) {
		_, err := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one, dir.File("no-such-file")}).
			WithExec([]string{"true"}).
			Sync(ctx)
		requireErrOut(t, err, "no-such-file")
	})

	t.Run("paths can't be read back", func(ctx context.Context, t *testctx.T) {
		mounted := ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one})
		_, err := mounted.Directory("/mnt/files").Entries(ctx)
		requireErrOut(t, err, "cannot retrieve path from a files mount")
		_, err = mounted.File("/mnt/files/one.txt").Contents(ctx)
		requireErrOut(t, err, "cannot retrieve path from a files mount")
	})

	t.Run("exec is cached", func(ctx context.Context, t *testctx.T) {
		run := func() (string, error) {
			return ctr.WithMountedFiles("/mnt/files", []*sdkcore.File{one, two}).
				WithExec([]string{"sh", "-c", "head -c 16 /dev/urandom | od -An -tx1"}).
				Stdout(ctx)
		}
		first, err := run()
		require.NoError(t, err)
		second, err := run()
		require.NoError(t, err)
		require.Equal(t, first, second)
	})
}

func (ContainerSuite) TestWithMountedFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				File struct {
					ID core.FileID
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
					file(path: "some-dir/sub-file") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.File.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedFile struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedFile(path: "/mnt/file", source: $id) {
						withExec(args: ["cat", "/mnt/file"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)
	require.Equal(t, "sub-content", execRes.Container.From.WithMountedFile.WithExec.Stdout)
}

func (ContainerSuite) TestWithMountedCache(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	cache := sdkcore.NewQuery(c).CacheVolume(t.Name())

	saveCache := preventCacheMountPrune(c, t, cache)

	rand1 := rand.Text()
	out1, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		With(saveCache).
		WithEnvVariable("RAND", rand1).
		WithMountedCache("/mnt/cache", cache).
		WithExec([]string{"sh", "-c", "echo $RAND >> /mnt/cache/sub-file; cat /mnt/cache/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, rand1+"\n", out1)

	rand2 := rand.Text()
	out2, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		With(saveCache).
		WithEnvVariable("RAND", rand2).
		WithMountedCache("/mnt/cache", cache).
		WithExec([]string{"sh", "-c", "echo $RAND >> /mnt/cache/sub-file; cat /mnt/cache/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, rand1+"\n"+rand2+"\n", out2)
}

func (ContainerSuite) TestWithMountedCacheFromDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	cache := sdkcore.NewQuery(c).CacheVolume(t.Name())

	srcDir := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-dir/sub-file", "initial-content\n").
		Directory("some-dir")

	saveCache := preventCacheMountPrune(c, t, cache, sdkcore.ContainerWithMountedCacheOpts{Source: srcDir})

	rand1 := rand.Text()
	out1, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		With(saveCache).
		WithEnvVariable("RAND", rand1).
		WithMountedCache("/mnt/cache", cache, sdkcore.ContainerWithMountedCacheOpts{
			Source: srcDir,
		}).
		WithExec([]string{"sh", "-c", "echo $RAND >> /mnt/cache/sub-file; cat /mnt/cache/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "initial-content\n"+rand1+"\n", out1)

	rand2 := rand.Text()
	out2, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		With(saveCache).
		WithEnvVariable("RAND", rand2).
		WithMountedCache("/mnt/cache", cache, sdkcore.ContainerWithMountedCacheOpts{
			Source: srcDir,
		}).
		WithExec([]string{"sh", "-c", "echo $RAND >> /mnt/cache/sub-file; cat /mnt/cache/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "initial-content\n"+rand1+"\n"+rand2+"\n", out2)
}

func (ContainerSuite) TestWithMountedTemp(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	output := func(opts []sdkcore.ContainerWithMountedTempOpts) (string, error) {
		o, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedTemp("/mnt/tmp", opts...).
			WithExec([]string{"grep", "/mnt/tmp", "/proc/mounts"}).
			Stdout(ctx)

		return o, err
	}

	t.Run("default", func(ctx context.Context, t *testctx.T) {
		output, err := output([]sdkcore.ContainerWithMountedTempOpts{})

		require.NoError(t, err)
		require.Contains(t, output, "tmpfs /mnt/tmp tmpfs")
		require.NotContains(t, output, "size")
	})

	t.Run("sized", func(ctx context.Context, t *testctx.T) {
		output, err := output([]sdkcore.ContainerWithMountedTempOpts{
			{Size: 4000},
		})

		require.NoError(t, err)
		require.Contains(t, output, "size=4k")
	})

	t.Run("on disk", func(ctx context.Context, t *testctx.T) {
		output, err := output([]sdkcore.ContainerWithMountedTempOpts{
			{Disk: true},
		})

		require.NoError(t, err)
		require.Contains(t, output, " /mnt/tmp ")
		require.NotContains(t, output, "tmpfs")
	})

	t.Run("on disk, empty for each process", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedTemp("/mnt/tmp", sdkcore.ContainerWithMountedTempOpts{Disk: true})

		first, err := ctr.
			WithExec([]string{"sh", "-c", "ls -A /mnt/tmp; stat -c %A /mnt/tmp; echo first > /mnt/tmp/file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "drwxrwxrwt\n", first)

		second, err := ctr.
			WithExec([]string{"sh", "-c", "echo first > /mnt/tmp/file"}).
			WithExec([]string{"ls", "-A", "/mnt/tmp"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Empty(t, second)
	})

	t.Run("on disk, with a size", func(ctx context.Context, t *testctx.T) {
		_, err := output([]sdkcore.ContainerWithMountedTempOpts{
			{Disk: true, Size: 4000},
		})
		requireErrOut(t, err, "size applies only to a temporary directory in memory")
	})
}

func (ContainerSuite) TestWithDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		WithNewFile("some-dir/sub-file", "sub-content").
		Directory("some-dir")

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithDirectory("with-dir", dir)

	contents, err := ctr.WithExec([]string{"cat", "with-dir/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "sub-content", contents)

	contents, err = ctr.WithExec([]string{"cat", "/workdir/with-dir/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "sub-content", contents)

	// Test with a mount
	mount := sdkcore.NewQuery(c).Directory().
		WithNewFile("mounted-file", "mounted-content")

	ctr = sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithMountedDirectory("mnt/mount", mount).
		WithDirectory("mnt/mount/dst/with-dir", dir)
	contents, err = ctr.WithExec([]string{"cat", "mnt/mount/mounted-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "mounted-content", contents)

	contents, err = ctr.WithExec([]string{"cat", "mnt/mount/dst/with-dir/sub-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "sub-content", contents)

	// Test with a relative mount
	mnt := sdkcore.NewQuery(c).Directory().WithNewDirectory("/a/b/c")
	ctr = sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/mnt", mnt)
	dir = sdkcore.NewQuery(c).Directory().
		WithNewDirectory("/foo").
		WithNewFile("/foo/some-file", "some-content")
	ctr = ctr.WithDirectory("/mnt/a/b/foo", dir)
	contents, err = ctr.WithExec([]string{"cat", "/mnt/a/b/foo/foo/some-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)

	t.Run("chains preserve layered semantics", func(ctx context.Context, t *testctx.T) {
		srcA := sdkcore.NewQuery(c).Directory().
			WithNewFile("a.txt", "a").
			WithNewFile("conflict.txt", "a").
			WithNewFile("skip.txt", "skip")
		srcB := sdkcore.NewQuery(c).Directory().
			WithNewFile("b.txt", "b")
		srcC := sdkcore.NewQuery(c).Directory().
			WithNewFile("c.txt", "c").
			WithNewFile("conflict.txt", "c")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/work", srcA, sdkcore.ContainerWithDirectoryOpts{Exclude: []string{"skip.txt"}}).
			WithDirectory("/work/nested", srcB).
			WithDirectory("/work", srcC)

		out, err := ctr.WithExec([]string{"sh", "-lc", "cat /work/a.txt /work/nested/b.txt /work/c.txt /work/conflict.txt"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "abcc", out)

		_, err = ctr.WithExec([]string{"cat", "/work/skip.txt"}).Sync(ctx)
		require.Error(t, err)
	})

	t.Run("chains into mounted directory", func(ctx context.Context, t *testctx.T) {
		mount := sdkcore.NewQuery(c).Directory().
			WithNewFile("base.txt", "base")
		srcA := sdkcore.NewQuery(c).Directory().
			WithNewFile("a.txt", "a")
		srcB := sdkcore.NewQuery(c).Directory().
			WithNewFile("b.txt", "b")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/mnt", mount).
			WithDirectory("/mnt/a", srcA).
			WithDirectory("/mnt/b", srcB)

		out, err := ctr.WithExec([]string{"sh", "-lc", "cat /mnt/base.txt /mnt/a/a.txt /mnt/b/b.txt"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "baseab", out)
	})
}

func (ContainerSuite) TestWithFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	file := sdkcore.NewQuery(c).Directory().
		WithNewFile("some-file", "some-content").
		File("some-file")

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithFile("target-file", file)

	contents, err := ctr.WithExec([]string{"cat", "target-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)

	contents, err = ctr.WithExec([]string{"cat", "/workdir/target-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)
}

func (ContainerSuite) TestWithoutPath(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithNewFile("moo", "").
		WithNewFile("foo", "").
		WithNewFile("bar/man", "").
		WithNewFile("bat/man", "").
		WithNewFile("/ual", "")

	t.Run("no error if not exists", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFile("not-exists").
			WithExec([]string{"ls", "-1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\nbat\nfoo\nmoo\n", out)
	})

	t.Run("files, with pattern", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFile("*oo").
			WithExec([]string{"ls", "-1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\nbat\n", out)
	})

	t.Run("directory", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutDirectory("bar").
			WithExec([]string{"ls", "-1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bat\nfoo\nmoo\n", out)
	})

	t.Run("current dir", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutDirectory("").
			WithExec([]string{"find", "/workdir"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/workdir\n", out)
	})

	t.Run("absolute", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFile("/ual").
			WithExec([]string{"ls", "-1", "/"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workdir")
		require.NotContains(t, out, "ual")
	})
}

func (ContainerSuite) TestWithoutPaths(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithNewFile("xyz", "").
		WithNewFile("moo", "").
		WithNewFile("foo", "").
		WithNewFile("bar/man", "").
		WithNewFile("bat/man", "").
		WithNewFile("/ual", "")

	t.Run("no error if not exists", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFiles([]string{"xyz", "not-exists"}).
			WithExec([]string{"ls", "-1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\nbat\nfoo\nmoo\n", out)
	})

	t.Run("files, with pattern", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFiles([]string{"xyz", "*oo"}).
			WithExec([]string{"ls", "-1"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\nbat\n", out)
	})

	t.Run("absolute", func(ctx context.Context, t *testctx.T) {
		out, err := ctr.
			WithoutFiles([]string{"xyz", "/ual"}).
			WithExec([]string{"ls", "-1", "/"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "workdir")
		require.NotContains(t, out, "ual")
	})
}

func (ContainerSuite) TestWithFiles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	file1 := sdkcore.NewQuery(c).Directory().
		WithNewFile("first-file", "file1 content").
		File("first-file")
	file2 := sdkcore.NewQuery(c).Directory().
		WithNewFile("second-file", "file2 content").
		File("second-file")
	files := []*sdkcore.File{file1, file2}

	check := func(ctx context.Context, t *testctx.T, ctr *sdkcore.Container) {
		contents, err := ctr.WithExec([]string{"cat", "/myfiles/first-file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "file1 content", contents)

		contents, err = ctr.WithExec([]string{"cat", "/myfiles/second-file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "file2 content", contents)
	}

	t.Run("no trailing slash", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithFiles("myfiles", files)
		check(ctx, t, ctr)
	})

	t.Run("trailing slash", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithFiles("myfiles/", files)
		check(ctx, t, ctr)
	})

	t.Run("inherit owner", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"adduser", "-u", "1234", "-D", "auser"}).
			WithExec([]string{"addgroup", "-g", "4321", "agroup"}).
			WithUser("auser:agroup").
			WithFiles("/myfiles", files, sdkcore.ContainerWithFilesOpts{InheritOwner: true})

		out, err := ctr.
			WithUser("root").
			WithExec([]string{"stat", "-c", "%U %G", "/myfiles/first-file", "/myfiles/second-file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "auser agroup\nauser agroup\n", out)
	})
}

func (ContainerSuite) TestWithFilesAbsolute(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	file1 := sdkcore.NewQuery(c).Directory().
		WithNewFile("first-file", "file1 content").
		File("first-file")
	file2 := sdkcore.NewQuery(c).Directory().
		WithNewFile("second-file", "file2 content").
		File("second-file")
	files := []*sdkcore.File{file1, file2}

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/work").
		WithFiles("/opt/myfiles", files)

	contents, err := ctr.
		WithExec([]string{"cat", "/opt/myfiles/first-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "file1 content", contents)

	contents, err = ctr.
		WithExec([]string{"cat", "/opt/myfiles/second-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "file2 content", contents)
}

func (ContainerSuite) TestWithFilesNested(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Create a directory with a nested file
	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("/sub/file", "nested content").
		Directory("/sub")
	file := dir.File("file")

	// WithFile should place the file directly at the target path
	ctrWithFile := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithFile("/tmp", file)
	filesWithFile, err := ctrWithFile.Directory("/tmp").Glob(ctx, "**/*")
	require.NoError(t, err)
	require.Equal(t, []string{"file"}, filesWithFile)

	// WithFiles should place the file at its absolute path under the target
	ctrWithFiles := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithFiles("/tmp", []*sdkcore.File{file})
	filesWithFiles, err := ctrWithFiles.Directory("/tmp").Glob(ctx, "**/*")
	require.NoError(t, err)
	require.Equal(t, []string{"file"}, filesWithFiles)
}

func (ContainerSuite) TestWithNewFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/workdir").
		WithNewFile("some-file", "some-content")

	contents, err := ctr.WithExec([]string{"cat", "some-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)

	contents, err = ctr.WithExec([]string{"cat", "/workdir/some-file"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "some-content", contents)
}

func (ContainerSuite) TestMountsWithoutMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	scratchID, err := sdkcore.NewQuery(c).Directory().ID(ctx)
	require.NoError(t, err)

	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					ID string
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.WithNewFile.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithDirectory struct {
					WithMountedTemp struct {
						Mounts               []string
						WithMountedDirectory struct {
							Mounts   []string
							WithExec struct {
								Stdout       string
								WithoutMount struct {
									Mounts   []string
									WithExec struct {
										Stdout string
									}
								}
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!, $scratch: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withDirectory(path: "/mnt/dir", source: $scratch) {
						withMountedTemp(path: "/mnt/tmp") {
							mounts
							withMountedDirectory(path: "/mnt/dir", source: $id) {
								mounts
								withExec(args: ["ls", "/mnt/dir"]) {
									stdout
									withoutMount(path: "/mnt/dir") {
										mounts
										withExec(args: ["ls", "/mnt/dir"]) {
											stdout
										}
									}
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id":      id,
			"scratch": scratchID,
		}})
	require.NoError(t, err)
	require.Equal(t, []string{"/mnt/tmp"}, execRes.Container.From.WithDirectory.WithMountedTemp.Mounts)
	require.Equal(t, []string{"/mnt/tmp", "/mnt/dir"}, execRes.Container.From.WithDirectory.WithMountedTemp.WithMountedDirectory.Mounts)
	require.Equal(t, "some-dir\nsome-file\n", execRes.Container.From.WithDirectory.WithMountedTemp.WithMountedDirectory.WithExec.Stdout)
	require.Equal(t, "", execRes.Container.From.WithDirectory.WithMountedTemp.WithMountedDirectory.WithExec.WithoutMount.WithExec.Stdout)
	require.Equal(t, []string{"/mnt/tmp"}, execRes.Container.From.WithDirectory.WithMountedTemp.WithMountedDirectory.WithExec.WithoutMount.Mounts)
}

func (ContainerSuite) TestReplacedMounts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	lower := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "lower-content")

	upper := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "upper-content")

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/mnt/dir", lower)

	t.Run("initial content is lower", func(ctx context.Context, t *testctx.T) {
		mnts, err := ctr.Mounts(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"/mnt/dir"}, mnts)

		out, err := ctr.WithExec([]string{"cat", "/mnt/dir/some-file"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "lower-content", out)
	})

	replaced := ctr.WithMountedDirectory("/mnt/dir", upper)

	t.Run("mounts of same path are replaced", func(ctx context.Context, t *testctx.T) {
		mnts, err := replaced.Mounts(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"/mnt/dir"}, mnts)

		out, err := replaced.WithExec([]string{"cat", "/mnt/dir/some-file"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "upper-content", out)
	})

	t.Run("removing a replaced mount does not reveal previous mount", func(ctx context.Context, t *testctx.T) {
		removed := replaced.WithoutMount("/mnt/dir")
		mnts, err := removed.Mounts(ctx)
		require.NoError(t, err)
		require.Empty(t, mnts)
	})

	clobberedDir := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "clobbered-content")
	clobbered := replaced.WithMountedDirectory("/mnt", clobberedDir)

	t.Run("replacing parent of a mount clobbers child", func(ctx context.Context, t *testctx.T) {
		mnts, err := clobbered.Mounts(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"/mnt"}, mnts)

		out, err := clobbered.WithExec([]string{"cat", "/mnt/some-file"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "clobbered-content", out)
	})

	clobberedSubDir := sdkcore.NewQuery(c).Directory().WithNewFile("some-file", "clobbered-sub-content")
	clobberedSub := clobbered.WithMountedDirectory("/mnt/dir", clobberedSubDir)

	t.Run("restoring mount under clobbered mount", func(ctx context.Context, t *testctx.T) {
		mnts, err := clobberedSub.Mounts(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"/mnt", "/mnt/dir"}, mnts)

		out, err := clobberedSub.WithExec([]string{"cat", "/mnt/dir/some-file"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "clobbered-sub-content", out)
	})
}

func (ContainerSuite) TestDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					ID core.DirectoryID
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.WithNewFile.ID

	writeRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithMountedDirectory struct {
						WithExec struct {
							Directory struct {
								ID string
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withMountedDirectory(path: "/mnt/dir/overlap", source: $id) {
							withExec(args: ["sh", "-c", "echo hello >> /mnt/dir/overlap/another-file"]) {
								directory(path: "/mnt/dir/overlap") {
									id
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)

	writtenID := writeRes.Container.From.WithMountedDirectory.WithMountedDirectory.WithExec.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withExec(args: ["cat", "/mnt/dir/another-file"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": writtenID,
		}})
	require.NoError(t, err)

	require.Equal(t, "hello\n", execRes.Container.From.WithMountedDirectory.WithExec.Stdout)
}

func (ContainerSuite) TestDirectoryErrors(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				WithNewFile struct {
					ID core.DirectoryID
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					withNewFile(path: "some-dir/sub-file", contents: "sub-content") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.WithNewFile.ID

	_, err = testutil.QueryWithClient[any](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						directory(path: "/mnt/dir/some-file") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.Error(t, err)
	requireErrOut(t, err, "path /mnt/dir/some-file is a file, not a directory")

	_, err = testutil.QueryWithClient[any](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						directory(path: "/mnt/dir/bogus") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.Error(t, err)
	requireErrOut(t, err, "bogus: no such file or directory")

	_, err = testutil.QueryWithClient[any](c, t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					withMountedTemp(path: "/mnt/tmp") {
						directory(path: "/mnt/tmp/bogus") {
							sync
						}
					}
				}
			}
		}`, nil)
	require.Error(t, err)
	requireErrOut(t, err, "bogus: cannot retrieve path from tmpfs")

	cacheID := newCache(t)
	_, err = testutil.QueryWithClient[any](c, t,
		`query Test($cache: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedCache(path: "/mnt/cache", cache: $cache) {
						directory(path: "/mnt/cache/bogus") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"cache": cacheID,
		}})
	require.Error(t, err)
	requireErrOut(t, err, "bogus: cannot retrieve path from cache")
}

func (ContainerSuite) TestDirectorySourcePath(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				Directory struct {
					ID core.DirectoryID
				}
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-dir/sub-dir/sub-file", contents: "sub-content\n") {
					directory(path: "some-dir") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.Directory.ID

	writeRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Directory struct {
							ID core.DirectoryID
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withExec(args: ["sh", "-c", "echo more-content >> /mnt/dir/sub-dir/sub-file"]) {
							directory(path: "/mnt/dir/sub-dir") {
								id
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)

	writtenID := writeRes.Container.From.WithMountedDirectory.WithExec.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withExec(args: ["cat", "/mnt/dir/sub-file"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": writtenID,
		}})
	require.NoError(t, err)

	require.Equal(t, "sub-content\nmore-content\n", execRes.Container.From.WithMountedDirectory.WithExec.Stdout)
}

func (ContainerSuite) TestFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	id := newDirWithFile(t, "some-file", "some-content-")

	writeRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithMountedDirectory struct {
						WithExec struct {
							File struct {
								ID core.FileID
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withMountedDirectory(path: "/mnt/dir/overlap", source: $id) {
							withExec(args: ["sh", "-c", "echo -n appended >> /mnt/dir/overlap/some-file"]) {
								file(path: "/mnt/dir/overlap/some-file") {
									id
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)

	writtenID := writeRes.Container.From.WithMountedDirectory.WithMountedDirectory.WithExec.File.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedFile struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedFile(path: "/mnt/file", source: $id) {
						withExec(args: ["cat", "/mnt/file"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": writtenID,
		}})
	require.NoError(t, err)

	require.Equal(t, "some-content-appended", execRes.Container.From.WithMountedFile.WithExec.Stdout)
}

func (ContainerSuite) TestFileErrors(ctx context.Context, t *testctx.T) {
	id := newDirWithFile(t, "some-file", "some-content")

	t.Run("path not found", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[any](t,
			`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						file(path: "/mnt/dir/bogus") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
				"id": id,
			}})
		require.Error(t, err)
		requireErrOut(t, err, "bogus: no such file or directory")
	})

	t.Run("get directory as file", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[any](t,
			`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						file(path: "/mnt/dir") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
				"id": id,
			}})
		require.Error(t, err)
		requireErrOut(t, err, "path /mnt/dir is a directory, not a file")
	})

	t.Run("get path under tmpfs", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[any](t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withMountedTemp(path: "/mnt/tmp") {
						file(path: "/mnt/tmp/bogus") {
							sync
						}
					}
				}
			}
		}`, nil)
		require.Error(t, err)
		requireErrOut(t, err, "bogus: cannot retrieve path from tmpfs")
	})

	t.Run("get path under cache", func(ctx context.Context, t *testctx.T) {
		cacheID := newCache(t)
		_, err := testutil.Query[any](t,
			`query Test($cache: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedCache(path: "/mnt/cache", cache: $cache) {
						file(path: "/mnt/cache/bogus") {
							sync
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
				"cache": cacheID,
			}})
		require.Error(t, err)
		requireErrOut(t, err, "bogus: cannot retrieve path from cache")
	})

	t.Run("get secret mount contents", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[any](t,
			`query Test($secret: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedSecret(path: "/sekret", source: $secret) {
						file(path: "/sekret") {
							contents
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Secrets: map[string]string{
				"secret": "some-secret",
			}})
		require.Error(t, err)
		requireErrOut(t, err, "sekret: no such file or directory")
	})
}

func (ContainerSuite) TestFSDirectory(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dirRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				Directory struct {
					ID core.DirectoryID
				}
			}
		}
	}](c, t,
		`{
			container {
				from(address: "`+alpineImage+`") {
					directory(path: "/etc") {
						id
					}
				}
			}
		}`, nil)
	require.NoError(t, err)

	etcID := dirRes.Container.From.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/etc", source: $id) {
						withExec(args: ["cat", "/mnt/etc/alpine-release"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": etcID,
		}})
	require.NoError(t, err)

	releaseStr := execRes.Container.From.WithMountedDirectory.WithExec.Stdout
	require.Equal(t, distconsts.AlpineVersion, strings.TrimSpace(releaseStr))
}

func (ContainerSuite) TestRelativePaths(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			WithNewFile struct {
				ID core.DirectoryID
			}
		}
	}](c, t,
		`{
			directory {
				withNewFile(path: "some-file", contents: "some-content") {
					id
				}
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.WithNewFile.ID

	cacheID := newCache(t)
	writeRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithExec struct {
					WithWorkdir struct {
						WithWorkdir struct {
							Workdir              string
							WithMountedDirectory struct {
								WithMountedTemp struct {
									WithMountedCache struct {
										Mounts   []string
										WithExec struct {
											Directory struct {
												ID core.DirectoryID
											}
										}
										WithoutMount struct {
											Mounts []string
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!, $cache: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["mkdir", "-p", "/mnt/sub"]) {
						withWorkdir(path: "/mnt") {
							withWorkdir(path: "sub") {
								workdir
								withMountedDirectory(path: "dir", source: $id) {
									withMountedTemp(path: "tmp") {
										withMountedCache(path: "cache", cache: $cache) {
											mounts
											withExec(args: ["touch", "dir/another-file"]) {
												directory(path: "dir") {
													id
												}
											}
											withoutMount(path: "cache") {
												mounts
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id":    id,
			"cache": cacheID,
		}})
	require.NoError(t, err)

	require.Equal(t,
		[]string{"/mnt/sub/dir", "/mnt/sub/tmp", "/mnt/sub/cache"},
		writeRes.Container.From.WithExec.WithWorkdir.WithWorkdir.WithMountedDirectory.WithMountedTemp.WithMountedCache.Mounts)

	require.Equal(t,
		[]string{"/mnt/sub/dir", "/mnt/sub/tmp"},
		writeRes.Container.From.WithExec.WithWorkdir.WithWorkdir.WithMountedDirectory.WithMountedTemp.WithMountedCache.WithoutMount.Mounts)

	writtenID := writeRes.Container.From.WithExec.WithWorkdir.WithWorkdir.WithMountedDirectory.WithMountedTemp.WithMountedCache.WithExec.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						Stdout string
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "`+alpineImage+`") {
					withMountedDirectory(path: "/mnt/dir", source: $id) {
						withExec(args: ["ls", "/mnt/dir"]) {
							stdout
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": writtenID,
		}})
	require.NoError(t, err)

	require.Equal(t, "another-file\nsome-file\n", execRes.Container.From.WithMountedDirectory.WithExec.Stdout)
}

func (ContainerSuite) TestMultiFrom(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Ensure the bare second image is already cached. The later From must not
	// merge with it because the mounted directory is preserved across From.
	_, err := sdkcore.NewQuery(c).Container().From("golang:1.18.2-alpine").Sync(ctx)
	require.NoError(t, err)

	dirRes, err := testutil.QueryWithClient[struct {
		Directory struct {
			ID core.DirectoryID
		}
	}](c, t,
		`{
			directory {
				id
			}
		}`, nil)
	require.NoError(t, err)

	id := dirRes.Directory.ID

	execRes, err := testutil.QueryWithClient[struct {
		Container struct {
			From struct {
				WithMountedDirectory struct {
					WithExec struct {
						From struct {
							WithExec struct {
								WithExec struct {
									Stdout string
								}
							}
						}
					}
				}
			}
		}
	}](c, t,
		`query Test($id: ID!) {
			container {
				from(address: "node:18.10.0-alpine") {
					withMountedDirectory(path: "/mnt", source: $id) {
						withExec(args: ["sh", "-c", "node --version >> /mnt/versions"]) {
							from(address: "golang:1.18.2-alpine") {
								withExec(args: ["sh", "-c", "go version >> /mnt/versions"]) {
									withExec(args: ["cat", "/mnt/versions"]) {
										stdout
									}
								}
							}
						}
					}
				}
			}
		}`, &testutil.QueryOptions{Variables: map[string]any{
			"id": id,
		}})
	require.NoError(t, err)
	require.Contains(t, execRes.Container.From.WithMountedDirectory.WithExec.From.WithExec.WithExec.Stdout, "go version go1.18.2")
}

func (ContainerSuite) TestPublish(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	testRef := registryRef("container-publish")

	args := []string{"echo", "im-a-default-arg"}
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithDefaultArgs(args)
	pushedRef, err := ctr.Publish(ctx, testRef)
	require.NoError(t, err)
	require.NotEqual(t, testRef, pushedRef)
	require.Contains(t, pushedRef, "@sha256:")

	pulledCtr := sdkcore.NewQuery(c).Container().From(pushedRef)
	contents, err := pulledCtr.File("/etc/alpine-release").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, distconsts.AlpineVersion, strings.TrimSpace(contents))

	output, err := pulledCtr.WithExec(nil).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "im-a-default-arg\n", output)
}

func (ContainerSuite) TestPublishWithDirectoryPreservesLayers(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const expectedLayers = 10
	sources := []struct {
		path     string
		file     string
		contents string
	}{}
	for i := 1; i <= expectedLayers; i++ {
		name := fmt.Sprintf("layer-%02d", i)
		sources = append(sources, struct {
			path     string
			file     string
			contents string
		}{
			path:     "/layers/" + name,
			file:     name + ".txt",
			contents: name,
		})
	}

	ctr := sdkcore.NewQuery(c).Container()
	for _, source := range sources {
		dir := sdkcore.NewQuery(c).Directory().WithNewFile(source.file, source.contents)
		ctr = ctr.WithDirectory(source.path, dir)
	}

	pushedRef, err := ctr.Publish(ctx, registryRef("container-publish-with-directory-layers"))
	require.NoError(t, err)

	pulledCtr := sdkcore.NewQuery(c).Container().From(pushedRef)
	for _, source := range sources {
		contents, err := pulledCtr.File(path.Join(source.path, source.file)).Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, source.contents, contents)
	}

	parsedRef, err := name.ParseReference(pushedRef, name.Insecure)
	require.NoError(t, err)

	imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
	require.NoError(t, err)
	img, err := imgDesc.Image()
	require.NoError(t, err)
	manifest, err := img.Manifest()
	require.NoError(t, err)

	require.Len(t, manifest.Layers, expectedLayers, "published image should preserve one layer per WithDirectory call")
}

func (ContainerSuite) TestPublishWithChangesPreservesBaseLayers(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const seedLayers = 3
	seed := sdkcore.NewQuery(c).Container()
	for i := 1; i <= seedLayers; i++ {
		name := fmt.Sprintf("seed-%02d", i)
		dir := sdkcore.NewQuery(c).Directory().WithNewFile(name+".txt", name)
		seed = seed.WithDirectory("/seed/"+name, dir)
	}
	seed = seed.WithDirectory("/repo", sdkcore.NewQuery(c).Directory().WithNewFile("changed.txt", "old\n"))

	seedRef, err := seed.Publish(ctx, registryRef("container-publish-with-changes-seed"))
	require.NoError(t, err)

	pulledSeed := sdkcore.NewQuery(c).Container().From(seedRef)
	seedRootfs := pulledSeed.Rootfs()
	changedRootfs := seedRootfs.
		WithNewFile("/repo/changed.txt", "new\n").
		WithNewFile("/repo/added.txt", "added\n")
	rootfsChanges := changedRootfs.Changes(seedRootfs)

	withChangesRef, err := pulledSeed.
		WithRootfs(seedRootfs.WithChanges(rootfsChanges)).
		Publish(ctx, registryRef("container-publish-with-changes-layers"))
	require.NoError(t, err)

	changedContents, err := sdkcore.NewQuery(c).Container().From(withChangesRef).File("/repo/changed.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "new\n", changedContents)

	addedContents, err := sdkcore.NewQuery(c).Container().From(withChangesRef).File("/repo/added.txt").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "added\n", addedContents)

	layerDigests := func(ref string) []string {
		parsedRef, err := name.ParseReference(ref, name.Insecure)
		require.NoError(t, err)

		imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
		require.NoError(t, err)
		img, err := imgDesc.Image()
		require.NoError(t, err)
		manifest, err := img.Manifest()
		require.NoError(t, err)

		digests := make([]string, 0, len(manifest.Layers))
		for _, layer := range manifest.Layers {
			digests = append(digests, layer.Digest.String())
		}
		return digests
	}

	seedLayerDigests := layerDigests(seedRef)
	withChangesLayerDigests := layerDigests(withChangesRef)

	require.Greater(t, len(seedLayerDigests), 1, "seed image should have multiple layers for this regression test")
	require.Greater(
		t,
		len(withChangesLayerDigests),
		len(seedLayerDigests),
		"published image should preserve the seed layers and add a layer for the applied changes",
	)
	require.Equal(
		t,
		seedLayerDigests,
		withChangesLayerDigests[:len(seedLayerDigests)],
		"published image should keep the seed layer digests as the prefix",
	)
}

func (ContainerSuite) TestPublishScratchRootFSHasNoLayers(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().WithRootfs(sdkcore.NewQuery(c).Directory())
	pushedRef, err := ctr.Publish(ctx, registryRef("container-publish-scratch-rootfs"))
	require.NoError(t, err)

	parsedRef, err := name.ParseReference(pushedRef, name.Insecure)
	require.NoError(t, err)

	imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
	require.NoError(t, err)
	img, err := imgDesc.Image()
	require.NoError(t, err)
	manifest, err := img.Manifest()
	require.NoError(t, err)

	require.Empty(t, manifest.Layers, "published scratch rootfs should not include an empty layer")
}

func (ContainerSuite) TestAnnotations(ctx context.Context, t *testctx.T) {
	build := func(c *dagger.Client, platform sdkcore.Platform) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
			From(alpineImage).
			WithAnnotation("org.opencontainers.image.version", "v0.1.2")
	}

	t.Run("publish", func(ctx context.Context, t *testctx.T) {
		t.Run("single-platform", func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			testRef := registryRef("container-annotations")

			ctr := build(c, "")
			pushedRef, err := ctr.Publish(ctx, testRef)
			require.NoError(t, err)
			require.NotEqual(t, testRef, pushedRef)
			require.Contains(t, pushedRef, "@sha256:")

			parsedRef, err := name.ParseReference(pushedRef, name.Insecure)
			require.NoError(t, err)

			imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
			require.NoError(t, err)

			// check on manifest
			img, err := imgDesc.Image()
			require.NoError(t, err)
			manifest, err := img.Manifest()
			require.NoError(t, err)
			require.Equal(t, "v0.1.2", manifest.Annotations["org.opencontainers.image.version"])
		})

		t.Run("multi-platform", func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			testRef := registryRef("container-annotations")

			pushedRef, err := sdkcore.NewQuery(c).Container().Publish(ctx, testRef, sdkcore.ContainerPublishOpts{
				PlatformVariants: []*sdkcore.Container{
					build(c, "linux/amd64"),
					build(c, "linux/arm64"),
				},
			})
			require.NoError(t, err)
			require.NotEqual(t, testRef, pushedRef)
			require.Contains(t, pushedRef, "@sha256:")

			parsedRef, err := name.ParseReference(pushedRef, name.Insecure)
			require.NoError(t, err)

			imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
			require.NoError(t, err)

			imgs, err := imgDesc.ImageIndex()
			require.NoError(t, err)
			idx, err := imgs.IndexManifest()
			require.NoError(t, err)
			require.Len(t, idx.Manifests, 2)
			for _, manifestDesc := range idx.Manifests {
				// check on manifest descriptor
				require.Equal(t, "v0.1.2", manifestDesc.Annotations["org.opencontainers.image.version"])
				require.NoError(t, err)

				// check on manifest
				img, err := imgs.Image(manifestDesc.Digest)
				require.NoError(t, err)
				manifest, err := img.Manifest()
				require.NoError(t, err)
				require.Equal(t, "v0.1.2", manifest.Annotations["org.opencontainers.image.version"])
			}
		})
	})

	testExport := func(asTarball bool) func(ctx context.Context, t *testctx.T) {
		return func(ctx context.Context, t *testctx.T) {
			t.Run("single-platform", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)

				dest := t.TempDir()
				imageTar := filepath.Join(dest, "image.tar")

				if asTarball {
					ctr := build(c, "")
					_, err := ctr.AsTarball().Export(ctx, imageTar)
					require.NoError(t, err)
				} else {
					ctr := build(c, "")
					_, err := ctr.Export(ctx, imageTar)
					require.NoError(t, err)
				}

				entries := tarEntries(t, imageTar)
				require.Contains(t, entries, "oci-layout")
				require.Contains(t, entries, "index.json")

				idxDt := readTarFile(t, imageTar, "index.json")
				idx := ocispecs.Index{}
				require.NoError(t, json.Unmarshal(idxDt, &idx))

				mfstDt := readTarFile(t, imageTar, "blobs/sha256/"+idx.Manifests[0].Digest.Encoded())
				mfst := ocispecs.Manifest{}
				require.NoError(t, json.Unmarshal(mfstDt, &mfst))

				require.Equal(t, "v0.1.2", mfst.Annotations["org.opencontainers.image.version"])
			})

			t.Run("multi-platform", func(ctx context.Context, t *testctx.T) {
				c := connect(ctx, t)

				dest := t.TempDir()
				imageTar := filepath.Join(dest, "image.tar")

				if asTarball {
					_, err := sdkcore.NewQuery(c).Container().
						AsTarball(sdkcore.ContainerAsTarballOpts{
							PlatformVariants: []*sdkcore.Container{
								build(c, "linux/amd64"),
								build(c, "linux/arm64"),
							},
						}).
						Export(ctx, imageTar)
					require.NoError(t, err)
				} else {
					_, err := sdkcore.NewQuery(c).Container().Export(ctx, imageTar, sdkcore.ContainerExportOpts{
						PlatformVariants: []*sdkcore.Container{
							build(c, "linux/amd64"),
							build(c, "linux/arm64"),
						},
					})
					require.NoError(t, err)
				}

				entries := tarEntries(t, imageTar)
				require.Contains(t, entries, "oci-layout")
				require.Contains(t, entries, "index.json")

				idxDt := readTarFile(t, imageTar, "index.json")
				var idx ocispecs.Index
				require.NoError(t, json.Unmarshal(idxDt, &idx))

				idxDt = readTarFile(t, imageTar, "blobs/sha256/"+idx.Manifests[0].Digest.Encoded())
				idx = ocispecs.Index{}
				require.NoError(t, json.Unmarshal(idxDt, &idx))

				require.Len(t, idx.Manifests, 2)
				for _, manifestDesc := range idx.Manifests {
					// check on manifest descriptor
					require.Equal(t, "v0.1.2", manifestDesc.Annotations["org.opencontainers.image.version"])

					// check on manifest
					mfstDt := readTarFile(t, imageTar, "blobs/sha256/"+manifestDesc.Digest.Encoded())
					mfst := ocispecs.Manifest{}
					require.NoError(t, json.Unmarshal(mfstDt, &mfst))
					require.Equal(t, "v0.1.2", mfst.Annotations["org.opencontainers.image.version"])
				}
			})
		}
	}
	t.Run("export", testExport(false))
	t.Run("export tarball", testExport(true))
}

func (ContainerSuite) TestExecFromScratch(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// execute it from scratch, where there is no default platform, make sure it works and can be pushed
	execBusybox := sdkcore.NewQuery(c).Container().
		// /bin/busybox is a static binary
		WithMountedFile("/busybox", sdkcore.NewQuery(c).Container().From("busybox:musl").File("/bin/busybox")).
		WithExec([]string{"/busybox"})

	_, err := execBusybox.Stdout(ctx)
	require.NoError(t, err)
	_, err = execBusybox.Publish(ctx, registryRef("from-scratch"))
	require.NoError(t, err)
}

func (ContainerSuite) TestMultipleMounts(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "one"), []byte("1"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "two"), []byte("2"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "three"), []byte("3"), 0o600))

	one := sdkcore.NewQuery(c).Host().Directory(dir).File("one")
	two := sdkcore.NewQuery(c).Host().Directory(dir).File("two")
	three := sdkcore.NewQuery(c).Host().Directory(dir).File("three")

	build := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithMountedFile("/example/one", one).
		WithMountedFile("/example/two", two).
		WithMountedFile("/example/three", three)

	build = build.WithExec([]string{"ls", "/example/one", "/example/two", "/example/three"})

	build = build.WithExec([]string{"cat", "/example/one", "/example/two", "/example/three"})

	out, err := build.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "123", out)
}

func (ContainerSuite) TestExport(ctx context.Context, t *testctx.T) {
	wd := t.TempDir()
	dest := t.TempDir()

	c := connect(ctx, t, dagger.WithWorkdir(wd))

	entrypoint := []string{"sh", "-c", "im-a-entrypoint"}
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithEntrypoint(entrypoint)

	t.Run("to absolute dir", func(ctx context.Context, t *testctx.T) {
		for _, useAsTarball := range []bool{true, false} {
			t.Run(fmt.Sprintf("useAsTarball=%t", useAsTarball), func(ctx context.Context, t *testctx.T) {
				imagePath := filepath.Join(dest, rand.Text()+".tar")

				if useAsTarball {
					tarFile := ctr.AsTarball()
					actual, err := tarFile.Export(ctx, imagePath)
					require.NoError(t, err)
					require.Equal(t, imagePath, actual)
				} else {
					actual, err := ctr.Export(ctx, imagePath)
					require.NoError(t, err)
					require.Equal(t, imagePath, actual)
				}

				stat, err := os.Stat(imagePath)
				require.NoError(t, err)
				require.NotZero(t, stat.Size())
				require.EqualValues(t, 0o600, stat.Mode().Perm())

				entries := tarEntries(t, imagePath)
				require.Contains(t, entries, "oci-layout")
				require.Contains(t, entries, "index.json")

				// a single-platform image includes a manifest.json, making it
				// compatible with docker load
				require.Contains(t, entries, "manifest.json")

				dockerManifestBytes := readTarFile(t, imagePath, "manifest.json")
				// NOTE: this is what buildkit integ tests do, use a one-off struct rather than actual defined type
				var dockerManifest []struct {
					Config string
				}
				require.NoError(t, json.Unmarshal(dockerManifestBytes, &dockerManifest))
				require.Len(t, dockerManifest, 1)
				configPath := dockerManifest[0].Config
				configBytes := readTarFile(t, imagePath, configPath)
				var img ocispecs.Image
				require.NoError(t, json.Unmarshal(configBytes, &img))
				require.Equal(t, entrypoint, img.Config.Entrypoint)
			})
		}
	})

	t.Run("to workdir", func(ctx context.Context, t *testctx.T) {
		relPath := "./" + rand.Text() + ".tar"
		actual, err := ctr.Export(ctx, relPath)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(wd, relPath), actual)

		stat, err := os.Stat(filepath.Join(wd, relPath))
		require.NoError(t, err)
		require.NotZero(t, stat.Size())
		require.EqualValues(t, 0o600, stat.Mode().Perm())

		entries := tarEntries(t, filepath.Join(wd, relPath))
		require.Contains(t, entries, "oci-layout")
		require.Contains(t, entries, "index.json")
		require.Contains(t, entries, "manifest.json")
	})

	t.Run("to subdir", func(ctx context.Context, t *testctx.T) {
		relPath := "./foo/" + rand.Text() + ".tar"
		actual, err := ctr.Export(ctx, relPath)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(wd, relPath), actual)

		entries := tarEntries(t, filepath.Join(wd, relPath))
		require.Contains(t, entries, "oci-layout")
		require.Contains(t, entries, "index.json")
		require.Contains(t, entries, "manifest.json")
	})

	t.Run("to outer dir", func(ctx context.Context, t *testctx.T) {
		actual, err := ctr.Export(ctx, "../")
		require.Error(t, err)
		require.Empty(t, actual)
	})
}

// NOTE: more test coverage of Container.AsTarball are in TestContainerExport and TestContainerMultiPlatformExport
func (ContainerSuite) TestAsTarball(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage)
	output, err := ctr.
		WithMountedFile("/foo.tar", ctr.AsTarball()).
		WithExec([]string{"apk", "add", "file"}).
		WithExec([]string{"file", "/foo.tar"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "/foo.tar: POSIX tar archive\n", output)
}

func (ContainerSuite) TestAsTarballCached(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage)
	first, err := ctr.
		WithMountedFile("/foo.tar", ctr.AsTarball()).
		WithExec([]string{"sha256sum", "/foo.tar"}).
		Stdout(ctx)
	require.NoError(t, err)

	// make sure the index.json timestamp changes so we get a different hash
	time.Sleep(2 * time.Second)

	// setup a second client, so we don't share the dagql cache
	c2 := connect(ctx, t)
	ctr2 := sdkcore.NewQuery(c2).Container().From(alpineImage)
	second, err := ctr2.
		WithMountedFile("/foo.tar", ctr2.AsTarball()).
		WithExec([]string{"sha256sum", "/foo.tar"}).
		Stdout(ctx)
	require.NoError(t, err)

	require.Equal(t, first, second)
}

func (ContainerSuite) TestImport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("OCI", func(ctx context.Context, t *testctx.T) {
		pf, err := sdkcore.NewQuery(c).DefaultPlatform(ctx)
		require.NoError(t, err)

		platform, err := platforms.Parse(string(pf))
		require.NoError(t, err)

		config := map[string]any{
			"contents": map[string]any{
				"keyring": []string{
					"https://packages.wolfi.dev/os/wolfi-signing.rsa.pub",
				},
				"repositories": []string{
					"https://packages.wolfi.dev/os",
				},
				"packages": []string{
					"wolfi-base",
				},
			},
			"cmd": "/bin/sh -l",
			"environment": map[string]string{
				"FOO": "bar",
			},
			"archs": []string{
				platform.Architecture,
			},
		}

		cfgYaml, err := yaml.Marshal(config)
		require.NoError(t, err)

		apko := sdkcore.NewQuery(c).Container().
			From("cgr.dev/chainguard/apko:latest").
			WithNewFile("config.yml", string(cfgYaml))

		imageFile := apko.
			WithExec([]string{
				"apko",
				"build",
				"config.yml", "latest", "output.tar",
			}).
			File("output.tar")

		imported := sdkcore.NewQuery(c).Container().Import(imageFile)

		out, err := imported.WithExec([]string{"sh", "-c", "echo $FOO"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\n", out)
	})

	t.Run("Docker", func(ctx context.Context, t *testctx.T) {
		out, err := sdkcore.NewQuery(c).Container().
			Import(sdkcore.NewQuery(c).Container().From(alpineImage).WithEnvVariable("FOO", "bar").AsTarball(sdkcore.ContainerAsTarballOpts{
				MediaTypes: sdkcore.ImageMediaTypesDocker,
			})).
			WithExec([]string{"sh", "-c", "echo $FOO"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "bar\n", out)
	})
}

func (ContainerSuite) TestFromImagePlatform(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	imageRef := alpineAmd
	var desiredPlatform sdkcore.Platform = "linux/amd64"
	targetPlatform := desiredPlatform
	if runtime.GOARCH == "amd64" {
		// need a platform that doesn't match the host
		imageRef = alpineArm
		desiredPlatform = "linux/arm64"
		targetPlatform = "linux/arm64/v8"
	}

	ctr := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{
		Platform: targetPlatform,
	}).From(imageRef)
	ctrPlatform, err := ctr.Platform(ctx)
	require.NoError(t, err)
	require.Equal(t, desiredPlatform, ctrPlatform)
}

func (ContainerSuite) TestFromIDPlatform(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	var targetPlatform sdkcore.Platform = "linux/arm64/v8"
	var desiredPlatform sdkcore.Platform = "linux/arm64"

	id, err := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{
		Platform: targetPlatform,
	}).From(alpineImage).ID(ctx)
	require.NoError(t, err)

	ctr, err := sdkcore.Load[*sdkcore.Container](ctx, sdkcore.NewQuery(c), id)
	require.NoError(t, err)
	platform, err := ctr.Platform(ctx)
	require.NoError(t, err)
	require.Equal(t, desiredPlatform, platform)
}

func (ContainerSuite) TestMultiPlatformExport(ctx context.Context, t *testctx.T) {
	for _, useAsTarball := range []bool{true, false} {
		t.Run(fmt.Sprintf("useAsTarball=%t", useAsTarball), func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			variants := make([]*sdkcore.Container, 0, len(platformToUname))
			for platform, uname := range platformToUname {
				ctr := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
					From(alpineImage).
					WithExec([]string{"uname", "-m"}).
					WithEntrypoint([]string{"echo", uname})
				variants = append(variants, ctr)
			}

			dest := filepath.Join(t.TempDir(), "image.tar")

			if useAsTarball {
				tarFile := sdkcore.NewQuery(c).Container().AsTarball(sdkcore.ContainerAsTarballOpts{
					PlatformVariants: variants,
				})
				actual, err := tarFile.Export(ctx, dest)
				require.NoError(t, err)
				require.Equal(t, dest, actual)
			} else {
				actual, err := sdkcore.NewQuery(c).Container().Export(ctx, dest, sdkcore.ContainerExportOpts{
					PlatformVariants: variants,
				})
				require.NoError(t, err)
				require.Equal(t, dest, actual)
			}

			entries := tarEntries(t, dest)
			require.Contains(t, entries, "oci-layout")
			// multi-platform images don't contain a manifest.json
			require.NotContains(t, entries, "manifest.json")

			indexBytes := readTarFile(t, dest, "index.json")
			var index ocispecs.Index
			require.NoError(t, json.Unmarshal(indexBytes, &index))
			// index is nested (search "nested index" in spec here):
			// https://github.com/opencontainers/image-spec/blob/main/image-index.md
			nestedIndexDigest := index.Manifests[0].Digest
			indexBytes = readTarFile(t, dest, "blobs/sha256/"+nestedIndexDigest.Encoded())
			index = ocispecs.Index{}
			require.NoError(t, json.Unmarshal(indexBytes, &index))

			// make sure all the platforms we expected are there
			exportedPlatforms := make(map[string]struct{})
			for _, desc := range index.Manifests {
				require.NotNil(t, desc.Platform)
				platformStr := platforms.Format(*desc.Platform)
				exportedPlatforms[platformStr] = struct{}{}

				manifestDigest := desc.Digest
				manifestBytes := readTarFile(t, dest, "blobs/sha256/"+manifestDigest.Encoded())
				var manifest ocispecs.Manifest
				require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
				configDigest := manifest.Config.Digest
				configBytes := readTarFile(t, dest, "blobs/sha256/"+configDigest.Encoded())
				var config ocispecs.Image
				require.NoError(t, json.Unmarshal(configBytes, &config))
				require.Equal(t, []string{"echo", platformToUname[sdkcore.Platform(platformStr)]}, config.Config.Entrypoint)
			}
			for platform := range platformToUname {
				delete(exportedPlatforms, string(platform))
			}
			require.Empty(t, exportedPlatforms)
		})
	}
}

// Multiplatform publish is also tested in more complicated scenarios in platform_test.go
func (ContainerSuite) TestMultiPlatformPublish(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	variants := make([]*sdkcore.Container, 0, len(platformToUname))
	for platform, uname := range platformToUname {
		ctr := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
			From(alpineImage).
			WithExec([]string{"uname", "-m"}).
			WithDefaultArgs([]string{"echo", uname})
		variants = append(variants, ctr)
	}

	testRef := registryRef("container-multiplatform-publish")

	publishedRef, err := sdkcore.NewQuery(c).Container().Publish(ctx, testRef, sdkcore.ContainerPublishOpts{
		PlatformVariants: variants,
	})
	require.NoError(t, err)

	for platform, uname := range platformToUname {
		output, err := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
			From(publishedRef).
			WithExec(nil).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, uname+"\n", output)
	}
}

func (ContainerSuite) TestMultiPlatformImport(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	variants := make([]*sdkcore.Container, 0, len(platformToUname))
	for platform := range platformToUname {
		ctr := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
			From(alpineImage)

		variants = append(variants, ctr)
	}

	tmp := t.TempDir()
	imagePath := filepath.Join(tmp, "image.tar")

	actual, err := sdkcore.NewQuery(c).Container().Export(ctx, imagePath, sdkcore.ContainerExportOpts{
		PlatformVariants: variants,
	})
	require.NoError(t, err)
	require.Equal(t, imagePath, actual)

	for platform, uname := range platformToUname {
		imported := sdkcore.NewQuery(c).Container(sdkcore.ContainerOpts{Platform: platform}).
			Import(sdkcore.NewQuery(c).Host().Directory(tmp).File("image.tar"))

		out, err := imported.WithExec([]string{"uname", "-m"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, uname+"\n", out)
	}
}

func (ContainerSuite) TestWithDirectoryToMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	mnt := sdkcore.NewQuery(c).Directory().
		WithNewDirectory("/top/sub-dir/sub-file").
		Directory("/top") // <-- the important part!
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/mnt", mnt)

	dir := sdkcore.NewQuery(c).Directory().
		WithNewFile("/copied-file", "some-content")

	ctr = ctr.WithDirectory("/mnt/sub-dir/copied-dir", dir)

	contents, err := ctr.WithExec([]string{"find", "/mnt"}).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		"/mnt",
		"/mnt/sub-dir",
		"/mnt/sub-dir/sub-file",
		"/mnt/sub-dir/copied-dir",
		"/mnt/sub-dir/copied-dir/copied-file",
	}, strings.Split(strings.Trim(contents, "\n"), "\n"))
}

func (ContainerSuite) TestAddFileSymlink(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	base := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"sh", "-c", "mkdir -p /target/sub && ln -s /target/sub /link"})

	const want = "hello through a symlink\n"
	src := sdkcore.NewQuery(c).Directory().WithNewFile("file", want).File("file")
	ctr, err := base.WithFile("/link/file", src).Sync(ctx)
	require.NoError(t, err)

	// the file written through the symlink must be readable at the resolved path
	got, err := ctr.File("/target/sub/file").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func (ContainerSuite) TestAddDirSrcSymlink(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	rel := sdkcore.NewQuery(c).Container().From(alpineImage).WithExec([]string{"sh", "-c", "mkdir -p /store/real && echo hi > /store/real/marker.txt && ln -s /store/real /store/link"}).Directory("/store/link")

	out, err := sdkcore.NewQuery(c).Container().From(alpineImage).WithDirectory("/release", rel).WithExec([]string{"cat", "/release/marker.txt"}).Stdout(ctx)

	require.NoError(t, err)
	require.NotEmpty(t, out)
}

func (ContainerSuite) TestExecError(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	outMsg := "THIS SHOULD GO TO STDOUT"
	encodedOutMsg := base64.StdEncoding.EncodeToString([]byte(outMsg))
	errMsg := "THIS SHOULD GO TO STDERR"
	encodedErrMsg := base64.StdEncoding.EncodeToString([]byte(errMsg))

	t.Run("includes output of failed exec in error", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"sh", "-c", fmt.Sprintf(
				`echo %s | base64 -d >&1; echo %s | base64 -d >&2; exit 1`, encodedOutMsg, encodedErrMsg,
			)}).
			Sync(ctx)

		var exErr *sdkcore.ExecError

		require.ErrorAs(t, err, &exErr)
		require.Equal(t, outMsg, exErr.Stdout)
		require.Equal(t, errMsg, exErr.Stderr)
	})

	t.Run("includes output of failed exec in error when redirects are enabled", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithExec(
				[]string{"sh", "-c", fmt.Sprintf(
					`echo %s | base64 -d >&1; echo %s | base64 -d >&2; exit 1`, encodedOutMsg, encodedErrMsg,
				)},
				sdkcore.ContainerWithExecOpts{
					RedirectStdout: "/out",
					RedirectStderr: "/err",
				},
			).
			Sync(ctx)

		var exErr *sdkcore.ExecError

		require.ErrorAs(t, err, &exErr)
		require.Equal(t, outMsg, exErr.Stdout)
		require.Equal(t, errMsg, exErr.Stderr)
	})

	t.Run("truncates output past a maximum size", func(ctx context.Context, t *testctx.T) {
		const extraByteCount = 50

		// fill a byte buffer with a string that is slightly over the size of the max output
		// size, then base64 encode it
		// include some newlines to avoid https://github.com/dagger/dagger/issues/7786
		var stdoutBuf bytes.Buffer
		for i := range engineutil.MaxExecErrorOutputBytes + extraByteCount {
			if i > 0 && i%100 == 0 {
				stdoutBuf.WriteByte('\n')
			} else {
				stdoutBuf.WriteByte('a')
			}
		}
		stdoutStr := stdoutBuf.String()
		encodedOutMsg := base64.StdEncoding.EncodeToString(stdoutBuf.Bytes())

		var stderrBuf bytes.Buffer
		for i := range engineutil.MaxExecErrorOutputBytes + extraByteCount {
			if i > 0 && i%100 == 0 {
				stderrBuf.WriteByte('\n')
			} else {
				stderrBuf.WriteByte('b')
			}
		}
		stderrStr := stderrBuf.String()
		encodedErrMsg := base64.StdEncoding.EncodeToString(stderrBuf.Bytes())

		truncMsg := fmt.Sprintf(engineutil.TruncationMessage, extraByteCount)

		_, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithDirectory("/", sdkcore.NewQuery(c).Directory().
				WithNewFile("encout", encodedOutMsg).
				WithNewFile("encerr", encodedErrMsg),
			).
			WithExec([]string{"sh", "-c", "base64 -d encout >&1; base64 -d encerr >&2; exit 1"}).
			Sync(ctx)

		var exErr *sdkcore.ExecError

		require.ErrorAs(t, err, &exErr)
		require.Equal(t, truncMsg+stdoutStr[extraByteCount+len(truncMsg):], exErr.Stdout)
		require.Equal(t, truncMsg+stderrStr[extraByteCount+len(truncMsg):], exErr.Stderr)
	})
}

func (ContainerSuite) TestRegistryAuthProvider(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dag := sdkcore.NewQuery(c)
	const repo = "registry-auth-provider"
	ref := privateRegistryRef(repo)
	listener, err := dag.SocketListener(ctx)
	require.NoError(t, err)
	var pulled, pushed atomic.Bool
	lookup := func(_ context.Context, host, path string, push bool) (string, string, error) {
		if host != privateRegistryHost || path != repo {
			return "", "", fmt.Errorf("unknown destination")
		}
		if push {
			pushed.Store(true)
		} else {
			pulled.Store(true)
		}
		return "john", "xFlejaPdjrt25Dvr", nil
	}
	srv, err := registryauth.Serve(ctx, listener, lookup, registryauth.WithClient(c))
	require.NoError(t, err)
	defer srv.Close()
	auth := dag.ContainerRegistryAuthProvider(listener.Socket())
	image := dag.Container().From(alpineImage).WithNewFile("/test", ref)
	_, err = image.Publish(ctx, ref, sdkcore.ContainerPublishOpts{RegistryAuthProvider: auth})
	require.NoError(t, err)
	require.True(t, pushed.Load())
	out, err := dag.Container().From(ref, sdkcore.ContainerFromOpts{RegistryAuthProvider: auth}).File("/test").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, ref, out)
	require.True(t, pulled.Load())
	// A fresh listener must not invalidate operations on the same image.
	cached := func(provider *sdkcore.ContainerRegistryAuthProvider) string {
		out, err := dag.Container().From(ref, sdkcore.ContainerFromOpts{RegistryAuthProvider: provider}).
			WithExec([]string{"sh", "-c", "head -c 12 /dev/urandom | od -An -tx1"}).Stdout(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, out)
		return out
	}
	first := cached(auth)
	next, err := dag.SocketListener(ctx)
	require.NoError(t, err)
	second, err := registryauth.Serve(ctx, next, lookup, registryauth.WithClient(c))
	require.NoError(t, err)
	defer second.Close()
	require.Equal(t, first, cached(dag.ContainerRegistryAuthProvider(next.Socket())))
	// The provider must not change the session's default credentials.
	_, err = image.Publish(ctx, privateRegistryRef(repo))
	require.Error(t, err)
	// An explicit rejection also takes precedence over valid session credentials.
	image = image.WithRegistryAuth(privateRegistryHost, "john", dag.SetSecret("default-password", "xFlejaPdjrt25Dvr"))
	_, err = image.Publish(ctx, privateRegistryRef("denied"), sdkcore.ContainerPublishOpts{RegistryAuthProvider: auth})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "unknown destination")
}

func (ContainerSuite) TestWithRegistryAuth(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	testRef := privateRegistryRef("container-with-registry-auth")
	container := sdkcore.NewQuery(c).Container().From(alpineImage)

	// Push without credentials should fail
	_, err := container.Publish(ctx, testRef)
	require.Error(t, err)

	for range 2 {
		c := connect(ctx, t)
		container := sdkcore.NewQuery(c).Container().From(alpineImage)
		pushedRef, err := container.
			WithRegistryAuth(
				privateRegistryHost,
				"john", sdkcore.NewQuery(c).SetSecret("this-secret", "xFlejaPdjrt25Dvr"),
			).
			WithEnvVariable("CACHE", time.Now().String()).
			Publish(ctx, testRef)
		require.NoError(t, err)
		require.NotEqual(t, testRef, pushedRef)
		require.Contains(t, pushedRef, "@sha256:")
	}
}

func (ContainerSuite) TestWithRegistryAuthDoesNotInvalidateCache(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		name           string
		authBeforeFrom bool
	}{
		{name: "before from", authBeforeFrom: true},
		{name: "after from"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			cacheKey := rand.Text()
			run := func() string {
				c := connect(ctx, t)
				ctr := sdkcore.NewQuery(c).Container()
				withAuth := func() {
					ctr = ctr.WithRegistryAuth(
						"registry.example.com",
						"anyuser", sdkcore.NewQuery(c).SetSecret("registry-auth-cache-"+cacheKey, "dummy"),
					)
				}
				if tc.authBeforeFrom {
					withAuth()
				}
				ctr = ctr.From(alpineImage)
				if !tc.authBeforeFrom {
					withAuth()
				}

				out, err := ctr.
					WithEnvVariable("REGISTRY_AUTH_CACHE_KEY", cacheKey).
					WithExec([]string{"cat", "/proc/sys/kernel/random/uuid"}).
					Stdout(ctx)
				require.NoError(t, err)
				return strings.TrimSpace(out)
			}

			out1 := run()
			out2 := run()
			require.Equal(t, out1, out2, "registry auth invalidated the execution cache")
		})
	}
}

func (ContainerSuite) TestWithRegistryAuthAfterAnonymousBearerPull(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const (
		registryPassword = "xFlejaPdjrt25Dvr"
		registryConfig   = `version: 0.1
log:
  level: debug
storage:
  filesystem:
    rootdirectory: /var/lib/registry
http:
  addr: :5000
auth:
  silly:
    realm: http://tokenauth:5001/token
    service: registry:5000
`
		tokenAuthServer = `package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	username = "john"
	password = "` + registryPassword + `"
)

func main() {
	if err := os.MkdirAll("/logs", 0o755); err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile("/logs/token.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	log.SetOutput(f)

	http.HandleFunc("/token", token)
	log.Fatal(http.ListenAndServe(":5001", nil))
}

func token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	scopes := append([]string{}, r.URL.Query()["scope"]...)
	scopes = append(scopes, r.PostForm["scope"]...)
	scope := strings.Join(scopes, " ")

	gotUser, gotPassword, presentedCredentials := credentials(r)
	authenticated := gotUser == username && gotPassword == password

	log.Printf("method=%s scope=%q user=%q presentedCredentials=%t authenticated=%t", r.Method, scope, gotUser, presentedCredentials, authenticated)

	if presentedCredentials && !authenticated {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	if !authenticated && strings.Contains(scope, "private") {
		http.Error(w, "private scope requires credentials", http.StatusUnauthorized)
		return
	}

	token := "anonymous-token"
	if authenticated {
		token = "authenticated-token"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":        token,
		"access_token": token,
		"expires_in":   3600,
		"issued_at":    time.Now().UTC().Format(time.RFC3339),
	})
}

func credentials(r *http.Request) (string, string, bool) {
	if user, pass, ok := r.BasicAuth(); ok {
		return user, pass, true
	}
	if r.Method == http.MethodPost {
		if r.Form.Get("grant_type") == "password" {
			return r.Form.Get("username"), r.Form.Get("password"), true
		}
		if refreshToken := r.Form.Get("refresh_token"); refreshToken != "" {
			return "", refreshToken, true
		}
	}
	return "", "", false
}
`
	)

	tokenLogs := sdkcore.NewQuery(c).CacheVolume("bearer-token-auth-logs-" + rand.Text())
	tokenAuthSvc := sdkcore.NewQuery(c).Container().
		From("golang:1.26-alpine").
		WithNewFile("/src/main.go", tokenAuthServer).
		WithMountedCache("/logs", tokenLogs).
		WithEnvVariable("GOCACHE", "/tmp/go-cache").
		WithExposedPort(5001, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
		WithDefaultArgs([]string{"go", "run", "/src/main.go"}).
		AsService()

	registryLogs := sdkcore.NewQuery(c).CacheVolume("bearer-registry-logs-" + rand.Text())
	registrySvc := sdkcore.NewQuery(c).Container().
		From("registry:3").
		WithNewFile("/etc/distribution/config.yml", registryConfig).
		WithMountedCache("/cache/logs", registryLogs).
		WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
		WithDefaultArgs([]string{"sh", "-c", "registry serve /etc/distribution/config.yml | tee /cache/logs/registry.log"}).
		AsService()

	devEngine := devEngineContainer(c,
		func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.
				WithServiceBinding("registry", registrySvc).
				WithServiceBinding("tokenauth", tokenAuthSvc)
		},
		engineWithBkConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.Registries = map[string]resolverconfig.RegistryConfig{
				"registry:5000": {PlainHTTP: ptr(true)},
			}
			return cfg
		}),
	)

	engineSvc, endpoint, err := startTunnelURL(ctx, sdkcore.NewQuery(c), devEngineContainerAsService(devEngine), 0, "tcp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = engineSvc.Stop(ctx) })

	emptyDockerConfig := t.TempDir()
	connectNested := func() *dagger.Client {
		return connect(ctx, t,
			dagger.WithRunnerHost(endpoint),
			dagger.WithEnvironmentVariable("DOCKER_CONFIG", emptyDockerConfig),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		)
	}

	publicRef := "registry:5000/public:" + rand.Text()
	seedClient := connectNested()
	_, err = sdkcore.NewQuery(seedClient).Container().
		From(alpineImage).
		WithNewFile("/public.txt", "public").
		WithRegistryAuth("registry:5000", "john", sdkcore.NewQuery(seedClient).SetSecret("seed-registry-password", registryPassword)).
		Publish(ctx, publicRef)
	require.NoError(t, err)

	reproClient := connectNested()
	out, err := sdkcore.NewQuery(reproClient).Container().
		From(publicRef).
		WithExec([]string{"cat", "/public.txt"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "public", strings.TrimSpace(out))

	privateRef := "registry:5000/private:" + rand.Text()
	_, err = sdkcore.NewQuery(reproClient).Container().
		From(alpineImage).
		WithNewFile("/private.txt", "private").
		WithRegistryAuth("registry:5000", "john", sdkcore.NewQuery(reproClient).SetSecret("repro-registry-password", registryPassword)).
		Publish(ctx, privateRef)
	if err != nil {
		tokenLog, logErr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedCache("/logs", tokenLogs).
			WithExec([]string{"sh", "-c", "cat /logs/token.log 2>/dev/null || true"}).
			Stdout(ctx)
		if logErr != nil {
			t.Logf("failed to read token auth log: %v", logErr)
		} else {
			t.Logf("token auth log:\n%s", tokenLog)
		}
	}
	require.NoError(t, err)
}

func (ContainerSuite) TestPublishAndFromWithRegistryServiceBinding(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	module := func(ctx context.Context, t *testctx.T, devEngine *sdkcore.Service) *sdkcore.Container {
		return engineClientContainer(ctx, t, c, devEngine).
			WithWorkdir("/work").
			WithNewFile("dagger.json", `{"name":"test","engineVersion":"latest","sdk":{"source":"go"},"source":"."}`).
			WithNewFile("dagger.toml", `[modules.test]
source = "."
main = true
`).
			WithNewFile("go.mod", `module dagger/test

go 1.26.1
`).
			With(sdkSource("go", `package main

import (
	"context"

	"dagger/test/internal/dagger/core"
)

type Test struct{}

func (m *Test) Check(ctx context.Context, registry *core.Service, ref string) (string, error) {
	return publishAndRead(ctx, registry, ref, registryOptions{})
}

func (m *Test) CheckHTTP(ctx context.Context, registry *core.Service, ref string) (string, error) {
	return publishAndRead(ctx, registry, ref, registryOptions{
		protocol: core.RegistryProtocolHttp,
	})
}

func (m *Test) CheckInsecureTLS(ctx context.Context, registry *core.Service, ref string) (string, error) {
	return publishAndRead(ctx, registry, ref, registryOptions{
		insecureSkipTLSVerify: true,
	})
}

func (m *Test) CheckHttpWithInsecureTLS(ctx context.Context, registry *core.Service, ref string) (string, error) {
	return publishAndRead(ctx, registry, ref, registryOptions{
		protocol:              core.RegistryProtocolHttp,
		insecureSkipTLSVerify: true,
	})
}

type registryOptions struct {
	protocol              core.RegistryProtocol
	insecureSkipTLSVerify bool
}

func publishAndRead(ctx context.Context, registry *core.Service, ref string, opts registryOptions) (string, error) {
	_, err := dag.Container().
		WithNewFile("/hello.txt", "hello").
		Publish(ctx, ref, core.ContainerPublishOpts{
			RegistryService:       registry,
			Protocol:              opts.protocol,
			InsecureSkipTLSVerify: opts.insecureSkipTLSVerify,
		})
	if err != nil {
		return "", err
	}

	return dag.Container().
		From(ref, core.ContainerFromOpts{
			RegistryService:       registry,
			Protocol:              opts.protocol,
			InsecureSkipTLSVerify: opts.insecureSkipTLSVerify,
		}).
		File("/hello.txt").
		Contents(ctx)
}
`))
	}

	t.Run("https", func(ctx context.Context, t *testctx.T) {
		certGen := newGeneratedCerts(c, "ca")
		registryCert, registryKey := certGen.newServerCerts("bound-registry")
		registry := sdkcore.NewQuery(c).Container().
			From("registry:3").
			WithMountedCache("/var/lib/registry", sdkcore.NewQuery(c).CacheVolume("service-binding-registry-https-"+rand.Text())).
			WithFile("/certs/domain.crt", registryCert).
			WithFile("/certs/domain.key", registryKey).
			WithEnvVariable("REGISTRY_HTTP_TLS_CERTIFICATE", "/certs/domain.crt").
			WithEnvVariable("REGISTRY_HTTP_TLS_KEY", "/certs/domain.key").
			WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
			AsService()

		devEngine := devEngineContainerAsService(devEngineContainer(c,
			func(ctr *sdkcore.Container) *sdkcore.Container {
				return ctr.WithMountedFile("/usr/local/share/ca-certificates/bound-registry.crt", certGen.caRootCert)
			},
			engineWithConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg engineconfig.Config) engineconfig.Config {
				cfg.Registries = map[string]engineconfig.RegistryConfig{
					"bound-registry:5000": {
						RootCAs: []string{"/usr/local/share/ca-certificates/bound-registry.crt"},
					},
				}
				return cfg
			}),
		))

		ref := "bound-registry:5000/service-binding-https:" + rand.Text()

		out, err := module(ctx, t, devEngine).
			WithServiceBinding("bound-registry", registry).
			With(daggerNonNestedExec(
				"call", "check",
				"--registry", "tcp://bound-registry:5000",
				"--ref", ref,
			)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(out))
	})

	t.Run("plain http engine config", func(ctx context.Context, t *testctx.T) {
		registry := sdkcore.NewQuery(c).Container().
			From("registry:3").
			WithMountedCache("/var/lib/registry", sdkcore.NewQuery(c).CacheVolume("service-binding-registry-http-"+rand.Text())).
			WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
			AsService()

		devEngine := devEngineContainerAsService(devEngineContainer(c,
			engineWithBkConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
				cfg.Registries = map[string]resolverconfig.RegistryConfig{
					"bound-registry:5000": {PlainHTTP: ptr(true)},
				}
				return cfg
			}),
		))

		ref := "bound-registry:5000/service-binding-http:" + rand.Text()

		out, err := module(ctx, t, devEngine).
			WithServiceBinding("bound-registry", registry).
			With(daggerNonNestedExec(
				"call", "check",
				"--registry", "tcp://bound-registry:5000",
				"--ref", ref,
			)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(out))
	})

	t.Run("registry api option plain http", func(ctx context.Context, t *testctx.T) {
		registry := sdkcore.NewQuery(c).Container().
			From("registry:3").
			WithMountedCache("/var/lib/registry", sdkcore.NewQuery(c).CacheVolume("service-binding-registry-http-api-"+rand.Text())).
			WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
			AsService()

		devEngine := devEngineContainerAsService(devEngineContainer(c))

		ref := "bound-registry:5000/service-binding-http-api:" + rand.Text()

		out, err := module(ctx, t, devEngine).
			WithServiceBinding("bound-registry", registry).
			With(daggerNonNestedExec(
				"call", "check-http",
				"--registry", "tcp://bound-registry:5000",
				"--ref", ref,
			)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(out))
	})

	t.Run("registry api option https self signed", func(ctx context.Context, t *testctx.T) {
		certGen := newGeneratedCerts(c, "ca")
		registryCert, registryKey := certGen.newServerCerts("bound-registry")
		registry := sdkcore.NewQuery(c).Container().
			From("registry:3").
			WithMountedCache("/var/lib/registry", sdkcore.NewQuery(c).CacheVolume("service-binding-registry-https-insecure-api-"+rand.Text())).
			WithFile("/certs/domain.crt", registryCert).
			WithFile("/certs/domain.key", registryKey).
			WithEnvVariable("REGISTRY_HTTP_TLS_CERTIFICATE", "/certs/domain.crt").
			WithEnvVariable("REGISTRY_HTTP_TLS_KEY", "/certs/domain.key").
			WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
			AsService()

		devEngine := devEngineContainerAsService(devEngineContainer(c))

		ref := "bound-registry:5000/service-binding-https-insecure-api:" + rand.Text()

		out, err := module(ctx, t, devEngine).
			WithServiceBinding("bound-registry", registry).
			With(daggerNonNestedExec(
				"call", "check-insecure-tls",
				"--registry", "tcp://bound-registry:5000",
				"--ref", ref,
			)).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(out))
	})

	t.Run("registry api option rejects http with insecure skip tls verify", func(ctx context.Context, t *testctx.T) {
		registry := sdkcore.NewQuery(c).Container().
			From("registry:3").
			WithMountedCache("/var/lib/registry", sdkcore.NewQuery(c).CacheVolume("service-binding-registry-http-invalid-api-"+rand.Text())).
			WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
			AsService()

		devEngine := devEngineContainerAsService(devEngineContainer(c))

		ref := "bound-registry:5000/service-binding-http-invalid-api:" + rand.Text()

		stderr, err := module(ctx, t, devEngine).
			WithServiceBinding("bound-registry", registry).
			With(daggerNonNestedExecFail(
				"call", "check-http-with-insecure-tls",
				"--registry", "tcp://bound-registry:5000",
				"--ref", ref,
			)).
			Stderr(ctx)
		require.NoError(t, err)
		require.Contains(t, stderr, "insecureSkipTlsVerify cannot be used with HTTP registry protocol")
	})
}

// Regression test for #11667: Directory/File access on private registry images
// requires auth credentials to be passed through when fetching uncached blobs.
func (ContainerSuite) TestWithRegistryAuthFileAndDirectoryAccess(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	const htpasswd = "john:$2y$05$/iP8ud0Fs8o3NLlElyfVVOp6LesJl3oRLYoc3neArZKWX10OhynSC"
	registrySvc := sdkcore.NewQuery(c).Container().
		From("registry:2").
		WithNewFile("/auth/htpasswd", htpasswd).
		WithEnvVariable("REGISTRY_AUTH", "htpasswd").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_REALM", "Registry Realm").
		WithEnvVariable("REGISTRY_AUTH_HTPASSWD_PATH", "/auth/htpasswd").
		WithExposedPort(5000, sdkcore.ContainerWithExposedPortOpts{Protocol: sdkcore.NetworkProtocolTcp}).
		AsService(sdkcore.ContainerAsServiceOpts{UseEntrypoint: true})

	devEngine := devEngineContainerAsService(devEngineContainer(c,
		func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithServiceBinding("registry", registrySvc)
		},
		engineWithBkConfig(ctx, t, func(ctx context.Context, t *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.Registries = map[string]resolverconfig.RegistryConfig{
				"registry:5000": {PlainHTTP: ptr(true)},
			}
			return cfg
		}),
	))

	const authFile = `{"auths":{"registry:5000":{"auth":"am9objp4RmxlamFQZGpydDI1RHZy"}}}` // john:xFlejaPdjrt25Dvr
	imageRef := "registry:5000/test:" + rand.Text()

	clientCtr := func() *sdkcore.Container {
		return engineClientContainer(ctx, t, c, devEngine).
			WithNewFile("/docker/config.json", authFile).
			WithEnvVariable("DOCKER_CONFIG", "/docker")
	}

	_, err := clientCtr().
		With(daggerNonNestedExec("core",
			"container",
			"from", "--address", alpineImage,
			"with-new-file", "--path", "/test-dir/file.txt", "--contents", "dir-content",
			"with-new-file", "--path", "/test-file.txt", "--contents", "file-content",
			"publish", "--address", imageRef,
		)).
		Sync(ctx)
	require.NoError(t, err)

	// Prune to force re-fetch from registry
	_, err = clientCtr().
		With(daggerNonNestedExec("core", "engine", "local-cache", "prune")).
		Sync(ctx)
	require.NoError(t, err)

	out, err := clientCtr().
		With(daggerNonNestedExec("-c",
			"container | from "+imageRef+" | directory /test-dir | entries",
		)).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "file.txt")

	out, err = clientCtr().
		With(daggerNonNestedExec("-c",
			"container | from "+imageRef+" | file /test-file.txt | contents",
		)).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "file-content", strings.TrimSpace(out))
}

func (ContainerSuite) TestImageRef(ctx context.Context, t *testctx.T) {
	t.Run("should test query returning imageRef", func(ctx context.Context, t *testctx.T) {
		res, err := testutil.Query[struct {
			Container struct {
				From struct {
					ImageRef string
				}
			}
		}](t,
			`{
				container {
					from(address: "`+alpineImage+`") {
						imageRef
					}
				}
			}`, nil)
		require.NoError(t, err)
		require.Contains(t, res.Container.From.ImageRef, "docker.io/library/"+alpineImage+"@sha256:")
	})

	t.Run("should throw error after the container image modification with exec", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[struct {
			Container struct {
				From struct {
					ImageRef string
				}
			}
		}](t,
			`{
				container {
					from(address:"hello-world") {
						withExec(args:["/hello"]) {
							imageRef
						}
					}
				}
			}`, nil)
		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})

	t.Run("should throw error after the container image modification with exec", func(ctx context.Context, t *testctx.T) {
		_, err := testutil.Query[struct {
			Container struct {
				From struct {
					ImageRef string
				}
			}
		}](t,
			`{
				container {
					from(address:"hello-world") {
						withExec(args:["/hello"]) {
							imageRef
						}
					}
				}
			}`, nil)
		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})

	t.Run("should throw error after the container image modification with directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("some-file", "some-content").
			WithNewFile("some-dir/sub-file", "sub-content").
			Directory("some-dir")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithWorkdir("/workdir").
			WithDirectory("with-dir", dir)

		_, err := ctr.ImageRef(ctx)

		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})

	// The cases below hold the base image's reference until something
	// evaluates the container; imageRef must not depend on that.
	t.Run("should throw error after an evaluated exec", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr, err := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithExec([]string{"true"}).
			Sync(ctx)
		require.NoError(t, err)

		_, err = ctr.ImageRef(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})

	t.Run("should throw error after mounting a directory", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/mnt", sdkcore.NewQuery(c).Directory().WithNewFile("some-file", rand.Text()))

		_, err := ctr.ImageRef(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})

	t.Run("should throw error after an untagged import", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		tarball := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithNewFile("/marker", rand.Text()).
			AsTarball()
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			Import(tarball)

		_, err := ctr.ImageRef(ctx)
		require.Error(t, err)
		requireErrOut(t, err, "Image reference can only be retrieved immediately after the 'Container.From' call. Error in fetching imageRef as the container image is changed")
	})
}

func (ContainerSuite) TestImageRefSharedDigest(ctx context.Context, t *testctx.T) {
	// References that resolve to one image share one cached From result (see
	// TestContainerCaching), so imageRef may name any of them, and always
	// carries the image's digest.
	c := connect(ctx, t)

	suffix := strings.ToLower(rand.Text())
	repo := registryHost + "/container-image-ref-shared-digest-" + suffix
	otherRepo := registryHost + "/container-image-ref-shared-digest-other-" + suffix
	tagA := repo + ":a"
	tagB := repo + ":b"
	tagC := otherRepo + ":c"
	img := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithNewFile("/marker", rand.Text())
	var imgDigest string
	for _, ref := range []string{tagA, tagB, tagC} {
		pushed, err := img.Publish(ctx, ref)
		require.NoError(t, err)
		_, dgst, _ := strings.Cut(pushed, "@")
		if imgDigest == "" {
			imgDigest = dgst
		}
		require.Equal(t, imgDigest, dgst)
	}
	refs := []string{tagA + "@" + imgDigest, tagB + "@" + imgDigest, tagC + "@" + imgDigest}

	ref, err := sdkcore.NewQuery(c).Container().From(tagA).ImageRef(ctx)
	require.NoError(t, err)
	require.Equal(t, tagA+"@"+imgDigest, ref)

	for _, address := range []string{tagB, tagB + "@" + imgDigest, tagC} {
		// This session, and a new one that never named A.
		for _, client := range []*dagger.Client{c, connect(ctx, t)} {
			ref, err := sdkcore.NewQuery(client).Container().From(address).ImageRef(ctx)
			require.NoError(t, err, address)
			require.Contains(t, refs, ref, address)
		}
	}
}

func (ContainerSuite) TestInsecureRootCapabilites(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// This isn't exhaustive, but it's the major important ones. Being exhaustive
	// is trickier since the full list of caps is host dependent based on the kernel version.
	privilegedCaps := []string{
		"cap_sys_admin",
		"cap_net_admin",
		"cap_sys_module",
		"cap_sys_ptrace",
		"cap_sys_boot",
		"cap_sys_rawio",
		"cap_sys_resource",
	}

	for _, capSet := range []string{"CapPrm", "CapEff", "CapBnd"} {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "libcap"}).
			WithExec([]string{"sh", "-c", "capsh --decode=$(grep " + capSet + " /proc/self/status | awk '{print $2}')"}).
			Stdout(ctx)
		require.NoError(t, err)
		for _, privCap := range privilegedCaps {
			require.NotContains(t, out, privCap)
		}
	}

	for _, capSet := range []string{"CapPrm", "CapEff", "CapBnd", "CapInh", "CapAmb"} {
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "libcap"}).
			WithExec([]string{"sh", "-c", "capsh --decode=$(grep " + capSet + " /proc/self/status | awk '{print $2}')"}, sdkcore.ContainerWithExecOpts{
				InsecureRootCapabilities: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		for _, privCap := range privilegedCaps {
			require.Contains(t, out, privCap)
		}
	}
}

func (ContainerSuite) TestTransparentHugePages(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// The exec's mode, as PR_GET_THP_DISABLE reads it: 0 for huge pages
	// allowed, 3 for off except where the program asks (Linux 6.18+). Python
	// runs as a child of the shell, so this also checks the mode is inherited.
	mode := func(label string, opts ...sdkcore.ContainerWithExecOpts) string {
		out, err := sdkcore.NewQuery(c).Container().From(pythonImage).
			WithExec([]string{"sh", "-c", "python3 -c 'import ctypes; print(ctypes.CDLL(None).prctl(42, 0, 0, 0, 0))' # " + label}, opts...).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	release, err := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithExec([]string{"uname", "-r"}).
		Stdout(ctx)
	require.NoError(t, err)

	require.Equal(t, "0", mode("opted in", sdkcore.ContainerWithExecOpts{TransparentHugePages: true}))
	if kernelAtLeast(t, release, 6, 18) {
		require.Equal(t, "3", mode("default"))
	} else {
		// Older kernels lack the mode, and the engine leaves execs alone.
		require.Equal(t, "0", mode("default"))
	}

	// The setting isn't part of the exec's cache key: the same command with
	// and without it runs once.
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
		WithEnvVariable("RUN", rand.Text())
	cmd := []string{"cat", "/proc/sys/kernel/random/uuid"}
	first, err := ctr.WithExec(cmd, sdkcore.ContainerWithExecOpts{TransparentHugePages: true}).Stdout(ctx)
	require.NoError(t, err)
	second, err := ctr.WithExec(cmd).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

// kernelAtLeast reports whether a kernel release such as "7.0.0-1014-aws" is
// at least major.minor.
func kernelAtLeast(t testing.TB, release string, major, minor int) bool {
	var gotMajor, gotMinor int
	_, err := fmt.Sscanf(strings.TrimSpace(release), "%d.%d", &gotMajor, &gotMinor)
	require.NoError(t, err)
	return gotMajor > major || gotMajor == major && gotMinor >= minor
}

// An exec whose process the kernel's OOM killer killed fails with an error
// that says so, not only with its exit code.
func (ContainerSuite) TestExecOOMKilled(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().From(alpineImage)
	out, err := ctr.
		WithExec([]string{"sh", "-c", "test -f /sys/fs/cgroup/cgroup.controllers || echo no-cgroup-v2"}).
		Stdout(ctx)
	require.NoError(t, err)
	if strings.TrimSpace(out) == "no-cgroup-v2" {
		t.Skip("the engine's execs aren't on cgroup v2")
	}

	// Give a process a memory limit it exceeds, in a cgroup of its own below
	// the exec's. A cgroup with children can't hold processes, so the exec's
	// processes move to a sibling first.
	_, err = ctr.
		WithExec([]string{"sh", "-c", `
cd /sys/fs/cgroup
mkdir procs oom
for pid in $(cat cgroup.procs); do echo $pid > procs/cgroup.procs 2>/dev/null || :; done
set -e
echo +memory > cgroup.subtree_control
echo 16M > oom/memory.max
sh -c 'echo $$ > /sys/fs/cgroup/oom/cgroup.procs && exec tail /dev/zero'
`}, sdkcore.ContainerWithExecOpts{
			InsecureRootCapabilities: true,
		}).
		Sync(ctx)
	requireErrOut(t, err, "exit code: 137: out of memory")
}

func (ContainerSuite) TestInsecureRootCapabilitesWithService(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	middleware := func(ctr *sdkcore.Container) *sdkcore.Container {
		return ctr.WithMountedCache("/tmp", sdkcore.NewQuery(c).CacheVolume("share-tmp"))
	}

	// verify the root capabilities setting works by executing dockerd with it and
	// testing it can startup, create containers and bind mount from its filesystem to
	// them.
	randID := rand.Text()
	dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: "provisioner", version: "23.0.1", middleware: middleware})
	out, err := dockerc.
		WithExec([]string{"sh", "-e", "-c", strings.Join([]string{
			fmt.Sprintf("echo %s-from-outside > /tmp/from-outside", randID),
			"docker run --rm -v /tmp:/tmp alpine cat /tmp/from-outside",
			fmt.Sprintf("docker run --rm -v /tmp:/tmp alpine sh -c 'echo %s-from-inside > /tmp/from-inside'", randID),
			"cat /tmp/from-inside",
		}, "\n")}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%s-from-outside\n%s-from-inside\n", randID, randID), out)
}

func (ContainerSuite) TestWithMountedFileOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("simple file", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.WriteFile(filepath.Join(tmp, "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		file := sdkcore.NewQuery(c).Host().Directory(tmp).File("message.txt")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithMountedFile(name, file, sdkcore.ContainerWithMountedFileOpts{
				Owner: owner,
			})
		})
		testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
			return ctr.WithMountedFile(name, file, sdkcore.ContainerWithMountedFileOpts{
				InheritOwner: true,
			})
		})
	})

	t.Run("file from subdirectory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.Mkdir(filepath.Join(tmp, "subdir"), 0o755)
		require.NoError(t, err)

		err = os.WriteFile(filepath.Join(tmp, "subdir", "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		file := sdkcore.NewQuery(c).Host().Directory(tmp).Directory("subdir").File("message.txt")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithMountedFile(name, file, sdkcore.ContainerWithMountedFileOpts{
				Owner: owner,
			})
		})
	})
}

func (ContainerSuite) TestWithMountedDirectoryOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("simple directory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.WriteFile(filepath.Join(tmp, "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		dir := sdkcore.NewQuery(c).Host().Directory(tmp)

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithMountedDirectory(name, dir, sdkcore.ContainerWithMountedDirectoryOpts{
				Owner: owner,
			})
		})
		testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
			return ctr.WithMountedDirectory(name, dir, sdkcore.ContainerWithMountedDirectoryOpts{
				InheritOwner: true,
			})
		})
	})

	t.Run("subdirectory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.Mkdir(filepath.Join(tmp, "subdir"), 0o755)
		require.NoError(t, err)

		err = os.WriteFile(filepath.Join(tmp, "subdir", "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		dir := sdkcore.NewQuery(c).Host().Directory(tmp).Directory("subdir")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithMountedDirectory(name, dir, sdkcore.ContainerWithMountedDirectoryOpts{
				Owner: owner,
			})
		})
	})

	t.Run("permissions", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewDirectory("perms", sdkcore.DirectoryWithNewDirectoryOpts{
				Permissions: 0o745,
			}).
			WithNewFile("perms/foo", "whee", sdkcore.DirectoryWithNewFileOpts{
				Permissions: 0o645,
			}).
			Directory("perms")

		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"adduser", "-D", "inherituser"}).
			WithExec([]string{"adduser", "-u", "1234", "-D", "auser"}).
			WithExec([]string{"addgroup", "-g", "4321", "agroup"}).
			WithUser("inherituser").
			WithMountedDirectory("/data", dir, sdkcore.ContainerWithMountedDirectoryOpts{
				Owner: "auser:agroup",
			})

		out, err := ctr.WithExec([]string{"stat", "-c", "%a:%U:%G", "/data"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "745:auser:agroup\n", out)

		out, err = ctr.WithExec([]string{"stat", "-c", "%a:%U:%G", "/data/foo"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "645:auser:agroup\n", out)
	})
}

func (ContainerSuite) TestWithFileOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("simple file", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.WriteFile(filepath.Join(tmp, "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		file := sdkcore.NewQuery(c).Host().Directory(tmp).File("message.txt")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithFile(name, file, sdkcore.ContainerWithFileOpts{
				Owner: owner,
			})
		})
		testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
			return ctr.WithFile(name, file, sdkcore.ContainerWithFileOpts{
				InheritOwner: true,
			})
		})
	})

	t.Run("file from subdirectory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.Mkdir(filepath.Join(tmp, "subdir"), 0o755)
		require.NoError(t, err)

		err = os.WriteFile(filepath.Join(tmp, "subdir", "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		file := sdkcore.NewQuery(c).Host().Directory(tmp).Directory("subdir").File("message.txt")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithFile(name, file, sdkcore.ContainerWithFileOpts{
				Owner: owner,
			})
		})
	})
}

func (ContainerSuite) TestWithDirectoryOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("simple directory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.WriteFile(filepath.Join(tmp, "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		dir := sdkcore.NewQuery(c).Host().Directory(tmp)

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithDirectory(name, dir, sdkcore.ContainerWithDirectoryOpts{
				Owner: owner,
			})
		})
		testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
			return ctr.WithDirectory(name, dir, sdkcore.ContainerWithDirectoryOpts{
				InheritOwner: true,
			})
		})
	})

	t.Run("subdirectory", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()

		err := os.Mkdir(filepath.Join(tmp, "subdir"), 0o755)
		require.NoError(t, err)

		err = os.WriteFile(filepath.Join(tmp, "subdir", "message.txt"), []byte("hello world"), 0o600)
		require.NoError(t, err)

		dir := sdkcore.NewQuery(c).Host().Directory(tmp).Directory("subdir")

		testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
			return ctr.WithDirectory(name, dir, sdkcore.ContainerWithDirectoryOpts{
				Owner: owner,
			})
		})
	})
}

func (ContainerSuite) TestWithNewFileOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
		return ctr.WithNewFile(name, "", sdkcore.ContainerWithNewFileOpts{Owner: owner})
	})
	testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
		return ctr.WithNewFile(name, "", sdkcore.ContainerWithNewFileOpts{InheritOwner: true})
	})
}

func (ContainerSuite) TestWithMountedCacheOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	cache := sdkcore.NewQuery(c).CacheVolume("test")

	testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
		return ctr.WithMountedCache(name, cache, sdkcore.ContainerWithMountedCacheOpts{
			Owner: owner,
		})
	})
	testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
		return ctr.WithMountedCache(name, cache, sdkcore.ContainerWithMountedCacheOpts{
			InheritOwner: true,
		})
	})

	t.Run("permissions (empty)", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"adduser", "-D", "inherituser"}).
			WithExec([]string{"adduser", "-u", "1234", "-D", "auser"}).
			WithExec([]string{"addgroup", "-g", "4321", "agroup"}).
			WithUser("inherituser").
			WithMountedCache("/data", cache, sdkcore.ContainerWithMountedCacheOpts{
				Owner: "auser:agroup",
			})

		out, err := ctr.WithExec([]string{"stat", "-c", "%a:%U:%G", "/data"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "755:auser:agroup\n", out)
	})

	t.Run("permissions (source)", func(ctx context.Context, t *testctx.T) {
		dir := sdkcore.NewQuery(c).Directory().
			WithNewDirectory("perms", sdkcore.DirectoryWithNewDirectoryOpts{
				Permissions: 0o745,
			}).
			WithNewFile("perms/foo", "whee", sdkcore.DirectoryWithNewFileOpts{
				Permissions: 0o645,
			}).
			Directory("perms")

		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"adduser", "-D", "inherituser"}).
			WithExec([]string{"adduser", "-u", "1234", "-D", "auser"}).
			WithExec([]string{"addgroup", "-g", "4321", "agroup"}).
			WithUser("inherituser").
			WithMountedCache("/data", cache, sdkcore.ContainerWithMountedCacheOpts{
				Source: dir,
				Owner:  "auser:agroup",
			})

		out, err := ctr.WithExec([]string{"stat", "-c", "%a:%U:%G", "/data"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "745:auser:agroup\n", out)

		out, err = ctr.WithExec([]string{"stat", "-c", "%a:%U:%G", "/data/foo"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "645:auser:agroup\n", out)
	})
}

func (ContainerSuite) TestWithMountedSecretOwner(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	secret := sdkcore.NewQuery(c).SetSecret("test", "hunter2")

	testOwnership(t, c, func(ctr *sdkcore.Container, name string, owner string) *sdkcore.Container {
		return ctr.WithMountedSecret(name, secret, sdkcore.ContainerWithMountedSecretOpts{
			Owner: owner,
		})
	})
	testInheritOwnership(ctx, t, c, func(ctr *sdkcore.Container, name string) *sdkcore.Container {
		return ctr.WithMountedSecret(name, secret, sdkcore.ContainerWithMountedSecretOpts{
			InheritOwner: true,
		})
	})
}

func (ContainerSuite) TestParallelMutation(ctx context.Context, t *testctx.T) {
	res, err := testutil.Query[struct {
		Container struct {
			A struct {
				EnvVariable string
			}
			B string
		}
	}](t,
		`{
			container {
				a: withEnvVariable(name: "FOO", value: "BAR") {
					envVariable(name: "FOO")
				}
				b: envVariable(name: "FOO")
			}
		}`, nil)
	require.NoError(t, err)
	require.Equal(t, res.Container.A.EnvVariable, "BAR")
	require.Empty(t, res.Container.B, "BAR")
}

func (ContainerSuite) TestForceCompression(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		compression          sdkcore.ImageLayerCompression
		expectedOCIMediaType string
	}{
		{
			sdkcore.ImageLayerCompressionGzip,
			"application/vnd.oci.image.layer.v1.tar+gzip",
		},
		{
			sdkcore.ImageLayerCompressionZstd,
			"application/vnd.oci.image.layer.v1.tar+zstd",
		},
		{
			sdkcore.ImageLayerCompressionUncompressed,
			"application/vnd.oci.image.layer.v1.tar",
		},
		{
			sdkcore.ImageLayerCompressionEstargz,
			"application/vnd.oci.image.layer.v1.tar+gzip",
		},
	} {
		t.Run(string(tc.compression), func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			ref := registryRef("testcontainerpublishforcecompression" + strings.ToLower(string(tc.compression)))
			_, err := sdkcore.NewQuery(c).Container().
				From(alpineImage).
				Publish(ctx, ref, sdkcore.ContainerPublishOpts{
					ForcedCompression: tc.compression,
				})
			require.NoError(t, err)

			parsedRef, err := name.ParseReference(ref, name.Insecure)
			require.NoError(t, err)

			imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
			require.NoError(t, err)
			img, err := imgDesc.Image()
			require.NoError(t, err)
			layers, err := img.Layers()
			require.NoError(t, err)
			for _, layer := range layers {
				mediaType, err := layer.MediaType()
				require.NoError(t, err)
				require.EqualValues(t, tc.expectedOCIMediaType, mediaType)
			}

			tarPath := filepath.Join(t.TempDir(), "export.tar")
			_, err = sdkcore.NewQuery(c).Container().
				From(alpineImage).
				Export(ctx, tarPath, sdkcore.ContainerExportOpts{
					ForcedCompression: tc.compression,
				})
			require.NoError(t, err)

			// check that docker compatible manifest is present
			dockerManifestBytes := readTarFile(t, tarPath, "manifest.json")
			require.NotNil(t, dockerManifestBytes)

			indexBytes := readTarFile(t, tarPath, "index.json")
			var index ocispecs.Index
			require.NoError(t, json.Unmarshal(indexBytes, &index))

			manifestDigest := index.Manifests[0].Digest
			manifestBytes := readTarFile(t, tarPath, "blobs/sha256/"+manifestDigest.Encoded())
			var manifest ocispecs.Manifest
			require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
			for _, layer := range manifest.Layers {
				require.EqualValues(t, tc.expectedOCIMediaType, layer.MediaType)
			}
		})
	}
}

func (ContainerSuite) TestSourceDateEpoch(ctx context.Context, t *testctx.T) {
	// Each build's RUN creates /app/lib/a.txt with the same contents, but
	// gives it a different mtime and creates /app and /app/lib at the build's
	// wall-clock time, so the final layer differs between builds.
	const epoch = 1700000000
	dockerfile := `FROM ` + alpineImage + `
ARG NONCE
RUN mkdir -p /app/lib && echo hello > /app/lib/a.txt && touch -d "@$NONCE" /app/lib/a.txt
`
	build := func(c *dagger.Client, nonce string) *sdkcore.Container {
		return sdkcore.NewQuery(c).Directory().
			WithNewFile("Dockerfile", dockerfile).
			DockerBuild(sdkcore.DirectoryDockerBuildOpts{
				BuildArgs: []sdkcore.BuildArg{{Name: "NONCE", Value: nonce}},
			})
	}
	tarballImage := func(t *testctx.T, tarPath string) ([]digest.Digest, ocispecs.Image) {
		var index ocispecs.Index
		require.NoError(t, json.Unmarshal(readTarFile(t, tarPath, "index.json"), &index))
		var manifest ocispecs.Manifest
		require.NoError(t, json.Unmarshal(readTarFile(t, tarPath, "blobs/sha256/"+index.Manifests[0].Digest.Encoded()), &manifest))
		var config ocispecs.Image
		require.NoError(t, json.Unmarshal(readTarFile(t, tarPath, "blobs/sha256/"+manifest.Config.Digest.Encoded()), &config))
		layers := make([]digest.Digest, 0, len(manifest.Layers))
		for _, layer := range manifest.Layers {
			layers = append(layers, layer.Digest)
		}
		return layers, config
	}

	for _, tc := range []struct {
		name string
		// image exports ctr and returns its layer digests and image config
		image func(ctx context.Context, t *testctx.T, ctr *sdkcore.Container, sourceDateEpoch int) ([]digest.Digest, ocispecs.Image)
	}{
		{
			name: "asTarball",
			image: func(ctx context.Context, t *testctx.T, ctr *sdkcore.Container, sourceDateEpoch int) ([]digest.Digest, ocispecs.Image) {
				tarPath := filepath.Join(t.TempDir(), "image.tar")
				_, err := ctr.AsTarball(sdkcore.ContainerAsTarballOpts{SourceDateEpoch: sourceDateEpoch}).Export(ctx, tarPath)
				require.NoError(t, err)
				return tarballImage(t, tarPath)
			},
		},
		{
			name: "export",
			image: func(ctx context.Context, t *testctx.T, ctr *sdkcore.Container, sourceDateEpoch int) ([]digest.Digest, ocispecs.Image) {
				tarPath := filepath.Join(t.TempDir(), "image.tar")
				_, err := ctr.Export(ctx, tarPath, sdkcore.ContainerExportOpts{SourceDateEpoch: sourceDateEpoch})
				require.NoError(t, err)
				return tarballImage(t, tarPath)
			},
		},
		{
			name: "publish",
			image: func(ctx context.Context, t *testctx.T, ctr *sdkcore.Container, sourceDateEpoch int) ([]digest.Digest, ocispecs.Image) {
				ref, err := ctr.Publish(ctx, registryRef("container-source-date-epoch"), sdkcore.ContainerPublishOpts{SourceDateEpoch: sourceDateEpoch})
				require.NoError(t, err)
				parsedRef, err := name.ParseReference(ref, name.Insecure)
				require.NoError(t, err)
				imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
				require.NoError(t, err)
				img, err := imgDesc.Image()
				require.NoError(t, err)
				manifest, err := img.Manifest()
				require.NoError(t, err)
				rawConfig, err := img.RawConfigFile()
				require.NoError(t, err)
				var config ocispecs.Image
				require.NoError(t, json.Unmarshal(rawConfig, &config))
				layers := make([]digest.Digest, 0, len(manifest.Layers))
				for _, layer := range manifest.Layers {
					layers = append(layers, digest.Digest(layer.Digest.String()))
				}
				return layers, config
			},
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			// NONCE is the mtime RUN gives a.txt, later than epoch.
			now := time.Now().Unix()
			first := build(c, strconv.FormatInt(now+1, 10))
			second := build(c, strconv.FormatInt(now+2, 10))

			// Without sourceDateEpoch, the final layer differs between builds.
			firstLayers, _ := tc.image(ctx, t, first, 0)
			secondLayers, _ := tc.image(ctx, t, second, 0)
			require.NotEmpty(t, firstLayers)
			require.Len(t, secondLayers, len(firstLayers))
			require.NotEqual(t, firstLayers[len(firstLayers)-1], secondLayers[len(secondLayers)-1])

			// With it, both builds produce the same layers, and the image's
			// creation times are clamped to the epoch. (The configs still differ:
			// they record the NONCE build arg.)
			firstLayers, firstConfig := tc.image(ctx, t, first, epoch)
			secondLayers, secondConfig := tc.image(ctx, t, second, epoch)
			require.Equal(t, firstLayers, secondLayers)
			for _, config := range []ocispecs.Image{firstConfig, secondConfig} {
				require.NotNil(t, config.Created)
				require.Equal(t, int64(epoch), config.Created.Unix())
				require.NotEmpty(t, config.History)
				for _, h := range config.History {
					require.NotNil(t, h.Created)
					require.Equal(t, int64(epoch), h.Created.Unix())
				}
			}
		})
	}
}

func (ContainerSuite) TestMediaTypes(ctx context.Context, t *testctx.T) {
	for _, tc := range []struct {
		mediaTypes           sdkcore.ImageMediaTypes
		expectedOCIMediaType string
	}{
		{
			"", // use default
			"application/vnd.oci.image.layer.v1.tar+gzip",
		},
		{
			sdkcore.ImageMediaTypesOci,
			"application/vnd.oci.image.layer.v1.tar+gzip",
		},
		{
			sdkcore.ImageMediaTypesDocker,
			"application/vnd.docker.image.rootfs.diff.tar.gzip",
		},
	} {
		t.Run(string(tc.mediaTypes), func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			ref := registryRef("testcontainerpublishmediatypes" + strings.ToLower(string(tc.mediaTypes)))
			_, err := sdkcore.NewQuery(c).Container().
				From(alpineImage).
				Publish(ctx, ref, sdkcore.ContainerPublishOpts{
					MediaTypes: tc.mediaTypes,
				})
			require.NoError(t, err)

			parsedRef, err := name.ParseReference(ref, name.Insecure)
			require.NoError(t, err)

			imgDesc, err := remote.Get(parsedRef, remote.WithTransport(http.DefaultTransport))
			require.NoError(t, err)
			img, err := imgDesc.Image()
			require.NoError(t, err)
			layers, err := img.Layers()
			require.NoError(t, err)
			for _, layer := range layers {
				mediaType, err := layer.MediaType()
				require.NoError(t, err)
				require.EqualValues(t, tc.expectedOCIMediaType, mediaType)
			}

			for _, useAsTarball := range []bool{true, false} {
				t.Run(fmt.Sprintf("useAsTarball=%t", useAsTarball), func(ctx context.Context, t *testctx.T) {
					tarPath := filepath.Join(t.TempDir(), "export.tar")
					if useAsTarball {
						_, err := sdkcore.NewQuery(c).Container().
							From(alpineImage).
							AsTarball(sdkcore.ContainerAsTarballOpts{
								MediaTypes: tc.mediaTypes,
							}).
							Export(ctx, tarPath)
						require.NoError(t, err)
					} else {
						_, err := sdkcore.NewQuery(c).Container().
							From(alpineImage).
							Export(ctx, tarPath, sdkcore.ContainerExportOpts{
								MediaTypes: tc.mediaTypes,
							})
						require.NoError(t, err)
					}

					// check that docker compatible manifest is present
					dockerManifestBytes := readTarFile(t, tarPath, "manifest.json")
					require.NotNil(t, dockerManifestBytes)

					indexBytes := readTarFile(t, tarPath, "index.json")
					var index ocispecs.Index
					require.NoError(t, json.Unmarshal(indexBytes, &index))

					manifestDigest := index.Manifests[0].Digest
					manifestBytes := readTarFile(t, tarPath, "blobs/sha256/"+manifestDigest.Encoded())
					var manifest ocispecs.Manifest
					require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
					for _, layer := range manifest.Layers {
						require.EqualValues(t, tc.expectedOCIMediaType, layer.MediaType)
					}
				})
			}
		})
	}
}

func (ContainerSuite) TestFromMergesWithParent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	// Create a container with envs and pull alpine image on it
	testCtr := sdkcore.NewQuery(c).Container().
		WithEnvVariable("FOO", "BAR").
		WithEnvVariable("PATH", "/replace/me").
		WithLabel("moby.buildkit.frontend.caps", "replace-me").
		WithLabel("com.example.test-should-exist", "exist").
		WithExposedPort(5000).
		From("docker/dockerfile:1.5")

	envShouldExist, err := testCtr.EnvVariable(ctx, "FOO")
	require.NoError(t, err)
	require.Equal(t, "BAR", envShouldExist)

	envShouldBeReplaced, err := testCtr.EnvVariable(ctx, "PATH")
	require.NoError(t, err)
	require.Equal(t, "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", envShouldBeReplaced)

	labelShouldExist, err := testCtr.Label(ctx, "com.example.test-should-exist")
	require.NoError(t, err)
	require.Equal(t, "exist", labelShouldExist)

	existingLabelFromImageShouldExist, err := testCtr.Label(ctx, "moby.buildkit.frontend.network.none")
	require.NoError(t, err)
	require.Equal(t, "true", existingLabelFromImageShouldExist)

	labelShouldBeReplaced, err := testCtr.Label(ctx, "moby.buildkit.frontend.caps")
	require.NoError(t, err)
	require.Equal(t, "moby.buildkit.frontend.inputs,moby.buildkit.frontend.subrequests,moby.buildkit.frontend.contexts", labelShouldBeReplaced)

	ports, err := testCtr.ExposedPorts(ctx)
	require.NoError(t, err)

	port, err := ports[0].Port(ctx)
	require.NoError(t, err)
	require.Equal(t, 5000, port)
}

func (ContainerSuite) TestImageLoadCompatibility(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	for _, dockerVersion := range []string{"20.10", "23.0", "24.0"} {
		dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: t.Name(), version: dockerVersion})
		for _, mediaType := range []sdkcore.ImageMediaTypes{sdkcore.ImageMediaTypesOci, sdkcore.ImageMediaTypesDocker} {
			for _, compression := range []sdkcore.ImageLayerCompression{sdkcore.ImageLayerCompressionGzip, sdkcore.ImageLayerCompressionZstd, sdkcore.ImageLayerCompressionUncompressed} {
				t.Run(fmt.Sprintf("%s-%s-%s-%s", t.Name(), dockerVersion, mediaType, compression), func(ctx context.Context, t *testctx.T) {
					tmpdir := t.TempDir()
					tmpfile := filepath.Join(tmpdir, fmt.Sprintf("test-%s-%s-%s.tar", dockerVersion, mediaType, compression))
					_, err := sdkcore.NewQuery(c).Container().From(alpineImage).
						// we need a unique image, otherwise docker load skips it after the first tar load
						WithExec([]string{"sh", "-c", "echo '" + string(compression) + string(mediaType) + "' > /foo"}).
						Export(ctx, tmpfile, sdkcore.ContainerExportOpts{
							MediaTypes:        mediaType,
							ForcedCompression: compression,
						})
					require.NoError(t, err)

					ctr := dockerc.
						WithMountedFile(path.Join("/", path.Base(tmpfile)), sdkcore.NewQuery(c).Host().File(tmpfile)).
						WithExec([]string{"docker", "load", "-i", "/" + path.Base(tmpfile)})

					output, err := ctr.Stdout(ctx)
					if dockerVersion == "20.10" && compression == sdkcore.ImageLayerCompressionZstd {
						// zstd support in docker wasn't added until 23, so sanity check that it fails
						require.Error(t, err)
					} else {
						require.NoError(t, err)
						_, imageID, ok := strings.Cut(output, "sha256:")
						require.True(t, ok)
						imageID = strings.TrimSpace(imageID)

						_, err = ctr.WithExec([]string{"docker", "run", "--rm", imageID, "echo", "hello"}).Sync(ctx)
						require.NoError(t, err)
					}

					// also check that buildkit can load+run it too
					_, err = sdkcore.NewQuery(c).Container().
						Import(sdkcore.NewQuery(c).Host().File(tmpfile)).
						WithExec([]string{"echo", "hello"}).
						Sync(ctx)
					require.NoError(t, err)
				})
			}
		}
	}
}

func (ContainerSuite) TestWithMountedSecretMode(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	t.Cleanup(func() { c.Close() })

	secret := sdkcore.NewQuery(c).SetSecret("test", "secret")

	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithMountedSecret("/secret", secret, sdkcore.ContainerWithMountedSecretOpts{
		Mode:  0o666,
		Owner: "root:root",
	})

	perms, err := ctr.WithExec([]string{"sh", "-c", "stat /secret "}).Stdout(ctx)
	require.Contains(t, perms, "0666/-rw-rw-rw-")
	require.NoError(t, err)
}

func (ContainerSuite) TestNestedExec(ctx context.Context, t *testctx.T) {
	const nestingStatus = `if [ -n "$DAGGER_SESSION_PORT" ]; then echo enabled; else echo disabled; fi`

	t.Run("legacy", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		// Open a CLI session against the legacy API and assert the selected version.
		cli := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_VERSION", "v0.21.0")
		const query = `query($image: String!, $command: String!, $enabled: Boolean) {
			__schemaVersion
			container {
				from(address: $image) {
					withExec(args: ["sh", "-c", $command], experimentalPrivilegedNesting: $enabled) {
						stdout
					}
				}
			}
		}`
		for _, tc := range []struct {
			name    string
			enabled bool
			want    string
		}{
			{name: "default disabled", want: "disabled\n"},
			{name: "explicitly enabled", enabled: true, want: "enabled\n"},
		} {
			t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
				variables, err := json.Marshal(struct {
					Image   string `json:"image"`
					Command string `json:"command"`
					Enabled bool   `json:"enabled,omitempty"`
				}{alpineImage, nestingStatus, tc.enabled})
				require.NoError(t, err)
				out, err := cli.WithExec([]string{"dagger", "query", "--var-json", string(variables)}, sdkcore.ContainerWithExecOpts{Stdin: query}).Stdout(ctx)
				require.NoError(t, err)
				var res struct {
					Version   string `json:"__schemaVersion"`
					Container struct {
						From struct{ WithExec struct{ Stdout string } }
					}
				}
				require.NoError(t, json.Unmarshal([]byte(out), &res))
				require.Equal(t, "v0.21.0", res.Version)
				require.Equal(t, tc.want, res.Container.From.WithExec.Stdout)
			})
		}
	})

	for _, tc := range []struct {
		name                  string
		disableDaggerInDagger bool
		want                  string
	}{
		{name: "default enabled", want: "enabled\n"},
		{name: "nesting disabled", disableDaggerInDagger: true, want: "disabled\n"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
				WithExec([]string{"sh", "-c", nestingStatus}, sdkcore.ContainerWithExecOpts{
					DisableDaggerInDagger: tc.disableDaggerInDagger,
				}).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.want, out)
		})
	}

	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithNewFile("/query.graphql", `{ defaultPlatform }`). // arbitrary valid query
			WithExec([]string{"dagger", "query", "--doc", "/query.graphql"}).
			Sync(ctx)
		require.NoError(t, err)
	})

	t.Run("caching", func(ctx context.Context, t *testctx.T) {
		// This is regression test for a bug where nested exec cache keys were scoped to the dagql call ID digest
		// of the exec, which subtly resulted in content-based caching not working for nested execs.
		c1 := connect(ctx, t)
		c2 := connect(ctx, t)

		// write /tmpdir/a/f and /tmpdir/b/f
		tmpDir := t.TempDir()
		const subdirA = "a"
		const subdirB = "b"
		const subfileName = "f"
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, subdirA), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, subdirA, subfileName), []byte("1"), 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, subdirB), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, subdirB, subfileName), []byte("1"), 0o644))

		runCtrs := func(c *dagger.Client, dir *sdkcore.Directory, subdir string) string {
			t.Helper()
			out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
				WithDirectory("/mnt", dir.Directory(subdir)).
				WithExec([]string{"sh", "-c", "head -c 128 /dev/random | sha256sum"}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}

		hostDir1 := sdkcore.NewQuery(c1).Host().Directory(tmpDir)
		// run an exec that has /tmpdir/a/f included
		output1a := runCtrs(c1, hostDir1, subdirA)
		// run an exec that has /tmpdir/b/f included
		output1b := runCtrs(c1, hostDir1, subdirB)

		// these should be cached execs, since f is the same in both a and b
		require.Equal(t, output1a, output1b)

		// change /tmpdir/b/f
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, subdirB, subfileName), []byte("2"), 0o644))

		hostDir2 := sdkcore.NewQuery(c2).Host().Directory(tmpDir)
		// run an exec that has /tmpdir/a/f included
		output2a := runCtrs(c2, hostDir2, subdirA)
		// run an exec that has /tmpdir/b/f included
		output2b := runCtrs(c2, hostDir2, subdirB)
		// sanity check: those should be different execs, *not* cached because f changed between a and b
		require.NotEqual(t, output2a, output2b)

		// we only changed /tmpdir/b/f, so the execs that included /tmpdir/a/f should be cached across clients
		require.Equal(t, output1a, output2a)
		// and the execs that included /tmpdir/b/f should not be cached across clients since we modified that file
		require.NotEqual(t, output1b, output2b)
	})
}

// nestedMainClientCheck is a shell function that succeeds when a Dagger CLI
// started with the given client ID is the main client of a session:
// engine.clients lists exactly the main client of every session. A failed
// query exits the shell, so it can never count as "not a main client".
const nestedMainClientCheck = `isMain() {
	clients=$(DAGGER_SESSION_CLIENT_ID="$1" dagger query --doc /clients.graphql) || exit 1
	case "$clients" in *"\"$1\""*) return 0 ;; esac
	return 1
}`

func (ContainerSuite) TestNestedExecNewSession(ctx context.Context, t *testctx.T) {
	base := func(c *dagger.Client) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithNewFile("/clients.graphql", `{ engine { clients } }`)
	}

	t.Run("env", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		out, err := base(c).
			WithExec([]string{"sh", "-c", `echo "engine=${DAGGER_ENGINE%%:*} port=${DAGGER_SESSION_PORT:-} token=${DAGGER_SESSION_TOKEN:+set} nested=${_DAGGER_NESTED_CLIENT_ID:-}"`},
				sdkcore.ContainerWithExecOpts{DaggerInDaggerNewSession: true}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "engine=tcp port= token= nested=\n", out)
	})

	t.Run("each client is a new session", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := base(c).
			WithEnvVariable("ID1", rand.Text()).
			WithEnvVariable("ID2", rand.Text()).
			WithEnvVariable("ID3", rand.Text()).
			WithEnvVariable("ID4", rand.Text()).
			WithEnvVariable("ID5", rand.Text())

		// Two clients one after the other, then two at once.
		_, err := ctr.WithExec([]string{"sh", "-ec", nestedMainClientCheck + `
			isMain "$ID1"
			isMain "$ID2"
			isMain "$ID3" & a=$!
			isMain "$ID4" & b=$!
			wait "$a"
			wait "$b"
		`}, sdkcore.ContainerWithExecOpts{DaggerInDaggerNewSession: true}).Sync(ctx)
		require.NoError(t, err)

		// By default the same CLI joins the caller's session as a nested
		// client, which is not a session's main client.
		out, err := ctr.WithExec([]string{"sh", "-c", nestedMainClientCheck + `
			if isMain "$ID5"; then echo main; else echo nested; fi
		`}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "nested\n", out)
	})

	t.Run("conflicts with disableDaggerInDagger", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		_, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"true"}, sdkcore.ContainerWithExecOpts{
				DisableDaggerInDagger:    true,
				DaggerInDaggerNewSession: true,
			}).
			Sync(ctx)
		requireErrOut(t, err, `cannot set both "disableDaggerInDagger" and "daggerInDaggerNewSession"`)
	})
}

func (ContainerSuite) TestEmptyExecDiff(ctx context.Context, t *testctx.T) {
	// if an exec makes no changes, the diff should be empty, including of files
	// mounted in by the engine like the init/resolv.conf/etc.

	c := connect(ctx, t)

	base := sdkcore.NewQuery(c).Container().From(alpineImage)
	ents, err := base.Rootfs().Diff(base.WithExec([]string{"true"}).Rootfs()).Entries(ctx)
	require.NoError(t, err)
	require.Len(t, ents, 0)
}

func (ContainerSuite) TestExecExpect(ctx context.Context, t *testctx.T) {
	t.Run("any", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 0"], expect: ANY) {
						exitCode
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.Container.From.WithExec.ExitCode)

		res, err = testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 1"], expect: ANY) {
						exitCode
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, 1, res.Container.From.WithExec.ExitCode)
	})

	t.Run("success", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 0"], expect: SUCCESS) {
						exitCode
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, 0, res.Container.From.WithExec.ExitCode)

		_, err = testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 1"], expect: SUCCESS) {
						exitCode
					}
				}
			}
		}`, nil)
		requireErrOut(t, err, "exit code: 1")
	})

	t.Run("failure", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)

		_, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 0"], expect: FAILURE) {
						exitCode
					}
				}
			}
		}`, nil)
		requireErrOut(t, err, "exit code: 0")

		res, err := testutil.QueryWithClient[struct {
			Container struct {
				From struct {
					WithExec struct {
						ExitCode int
					}
				}
			}
		}](c, t,
			`{
			container {
				from(address: "`+alpineImage+`") {
					withExec(args: ["sh", "-c", "exit 1"], expect: FAILURE) {
						exitCode
					}
				}
			}
		}`, nil)
		require.NoError(t, err)
		require.Equal(t, 1, res.Container.From.WithExec.ExitCode)
	})
}

func (ContainerSuite) TestEnvExpand(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("env variable is expanded in WithNewFile", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithNewFile("${foo}.txt", "contents in foo file", sdkcore.ContainerWithNewFileOpts{Expand: true}).
			File("bar.txt").Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in WithFile", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithFile(
				"${foo}.txt", sdkcore.NewQuery(c).Directory().WithNewFile("/foo.txt", "contents in foo file").File("/foo.txt"), sdkcore.ContainerWithFileOpts{Expand: true},
			).
			File("bar.txt").Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in WithDirectory", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithDirectory(
				"/some-path/${foo}", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file"), sdkcore.ContainerWithDirectoryOpts{Expand: true},
			).
			Directory("/some-path/bar", sdkcore.ContainerDirectoryOpts{Expand: true}).
			File("some-file.txt").
			Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in Directory", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithDirectory(
				"/some-path/bar", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file"),
			).
			Directory("/some-path/${foo}", sdkcore.ContainerDirectoryOpts{Expand: true}).
			File("some-file.txt").
			Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in File", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithDirectory(
				"/some-path/bar", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file"),
				sdkcore.ContainerWithDirectoryOpts{Expand: true},
			).
			File("/some-path/${foo}/some-file.txt", sdkcore.ContainerFileOpts{Expand: true}).
			Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in WithMountedDirectory", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithMountedDirectory(
				"/some-path/${foo}", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file"), sdkcore.ContainerWithMountedDirectoryOpts{Expand: true},
			).
			File("/some-path/bar/some-file.txt", sdkcore.ContainerFileOpts{Expand: true}).
			Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in WithMountedFile", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithMountedFile(
				"/some-path/${foo}/some-file.txt", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file").File("/some-file.txt"), sdkcore.ContainerWithMountedFileOpts{Expand: true},
			).
			File("/some-path/bar/some-file.txt").Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "contents in foo file", output)
	})

	t.Run("env variable is expanded in WithoutDirectory", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithExec([]string{"mkdir", "-p", "/some-path/bar"}).
			WithoutDirectory(
				"/some-path/${foo}",
				sdkcore.ContainerWithoutDirectoryOpts{Expand: true},
			).
			WithExec([]string{"ls", "/some-path/bar"}).Stdout(ctx)

		requireErrOut(t, err, "ls: /some-path/bar: No such file or directory")
	})

	t.Run("env variable is expanded in WithoutFile", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithFile(
				"/some-path/bar/some-file.txt", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file").File("/some-file.txt"),
			).
			WithoutFile("/some-path/${foo}/some-file.txt", sdkcore.ContainerWithoutFileOpts{Expand: true}).
			WithExec([]string{"ls", "/some-path/bar/some-file.txt"}).Stdout(ctx)

		requireErrOut(t, err, "ls: /some-path/bar/some-file.txt: No such file or directory")
	})

	t.Run("env variable is expanded in WithoutFiles", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithFile(
				"/some-path/bar/some-file.txt", sdkcore.NewQuery(c).Directory().WithNewFile("/some-file.txt", "contents in foo file").File("/some-file.txt"),
			).
			WithoutFiles([]string{"/some-path/${foo}/some-file.txt"}, sdkcore.ContainerWithoutFilesOpts{Expand: true}).
			WithExec([]string{"ls", "/some-path/bar/some-file.txt"}).Stdout(ctx)

		requireErrOut(t, err, "ls: /some-path/bar/some-file.txt: No such file or directory")
	})

	t.Run("env variable is expanded in WithExec", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithExec([]string{"echo", `/some-arg/${foo}`}, sdkcore.ContainerWithExecOpts{Expand: true}).
			Stdout(ctx)

		require.NoError(t, err)
		require.Equal(t, "/some-arg/bar\n", output)
	})

	t.Run("env variable is expanded in WithExec RedirectStdout", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("OUT", "/tmp/out").
			WithEnvVariable("ERR", "/tmp/err").
			WithExec([]string{"sh", "-c", "echo hello; echo goodbye >/dev/stderr"}, sdkcore.ContainerWithExecOpts{
				Expand:         true,
				RedirectStdout: "${OUT}",
				RedirectStderr: "${ERR}",
			})

		stdout, err := ctr.File("/tmp/out").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello\n", stdout)

		stderr, err := ctr.File("/tmp/err").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "goodbye\n", stderr)
	})

	t.Run("env variable is expanded in WithExec RedirectStdin", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("IN", "/tmp/input.txt").
			WithNewFile("/tmp/input.txt", "hello from stdin\n").
			WithExec([]string{"cat"}, sdkcore.ContainerWithExecOpts{
				Expand:         true,
				RedirectStdin:  "${IN}",
				RedirectStdout: "/tmp/out",
			})

		stdout, err := ctr.File("/tmp/out").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello from stdin\n", stdout)
	})

	t.Run("env variable is expanded in WithoutMount", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithMountedDirectory("/mnt/bar", sdkcore.NewQuery(c).Directory().WithNewDirectory("/foo")).
			WithoutMount("/mnt/${foo}", sdkcore.ContainerWithoutMountOpts{Expand: true}).
			WithExec([]string{"ls", `/mnt/bar`}).
			Stdout(ctx)

		require.Error(t, err)
		requireErrOut(t, err, "ls: /mnt/bar: No such file or directory")
	})

	t.Run("env variable is expanded in WithUnixSocket", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()
		sock := filepath.Join(tmp, "test.sock")

		l, err := net.Listen("unix", sock)
		require.NoError(t, err)

		defer l.Close()

		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithUnixSocket("/opt/${foo}.sock", sdkcore.NewQuery(c).Host().UnixSocket(sock), sdkcore.ContainerWithUnixSocketOpts{Expand: true}).
			WithExec([]string{"ls", `/opt/bar.sock`}).
			Stdout(ctx)

		require.NoError(t, err)
		require.Equal(t, "/opt/bar.sock\n", output)
	})

	t.Run("env variable is expanded in WithoutUnixSocket", func(ctx context.Context, t *testctx.T) {
		tmp := t.TempDir()
		sock := filepath.Join(tmp, "test.sock")

		l, err := net.Listen("unix", sock)
		require.NoError(t, err)

		defer l.Close()

		_, err = sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithUnixSocket("/opt/bar.sock", sdkcore.NewQuery(c).Host().UnixSocket(sock)).
			WithoutUnixSocket("/opt/${foo}.sock", sdkcore.ContainerWithoutUnixSocketOpts{Expand: true}).
			WithExec([]string{"ls", `/opt/bar.sock`}).
			Stdout(ctx)

		require.Error(t, err)
		requireErrOut(t, err, "ls: /opt/bar.sock: No such file or directory")
	})

	t.Run("env variable is expanded in WithMountedSecret", func(ctx context.Context, t *testctx.T) {
		// Generate 512000 random bytes (non UTF-8)
		// This is our current limit: secrets break at 512001 bytes
		data := make([]byte, 512000)
		_, err := rand.Read(data)
		if err != nil {
			panic(err)
		}

		// Compute the MD5 hash of the data
		hash := md5.Sum(data)
		hashStr := hex.EncodeToString(hash[:])

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "some-file"), data, 0o600))

		secret := sdkcore.NewQuery(c).Secret("file://" + filepath.Join(dir, "some-file"))
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("foo", "bar").
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithMountedSecret(
				"/${foo}.mysecret",
				secret,
				sdkcore.ContainerWithMountedSecretOpts{Expand: true},
			).
			WithExec([]string{"md5sum", "/bar.mysecret"}).
			Stdout(ctx)

		require.NoError(t, err)
		// Extract the MD5 hash from the command output
		hashStrCmd := strings.Split(output, " ")[0]
		require.Equal(t, hashStr, hashStrCmd)
	})

	t.Run("using secret variable with expand returns error", func(ctx context.Context, t *testctx.T) {
		secret := sdkcore.NewQuery(c).SetSecret("gitea-token", "password2")
		_, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("CACHEBUST", rand.Text()).
			WithSecretVariable("GITEA_TOKEN", secret).
			WithExec([]string{"sh", "-c", "test ${GITEA_TOKEN} = \"password\""}, sdkcore.ContainerWithExecOpts{Expand: true}).
			Sync(ctx)

		requireErrOut(t, err, "expand cannot be used with secret env variable \"GITEA_TOKEN\"")
	})

	t.Run("env variable is expanded in Export", func(ctx context.Context, t *testctx.T) {
		wd := t.TempDir()

		c := connect(ctx, t, dagger.WithWorkdir(wd))

		entrypoint := []string{"sh", "-c", "im-a-entrypoint"}
		ctr := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithEntrypoint(entrypoint)

		actual, err := ctr.
			WithEnvVariable("foo", "bar").
			Export(ctx, "./${foo}.tar", sdkcore.ContainerExportOpts{Expand: true})
		require.NoError(t, err)
		require.Equal(t, filepath.Join(wd, "./bar.tar"), actual)

		stat, err := os.Stat(filepath.Join(wd, "./bar.tar"))
		require.NoError(t, err)
		require.NotZero(t, stat.Size())
		require.EqualValues(t, 0o600, stat.Mode().Perm())

		entries := tarEntries(t, filepath.Join(wd, "./bar.tar"))
		require.Contains(t, entries, "oci-layout")
		require.Contains(t, entries, "index.json")
		require.Contains(t, entries, "manifest.json")
	})

	t.Run("env variable is expanded in WithSymlink", func(ctx context.Context, t *testctx.T) {
		output, err := sdkcore.NewQuery(c).Container().
			From("alpine:latest").
			WithEnvVariable("a", "alpha").
			WithEnvVariable("b", "bravo").
			WithNewFile("bravo.txt", "phonetic data").
			WithSymlink("${b}.txt", "${a}.txt", sdkcore.ContainerWithSymlinkOpts{Expand: true}).
			File("alpha.txt").Contents(ctx)

		require.NoError(t, err)
		require.Equal(t, "phonetic data", output)
	})

	t.Run("env variable is expanded in Exists", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithEnvVariable("foo", "bar").
			WithNewFile("/bar.txt", "contents")

		exists, err := ctr.Exists(ctx, "/${foo}.txt", sdkcore.ContainerExistsOpts{Expand: true})
		require.NoError(t, err)
		require.True(t, exists)

		notExists, err := ctr.Exists(ctx, "/${foo}-missing.txt", sdkcore.ContainerExistsOpts{Expand: true})
		require.NoError(t, err)
		require.False(t, notExists)
	})
}

func (ContainerSuite) TestExecInit(ctx context.Context, t *testctx.T) {
	t.Run("automatic init", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"ps", "-o", "pid,comm"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "1 .init")
	})

	t.Run("automatic init in dockerfile build", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("Dockerfile",
				`FROM `+alpineImage+`
RUN sh -c 'ps -o pid,comm > /output.txt'
`)
		out, err := dir.DockerBuild().File("output.txt").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "1 .init")
	})

	t.Run("disable automatic init", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		out, err := sdkcore.NewQuery(c).Container().From(alpineImage).
			WithExec([]string{"ps", "-o", "pid,comm"}, sdkcore.ContainerWithExecOpts{
				NoInit: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "1 ps")
	})

	t.Run("disable automatic init in dockerfile build", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		dir := sdkcore.NewQuery(c).Directory().
			WithNewFile("Dockerfile",
				`FROM `+alpineImage+`
RUN sh -c 'ps -o pid,comm > /output.txt'
`)
		out, err := dir.DockerBuild(sdkcore.DirectoryDockerBuildOpts{
			NoInit: true,
		}).File("output.txt").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "1 ps")
	})
}

func (ContainerSuite) TestContainerAsService(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	maingo := `package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"
)

func main() {
	http.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "args: %s", strings.Join(os.Args, ","))
	})

	fmt.Println(http.ListenAndServe(":8080", nil))
}`
	buildctr := sdkcore.NewQuery(c).Container().
		From(golangImage).
		WithWorkdir("/work").
		WithNewFile("/work/main.go", maingo).
		WithExec([]string{"go", "build", "-o=app", "main.go"})

	binctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithFile("/bin/app", buildctr.File("/work/app")).
		WithEntrypoint([]string{"/bin/app", "via-entrypoint"}).
		WithDefaultArgs([]string{"/bin/app", "via-default-args"}).
		WithExposedPort(8080)

	curlctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", "apk add curl"})

	t.Run("use default args and entrypoint by default", func(ctx context.Context, t *testctx.T) {
		// create new container with default values
		defaultBin := sdkcore.NewQuery(c).Container().Import(binctr.AsTarball())

		// NOTE: when doing an Import (or container.From), the ports show up under the image config; but
		// do not _actually_ get setup under the container -- this is similar to a Dockerfile's EXPOSE keyword
		// which is merely a _suggestion_ rather than exposing the ports when running the container.
		// TODO: maybe re-evaluate this choice? It's difficult to say what the expected behaviour should be.
		// but for now we will keep it to match what Dockerfiles do with EXPOSE vs docker run --expose.
		exposedPorts, err := defaultBin.ExposedPorts(ctx)
		require.NoError(t, err)
		require.Len(t, exposedPorts, 1)

		port, err := exposedPorts[0].Port(ctx)
		require.NoError(t, err)
		require.Equal(t, port, 8080)

		// as a result of the above image config vs container.Ports distinction, we must re-expose
		// these ports in order to have a healthcheck setup; otherwise there's a race condition
		// where the curl command might run before the server has started up.
		defaultBin = defaultBin.WithExposedPort(8080)

		output, err := curlctr.
			WithServiceBinding("myapp", defaultBin.AsService()).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "args: /bin/app,via-entrypoint,/bin/app,via-default-args", output)
	})

	t.Run("can override default args", func(ctx context.Context, t *testctx.T) {
		withargsOverwritten := binctr.
			AsService(sdkcore.ContainerAsServiceOpts{Args: []string{"sh", "-c", "/bin/app via-service-override"}})

		output, err := curlctr.
			WithServiceBinding("myapp", withargsOverwritten).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "args: /bin/app,via-service-override", output)
	})

	t.Run("can enable entrypoint", func(ctx context.Context, t *testctx.T) {
		withargsOverwritten := binctr.
			AsService(sdkcore.ContainerAsServiceOpts{
				UseEntrypoint: true,
			})

		output, err := curlctr.
			WithServiceBinding("myapp", withargsOverwritten).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "args: /bin/app,via-entrypoint,/bin/app,via-default-args", output)
	})

	t.Run("use both args and entrypoint", func(ctx context.Context, t *testctx.T) {
		withargsOverwritten := binctr.
			AsService(sdkcore.ContainerAsServiceOpts{
				UseEntrypoint: true,
				Args:          []string{"/bin/app via-service-override"},
			})

		output, err := curlctr.
			WithServiceBinding("myapp", withargsOverwritten).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "args: /bin/app,via-entrypoint,/bin/app via-service-override", output)
	})

	t.Run("error when no cmd and entrypoint is set", func(ctx context.Context, t *testctx.T) {
		withargsOverwritten := binctr.
			WithoutEntrypoint().
			WithoutDefaultArgs().
			AsService()

		_, err := curlctr.
			WithServiceBinding("myapp", withargsOverwritten).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), core.ErrNoSvcCommand.Error())
	})
	t.Run("default args no entrypoint", func(ctx context.Context, t *testctx.T) {
		withargsOverwritten := binctr.
			WithDefaultArgs([]string{"sh", "-c", "/bin/app via-override-args"}).
			AsService()

		output, err := curlctr.
			WithServiceBinding("myapp", withargsOverwritten).
			WithExec([]string{"sh", "-c", "curl -vXGET 'http://myapp:8080/hello'"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "args: /bin/app,via-override-args", output)
	})
}

func (ContainerSuite) TestSymlink(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	t.Run("symlink can be created", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithWorkdir("/test").
			WithNewFile("f", "data").
			WithSymlink("f", "my-symlink")

		_, err := ctr.WithExec([]string{"test", "-L", "/test/my-symlink"}).Stdout(ctx)
		require.NoError(t, err)
	})

	t.Run("symlink can be created above working dir", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithNewFile("f", "data").
			WithWorkdir("/test").
			WithSymlink("../f", "my-symlink")

		_, err := ctr.WithExec([]string{"test", "-L", "/test/my-symlink"}).Stdout(ctx)
		require.NoError(t, err)
	})

	t.Run("symlink can be created to root", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithNewFile("f", "data").
			WithSymlink("/", "/sub/my-symlink")

		content, err := ctr.File("/sub/my-symlink/f").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", content)
	})

	t.Run("symlink can be created to directory above working dir", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithNewFile("other-dir/sub/f", "data").
			WithWorkdir("/test").
			WithSymlink("../other-dir/sub/", "my-symlink")

		content, err := ctr.File("/test/my-symlink/f").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", content)
	})

	t.Run("symlink can be used to read data", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithWorkdir("/test").
			WithNewFile("f", "data").
			WithSymlink("f", "my-symlink")

		content, err := ctr.File("my-symlink").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", content)
	})

	t.Run("symlink work with mounted directory", func(ctx context.Context, t *testctx.T) {
		d := sdkcore.NewQuery(c).Directory().WithNewFile("f", "data")
		d2 := sdkcore.NewQuery(c).Directory().WithNewFile("f", "otherdata")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/mnt", d).
			WithMountedDirectory("/mnt-to-other-dir", d2).
			WithSymlink("f", "/mnt/my-symlink")

		_, err := ctr.WithExec([]string{"test", "-L", "/mnt/my-symlink"}).Stdout(ctx)
		require.NoError(t, err)

		// make sure the other mount wasn't changed
		_, err = ctr.File("/mnt-to-other-dir/my-symlink").Sync(ctx)
		require.ErrorContains(t, err, "/mnt-to-other-dir/my-symlink: no such file or directory")

		content, err := ctr.File("/mnt/my-symlink").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", content)
	})

	t.Run("symlink work with mounted directory with workdir set", func(ctx context.Context, t *testctx.T) {
		d := sdkcore.NewQuery(c).Directory().WithNewFile("sub/submarine/f", "data")

		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithMountedDirectory("/mnt", d).
			WithWorkdir("/mnt/sub").
			WithSymlink("f", "submarine/my-symlink")

		content, err := ctr.File("/mnt/sub/submarine/my-symlink").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", content)
	})

	t.Run("symlink cant escape root fs", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithNewFile("some-file", "data").
			WithSymlink("some-file", "../../../../../../../../../../../../../../../this-should-be-in-the-root-fs")

		entries, err := ctr.Rootfs().Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "this-should-be-in-the-root-fs")

		s, err := ctr.File("this-should-be-in-the-root-fs").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	t.Run("symlink cant target above root fs", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithSymlink("../../../../../../../../../../../../../../..", "escape").
			WithNewFile("escape/some-file", "data")

		s, err := ctr.File("some-file").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "data", s)
	})

	t.Run("symlink cant follow other symlink above root fs", func(ctx context.Context, t *testctx.T) {
		ctr := sdkcore.NewQuery(c).Container().
			From(alpineImage).
			WithSymlink("/root", "escape").
			WithSymlink("_", "escape/foo/bar")

		entries, err := ctr.Directory("root/foo").Entries(ctx)
		require.NoError(t, err)
		require.Contains(t, entries, "bar")
	})

	t.Run("symlink works with scratch container", func(ctx context.Context, t *testctx.T) {
		_, err := sdkcore.NewQuery(c).Container().
			WithSymlink("doesnt-matter", "symlink").
			Sync(ctx)
		require.NoError(t, err)
	})
}

func (ContainerSuite) TestSymlinkCaching(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out1, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithSymlink("bar", "foo").
		WithExec([]string{"sh", "-c", "head -c 99 /dev/random | base64 -w0"}).
		Stdout(ctx)

	require.NoError(t, err)
	require.Len(t, out1, 132) // test that 99 chars were randomly produced, this accounts for 4/3 times base64 bloat

	out2, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithSymlink("bar", "foo").
		WithExec([]string{"sh", "-c", "head -c 99 /dev/random | base64 -w0"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, out1, out2)

	out3, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithSymlink("barf", "oo"). // Note the args here are different, and should bust the cache
		WithExec([]string{"sh", "-c", "head -c 99 /dev/random | base64 -w0"}).
		Stdout(ctx)
	require.NoError(t, err)
	require.NotEqual(t, out1, out3) // make sure the call to read from /dev/random was re-run
	require.Len(t, out3, 132)
}

func (ContainerSuite) TestSaveHostDocker(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: "provisioner"})
	dockerc, err := dockerLoadEngine(ctx, c, dockerc, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	dockerc = dockerc.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-image://registry.dagger.io/engine:dev?container=dagger.test&port=1234").
		WithExec([]string{"dagger", "core", "version"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true})

	t.Run("docker-image driver", func(ctx context.Context, t *testctx.T) {
		imageName := "foobar:" + rand.Text()
		_, err := dockerc.WithExec([]string{"dagger", "script", "-c", `container | from "alpine" | with-exec touch,foo | export-image "` + imageName + `"`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).Sync(ctx)
		require.NoError(t, err)

		_, err = dockerc.WithExec([]string{"docker", "inspect", imageName}).Sync(ctx)
		require.NoError(t, err)

		out, err := dockerc.WithExec([]string{"docker", "run", imageName, "ls", "/foo"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})

	t.Run("docker-container driver", func(ctx context.Context, t *testctx.T) {
		alt := dockerc.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-container://dagger.test")

		imageName := "foobar:" + rand.Text()
		_, err := alt.WithExec([]string{"dagger", "script", "-c", `container | from "alpine" | with-exec touch,foo | export-image "` + imageName + `"`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).Sync(ctx)
		require.NoError(t, err)

		_, err = alt.WithExec([]string{"docker", "inspect", imageName}).Sync(ctx)
		require.NoError(t, err)

		out, err := alt.WithExec([]string{"docker", "run", imageName, "ls", "/foo"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})

	t.Run("tcp driver", func(ctx context.Context, t *testctx.T) {
		alt := dockerc.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://docker:1234")

		imageName := "foobar:" + rand.Text()
		_, err := alt.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_IMAGESTORE", "docker-image").
			WithExec([]string{"dagger", "script", "-c", `container | from "alpine" | with-exec touch,foo | export-image "` + imageName + `"`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Sync(ctx)
		require.NoError(t, err)

		_, err = alt.WithExec([]string{"docker", "inspect", imageName}).Sync(ctx)
		require.NoError(t, err)

		out, err := alt.WithExec([]string{"docker", "run", imageName, "ls", "/foo"}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})
}

func (ContainerSuite) TestSaveHostContainerd(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nerdctl := nerdctlSetup(ctx, t, c, containerSetupOpts{
		name:    "save-host-containerd",
		version: "v2.1.2",
		// Increase GC pressure so content the export writes without a lease
		// is likely to be deleted before the image record that references it
		// is created.
		middleware: func(ctr *sdkcore.Container) *sdkcore.Container {
			return ctr.WithExec([]string{"sh", "-c", `cat >> /etc/containerd/config.toml <<'EOF'

[plugins."io.containerd.gc.v1.scheduler"]
  pause_threshold = 0.5
  mutation_threshold = 1
  schedule_delay = "0s"
  startup_delay = "0s"
EOF`})
		},
	})
	nerdctl, err := nerdctlLoadEngine(ctx, c, nerdctl, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	nerdctl = nerdctl.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "image+nerdctl://registry.dagger.io/engine:dev?container=dagger.test&port=1234").
		WithExec([]string{"dagger", "core", "version"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true, InsecureRootCapabilities: true})

	t.Run("tcp driver", func(ctx context.Context, t *testctx.T) {
		alt := nerdctl.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://containerd:1234")

		imageName := "foobar:" + rand.Text()
		_, err := alt.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_IMAGESTORE", "containerd").
			WithExec([]string{"dagger", "script", "-c", `container | from "alpine" | with-exec touch,foo | export-image "` + imageName + `"`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Sync(ctx)
		require.NoError(t, err)

		_, err = alt.WithExec([]string{"nerdctl", "inspect", imageName}).Sync(ctx)
		require.NoError(t, err)

		// Check the exit status, not the output: nerdctl run returns when the
		// container exits without waiting for its stdout to be copied, so a
		// short-lived container's output can be lost.
		_, err = alt.WithExec([]string{"nerdctl", "run", imageName, "test", "-f", "/foo"}, sdkcore.ContainerWithExecOpts{
			InsecureRootCapabilities: true,
		}).Sync(ctx)
		require.NoError(t, err)
	})
}

func (ContainerSuite) TestLoadHostDocker(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: "provisioner"})
	dockerc, err := dockerLoadEngine(ctx, c, dockerc, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	dockerc = dockerc.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-image://registry.dagger.io/engine:dev?container=dagger.test&port=1234").
		WithExec([]string{"dagger", "core", "version"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true})

	t.Run("docker-image driver", func(ctx context.Context, t *testctx.T) {
		imageName := "foobar:" + rand.Text()
		_, err := dockerc.WithExec([]string{"docker", "build", "-t", imageName, "-"}, sdkcore.ContainerWithExecOpts{Stdin: "FROM alpine\nRUN touch /foo\n"}).Sync(ctx)
		require.NoError(t, err)

		out, err := dockerc.WithExec([]string{"dagger", "script", "-c", `host | container-image ` + imageName + ` | with-exec ls,/foo | stdout`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})

	t.Run("docker-container driver", func(ctx context.Context, t *testctx.T) {
		alt := dockerc.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-container://dagger.test")

		imageName := "foobar:" + rand.Text()
		_, err := dockerc.WithExec([]string{"docker", "build", "-t", imageName, "-"}, sdkcore.ContainerWithExecOpts{Stdin: "FROM alpine\nRUN touch /foo\n"}).Sync(ctx)
		require.NoError(t, err)

		out, err := alt.WithExec([]string{"dagger", "script", "-c", `host | container-image ` + imageName + ` | with-exec ls,/foo | stdout`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})

	t.Run("tcp driver", func(ctx context.Context, t *testctx.T) {
		alt := dockerc.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://docker:1234")

		imageName := "foobar:" + rand.Text()
		_, err := dockerc.WithExec([]string{"docker", "build", "-t", imageName, "-"}, sdkcore.ContainerWithExecOpts{Stdin: "FROM alpine\nRUN touch /foo\n"}).Sync(ctx)
		require.NoError(t, err)

		out, err := alt.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_IMAGESTORE", "docker-image").
			WithExec([]string{"dagger", "script", "-c", `host | container-image ` + imageName + ` | with-exec ls,/foo | stdout`}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/foo\n", out)
	})
}

func (ContainerSuite) TestLoadHostContainerd(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	nerdctl := nerdctlSetup(ctx, t, c, containerSetupOpts{name: "load-host-containerd", version: "v2.1.2"})
	nerdctl, err := nerdctlLoadEngine(ctx, c, nerdctl, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	nerdctl = nerdctl.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithSymlink("/usr/local/bin/nerdctl", "/usr/local/bin/docker").
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-image://registry.dagger.io/engine:dev?container=dagger.test&port=1234").
		WithExec([]string{"dagger", "core", "version"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true, InsecureRootCapabilities: true}).
		WithoutFile("/usr/local/bin/docker")

	t.Run("tcp driver", func(ctx context.Context, t *testctx.T) {
		alt := nerdctl.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://containerd:1234")

		imageName := "foobar:" + rand.Text()
		_, err := alt.WithExec([]string{"nerdctl", "pull", "alpine"}).Sync(ctx)
		require.NoError(t, err)

		_, err = alt.
			// HACK: buildkit isn't distributed in the nerdctl image we use, so
			// just tag the image instead of building it
			// WithExec([]string{"nerdctl", "build", "-t", imageName, "-"}, sdkcore.ContainerWithExecOpts{Stdin: "FROM alpine\nRUN touch /foo\n"}).
			WithExec([]string{"nerdctl", "pull", "alpine"}).
			WithExec([]string{"nerdctl", "tag", "alpine", imageName}).
			Sync(ctx)
		require.NoError(t, err)

		out, err := alt.
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_IMAGESTORE", "containerd").
			WithExec([]string{"dagger", "script", "-c", `host | container-image ` + imageName + ` | with-exec ls,/etc/fstab | stdout`}, sdkcore.ContainerWithExecOpts{
				DisableDaggerInDagger:    true,
				InsecureRootCapabilities: true,
			}).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "/etc/fstab\n", out)
	})
}

func (ContainerSuite) TestLoadSaveNone(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: "provisioner"})
	dockerc, err := dockerLoadEngine(ctx, c, dockerc, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	dockerc = dockerc.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-image://registry.dagger.io/engine:dev?container=dagger.test&port=1234").
		WithExec([]string{"dagger", "core", "version"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true})

	alt := dockerc.
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "tcp://docker:1234")

	imageName := "foobar:" + rand.Text()
	out, err := alt.WithExec([]string{
		"dagger", "script", "-c",
		`container | from "alpine" | with-exec touch,foo | export-image "` + imageName + `"`,
	}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true, Expect: sdkcore.ReturnTypeFailure}).
		Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "client has no supported api for loading image")

	out, err = dockerc.WithExec([]string{"docker", "inspect", imageName}, sdkcore.ContainerWithExecOpts{Expect: sdkcore.ReturnTypeFailure}).Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, strings.ToLower(out), "no such object")

	out, err = alt.WithExec([]string{
		"dagger", "script", "-c",
		`host | container-image ` + imageName + ` | with-exec echo,foo | stdout`,
	}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true, Expect: sdkcore.ReturnTypeFailure}).
		Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "client has no supported api for loading image")
}

func (ContainerSuite) TestSaveInNested(ctx context.Context, t *testctx.T) {
	// this shouldn't be possible! we shouldn't allow access to the external client.
	c := connect(ctx, t)
	dockerc := dockerSetup(ctx, t, c, containerSetupOpts{name: "provisioner"})
	dockerc, err := dockerLoadEngine(ctx, c, dockerc, "registry.dagger.io/engine:dev")
	require.NoError(t, err)

	dockerc = dockerc.
		WithMountedFile("/bin/dagger", daggerCliFile(t, c)).
		WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", "docker-image://registry.dagger.io/engine:dev")

	out, err := dockerc.
		With(withModuleFixture(t, c, "/src/test", "go/container-save-nested")).
		WithWorkdir("/src/test").
		WithExec([]string{"dagger", "call", "-m", ".", "try"}, sdkcore.ContainerWithExecOpts{DisableDaggerInDagger: true, Expect: sdkcore.ReturnTypeFailure}).
		Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "client has no supported api for loading image")

	out, err = dockerc.WithExec([]string{"docker", "inspect", "foobar:latest"}, sdkcore.ContainerWithExecOpts{Expect: sdkcore.ReturnTypeFailure}).Stderr(ctx)
	require.NoError(t, err)
	require.Contains(t, strings.ToLower(out), "no such object")
}

func (ContainerSuite) TestExists(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/sub").
		WithNewFile("subdir/data", "contents")
	exists, err := ctr.Exists(ctx, "subdir/data")
	require.NoError(t, err)
	require.Equal(t, true, exists)
}

func (ContainerSuite) TestStat(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithWorkdir("/sub").
		WithNewFile("subdir/data", "contents")
	stat, err := ctr.Stat(ctx, "subdir/data")
	require.NoError(t, err)
	require.NotNil(t, stat)

	fileType, err := stat.FileType(ctx)
	require.NoError(t, err)
	require.Equal(t, sdkcore.FileTypeRegularType, fileType)

	fileSize, err := stat.Size(ctx)
	require.NoError(t, err)
	require.Equal(t, 8, fileSize)
}

func (ContainerSuite) TestStatWithMountedDir(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	d := sdkcore.NewQuery(c).Directory().WithNewFile("the-file", "the data")
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/mnt", d)
	stat, err := ctr.Stat(ctx, "/mnt/the-file")
	require.NoError(t, err)
	require.NotNil(t, stat)

	fileType, err := stat.FileType(ctx)
	require.NoError(t, err)
	require.Equal(t, sdkcore.FileTypeRegularType, fileType)

	fileSize, err := stat.Size(ctx)
	require.NoError(t, err)
	require.Equal(t, 8, fileSize)
}

func (ContainerSuite) TestStatWithMountedFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	f := sdkcore.NewQuery(c).Directory().WithNewFile("the-file", "the data").File("the-file")
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedFile("/mnt-file", f)
	stat, err := ctr.Stat(ctx, "/mnt-file")
	require.NoError(t, err)
	require.NotNil(t, stat)

	fileType, err := stat.FileType(ctx)
	require.NoError(t, err)
	require.Equal(t, sdkcore.FileTypeRegularType, fileType)

	fileSize, err := stat.Size(ctx)
	require.NoError(t, err)
	require.Equal(t, 8, fileSize)
}

func (ContainerSuite) TestWithoutFileOnMountedFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	f1 := sdkcore.NewQuery(c).File("f", "1")
	f2 := sdkcore.NewQuery(c).File("f", "2")
	ents, err := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithFile("/mnt/f", f1).
		WithMountedFile("/mnt/f", f2).
		WithoutFile("/mnt/f").
		Directory("/mnt").
		Entries(ctx)
	require.NoError(t, err)
	require.Empty(t, ents)
}

func (ContainerSuite) TestWithFileOnMountedFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	d := sdkcore.NewQuery(c).Directory().WithNewFile("f1", "1").WithNewFile("f2", "2")
	f3 := sdkcore.NewQuery(c).File("f3", "3")
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithMountedDirectory("/mnt", d).
		WithMountedFile("/mnt/f2", f3)

	f1Contents, err := ctr.File("/mnt/f1").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "1", f1Contents)

	f2Contents, err := ctr.File("/mnt/f2").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "3", f2Contents)

	f4 := sdkcore.NewQuery(c).File("f4", "4")

	f2Contents, err = ctr.WithFile("/mnt/f2", f4).File("/mnt/f2").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, "4", f2Contents)
}

func (ContainerSuite) TestFileCaching(ctx context.Context, t *testctx.T) {
	theTest := func(ctx context.Context, t *testctx.T, fileSelector func(*dagger.Client, string) *sdkcore.File) {
		t.Helper()

		dir := t.TempDir()
		fileData := rand.Text()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "rand1"), []byte(fileData), 0o600))

		// This tests three back-to-back runs, using different clients, to test that caching works.
		// The first and second run should be the same (i.e. the second should be cached), then the third test
		// should be different (i.e. not cached)

		fn := func() (string, string, error) {
			c := connect(ctx, t)
			// Keep each session open until test cleanup so automatic pruning can't
			// evict the producer result between these cross-client cache checks.

			// This is used to test selecting a file different way, e.g. sdkcore.NewQuery(c).Host().File() vs sdkcore.NewQuery(c).Host().Directory().File()
			// has no effect on the expected caching behavior
			f := fileSelector(c, dir)

			out, err := sdkcore.NewQuery(c).Container().
				From(alpineImage).
				WithFile("the-file", f).
				WithExec([]string{"sh", "-c", "cat the-file && echo -n : && head -c 99 /dev/random | base64 -w0"}).
				Stdout(ctx)
			if err != nil {
				return "", "", err
			}

			fileData, randData, ok := strings.Cut(out, ":")
			if !ok {
				return "", "", fmt.Errorf("failed to cut %s", out)
			}
			require.Len(t, randData, 132) // test that 99 chars were randomly produced, this accounts for 4/3 times base64 bloat
			return fileData, randData, nil
		}

		fileData1, randData1, err := fn()
		require.NoError(t, err)
		require.Equal(t, fileData, fileData1)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "this-is-not-used"), []byte(rand.Text()), 0o600))

		fileData2, randData2, err := fn()
		require.NoError(t, err)
		require.Equal(t, fileData, fileData2)
		require.Equal(t, randData1, randData2, "command was re-executed when it should have been cached")

		// change the used file, to ensure it busts the cache
		newFileData := rand.Text()
		require.NotEqual(t, fileData, newFileData)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "rand1"), []byte(newFileData), 0o600))

		fileData3, randData3, err := fn()
		require.NoError(t, err)
		require.NotEqual(t, randData1, randData3, "execution was cached when it should have been re-run")
		require.Equal(t, newFileData, fileData3)
	}

	t.Run("use file directly", func(ctx context.Context, t *testctx.T) {
		theTest(ctx, t, func(c *dagger.Client, dir string) *sdkcore.File {
			return sdkcore.NewQuery(c).Host().File(filepath.Join(dir, "rand1"))
		})
	})
	t.Run("use file via directory", func(ctx context.Context, t *testctx.T) {
		theTest(ctx, t, func(c *dagger.Client, dir string) *sdkcore.File {
			return sdkcore.NewQuery(c).Host().Directory(dir).File("rand1")
		})
	})
	t.Run("use file via filter", func(ctx context.Context, t *testctx.T) {
		theTest(ctx, t, func(c *dagger.Client, dir string) *sdkcore.File {
			return sdkcore.NewQuery(c).Host().Directory(dir).Filter(sdkcore.DirectoryFilterOpts{
				Exclude: []string{"this-shouldnt-change-anything"},
			}).File("rand1")
		})
	})
}

// Selecting a file or defining a service must not run container commands.
// See https://github.com/dagger/dagger/issues/14283.
func (ContainerSuite) TestFileAndServiceDoNotRunExec(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithExec([]string{"sh", "-c", "exit 1"})

	file := ctr.Rootfs().File("etc/os-release")
	_, err := file.ID(ctx)
	require.NoError(t, err)

	svc := ctr.AsService(sdkcore.ContainerAsServiceOpts{Args: []string{"sleep", "infinity"}})
	_, err = svc.ID(ctx)
	require.NoError(t, err)

	// The command runs when the file is read.
	_, err = file.Contents(ctx)
	require.ErrorContains(t, err, "exit code: 1")
}

func (ContainerSuite) TestContainerCaching(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().From(alpineImage).WithNewFile("file", "data")

	var err error
	testRefs := make([]string, 2)
	pushedRefs := make([]string, 2)
	for i := 0; i < 2; i++ {
		testRefs[i] = registryRef("container-caching")
		pushedRefs[i], err = ctr.Publish(ctx, testRefs[i])
		require.NoError(t, err)
	}

	require.NotEqual(t, testRefs[0], testRefs[1])
	require.NotEqual(t, pushedRefs[0], pushedRefs[1])

	output := make([]string, 2)
	for i := 0; i < 2; i++ {
		output[i], err = sdkcore.NewQuery(c).Container().From(testRefs[i]).
			WithExec([]string{"sh", "-c", "head -c 99 /dev/random | base64 -w0"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Len(t, output[i], 132) // test that 99 chars were randomly produced, this accounts for 4/3 times base64 bloat
	}

	require.Equal(t, output[0], output[1], "container exec was not cached")
}

// test for https://github.com/dagger/dagger/issues/8955
func (ContainerSuite) TestWithMountedDirectoryCaching(ctx context.Context, t *testctx.T) {
	wd := t.TempDir()

	// Note: this bug is particularly nasty, running a command such as `head -c 128 /dev/random | sha256sum > some-file`
	// will not work -- it will be executed twice; however, the data from the first run is returned in both cases.
	// Instead we use a unix socket to count how many times it is connected to (which corresponds to each time WithExec is executed.

	sock := filepath.Join(wd, "test.sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	defer l.Close()

	var numConnections atomic.Uint32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				// The listener closes when the test ends; without returning,
				// this loop would spin for the rest of the test binary's life.
				return
			}
			t.Logf("New connection from %s\n", conn.RemoteAddr().String())
			numConnections.Add(1)
			conn.Close()
		}
	}()

	// This single buster value is shared between the two clients
	buster := rand.Text()

	getContainer := func(c *dagger.Client) *sdkcore.Container {
		return sdkcore.NewQuery(c).Container().From(alpineImage).
			WithUnixSocket("testsock", sdkcore.NewQuery(c).Host().UnixSocket(sock)).
			WithMountedDirectory("/src", sdkcore.NewQuery(c).Host().Directory(".")).
			WithExec([]string{"sh", "-c", fmt.Sprintf("echo %s | nc local:/testsock", buster)})
	}

	c1 := connect(ctx, t, dagger.WithWorkdir(wd))
	_, err = getContainer(c1).Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, c1.Close())

	c2 := connect(ctx, t, dagger.WithWorkdir(wd))
	_, err = getContainer(c2).
		WithExec([]string{"true"}). // Note this second WithExec triggers the original netcat withExec command to re-execute, when it should be cached
		Sync(ctx)
	require.NoError(t, err)
	require.NoError(t, c2.Close())

	require.Equal(t, 1, int(numConnections.Load()), "socket should be accessed exactly once")
}

func (ContainerSuite) TestHealthcheckIsPublished(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDockerHealthcheck([]string{"sh", "-c", "date --iso-8601=seconds > /tmp/healthcheck.log"}, sdkcore.ContainerWithDockerHealthcheckOpts{
			Interval:      "25s",
			Timeout:       "31s",
			StartPeriod:   "1m",
			StartInterval: "4s",
			Retries:       8,
		})

	testRef := registryRef("healthcheck-publish")
	pushedRef, err := ctr.Publish(ctx, testRef)
	require.NoError(t, err)
	require.NotEqual(t, testRef, pushedRef)
	require.Contains(t, pushedRef, "@sha256:")

	pulledCtr := sdkcore.NewQuery(c).Container().From(pushedRef)
	configuredHealthcheck, err := pulledCtr.DockerHealthcheck(ctx)
	require.NoError(t, err)
	require.NotNil(t, configuredHealthcheck)

	healthcheckArgs, err := configuredHealthcheck.Args(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"sh", "-c", "date --iso-8601=seconds > /tmp/healthcheck.log"}, healthcheckArgs)

	healthcheckInterval, err := configuredHealthcheck.Interval(ctx)
	require.NoError(t, err)
	require.Equal(t, "25s", healthcheckInterval)

	healthcheckTimeout, err := configuredHealthcheck.Timeout(ctx)
	require.NoError(t, err)
	require.Equal(t, "31s", healthcheckTimeout)

	healthcheckStartPeriod, err := configuredHealthcheck.StartPeriod(ctx)
	require.NoError(t, err)
	require.Equal(t, "1m0s", healthcheckStartPeriod)

	healthcheckStartInterval, err := configuredHealthcheck.StartInterval(ctx)
	require.NoError(t, err)
	require.Equal(t, "4s", healthcheckStartInterval)

	healthcheckRetries, err := configuredHealthcheck.Retries(ctx)
	require.NoError(t, err)
	require.Equal(t, 8, healthcheckRetries)
}

func (ContainerSuite) TestHealthcheckDefaults(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDockerHealthcheck([]string{"/this-will-fail-and-thats-ok"})

	configuredHealthcheck, err := ctr.DockerHealthcheck(ctx)
	require.NoError(t, err)
	require.NotNil(t, configuredHealthcheck)

	healthcheckArgs, err := configuredHealthcheck.Args(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"/this-will-fail-and-thats-ok"}, healthcheckArgs)

	healthcheckShell, err := configuredHealthcheck.Shell(ctx)
	require.NoError(t, err)
	require.False(t, healthcheckShell)

	healthcheckInterval, err := configuredHealthcheck.Interval(ctx)
	require.NoError(t, err)
	require.Equal(t, "0s", healthcheckInterval)

	healthcheckTimeout, err := configuredHealthcheck.Timeout(ctx)
	require.NoError(t, err)
	require.Equal(t, "0s", healthcheckTimeout)

	healthcheckStartPeriod, err := configuredHealthcheck.StartPeriod(ctx)
	require.NoError(t, err)
	require.Equal(t, "0s", healthcheckStartPeriod)

	healthcheckStartInterval, err := configuredHealthcheck.StartInterval(ctx)
	require.NoError(t, err)
	require.Equal(t, "0s", healthcheckStartInterval)

	healthcheckRetries, err := configuredHealthcheck.Retries(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, healthcheckRetries)
}

func (ContainerSuite) TestHealthcheckIsExported(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	imagePath := filepath.Join(t.TempDir(), rand.Text()+".tar")
	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDockerHealthcheck([]string{"sh", "-c", "echo ok"})

	actual, err := ctr.Export(ctx, imagePath)
	require.NoError(t, err)
	require.Equal(t, imagePath, actual)

	dockerManifestBytes := readTarFile(t, imagePath, "manifest.json")
	var dockerManifest []struct {
		Config string
	}
	require.NoError(t, json.Unmarshal(dockerManifestBytes, &dockerManifest))
	require.Len(t, dockerManifest, 1)

	configBytes := readTarFile(t, imagePath, dockerManifest[0].Config)
	var img struct {
		Config struct {
			Healthcheck *struct {
				Test []string `json:"Test"`
			} `json:"Healthcheck"`
		} `json:"config"`
	}
	require.NoError(t, json.Unmarshal(configBytes, &img))
	require.NotNil(t, img.Config.Healthcheck)
	require.Equal(t, []string{"CMD", "sh", "-c", "echo ok"}, img.Config.Healthcheck.Test)
}

func (ContainerSuite) TestWithoutHealthcheck(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithDockerHealthcheck([]string{"/waiter-check-please"}).
		WithoutDockerHealthcheck()

	configuredHealthcheck, err := ctr.DockerHealthcheck(ctx)
	require.NoError(t, err)
	require.Nil(t, configuredHealthcheck)
}

func (ContainerSuite) TestManifest(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage)

	// Assert that the manifest can be exported.
	manifestFile := ctr.Manifest()
	require.NotEmpty(t, manifestFile)

	manifestContent, err := manifestFile.Contents(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, manifestContent)

	// Assert that the manifest is valid.
	var manifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal([]byte(manifestContent), &manifest))

	// Assert that the manifest matches that of the full export, indicating parity.
	tarPath := filepath.Join(t.TempDir(), "export.tar")
	_, err = ctr.Export(ctx, tarPath)
	require.NoError(t, err)

	dockerManifestBytes := readTarFile(t, tarPath, "manifest.json")
	require.NotNil(t, dockerManifestBytes)

	indexBytes := readTarFile(t, tarPath, "index.json")
	var index ocispecs.Index
	require.NoError(t, json.Unmarshal(indexBytes, &index))
	require.NotEmpty(t, index.Manifests)

	exportedManifestDigest := index.Manifests[0].Digest
	exportedManifestBytes := readTarFile(t, tarPath, "blobs/sha256/"+exportedManifestDigest.Encoded())
	var exportedManifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal(exportedManifestBytes, &exportedManifest))

	require.Equal(t, exportedManifest, manifest)
}

func (ContainerSuite) TestLayer(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage)

	// Note that the manifest's ForcedCompression must match the layer's,
	// else the layer will not be found in the Container nor in its export.
	for _, forcedCompression := range []sdkcore.ImageLayerCompression{
		sdkcore.ImageLayerCompressionUncompressed,
		sdkcore.ImageLayerCompressionGzip,
		sdkcore.ImageLayerCompressionZstd,
	} {
		t.Run(fmt.Sprintf("forcedCompression=%q", forcedCompression), func(ctx context.Context, t *testctx.T) {
			manifestFile := ctr.Manifest(sdkcore.ContainerManifestOpts{
				ForcedCompression: forcedCompression,
			})
			require.NotEmpty(t, manifestFile)

			manifestContents, err := manifestFile.Contents(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, manifestContents)

			var manifest ocispecs.Manifest
			require.NoError(t, json.Unmarshal([]byte(manifestContents), &manifest))
			require.NotEmpty(t, manifest)

			// Assert that the config layer can be exported.
			require.NotEmpty(t, manifest.Config)
			require.NotEmpty(t, manifest.Config.Digest)
			configFile := ctr.Layer(manifest.Config.Digest.String())
			require.NotEmpty(t, configFile)
			configName, err := configFile.Name(ctx)
			require.NoError(t, err)
			require.Equal(t, manifest.Config.Digest.Encoded()+".json", configName)

			// Assert that the config layer is valid and has some of the expected contents.
			configContents, err := configFile.Contents(ctx)
			require.NoError(t, err)
			var image ocispecs.Image
			require.NoError(t, json.Unmarshal([]byte(configContents), &image))
			require.NotEmpty(t, image)
			cmd, err := ctr.DefaultArgs(ctx)
			require.NoError(t, err)
			require.Equal(t, cmd, image.Config.Cmd)

			// Assert that a layer with the digest indicated by the manifest can be exported.
			// Alpine has one layer as of writing.
			require.NotEmpty(t, manifest.Layers)
			layer := manifest.Layers[0]
			require.NotEmpty(t, layer.Digest)
			layerFile := ctr.Layer(layer.Digest.String(), sdkcore.ContainerLayerOpts{
				ForcedCompression: forcedCompression,
			})
			require.NotEmpty(t, layerFile)
			layerName, err := layerFile.Name(ctx)
			require.NoError(t, err)
			switch forcedCompression {
			case sdkcore.ImageLayerCompressionUncompressed:
				require.Equal(t, layer.Digest.Encoded()+".tar", layerName)
			case sdkcore.ImageLayerCompressionGzip:
				require.Equal(t, layer.Digest.Encoded()+".tar.gz", layerName)
			case sdkcore.ImageLayerCompressionZstd:
				require.Equal(t, layer.Digest.Encoded()+".tar.zst", layerName)
			}

			// Assert that the layer has the expected size.
			layerFileSize, err := layerFile.Size(ctx)
			require.NoError(t, err)
			require.Equal(t, layer.Size, int64(layerFileSize))

			// Assert that the layer has some of the expected contents.
			// Only do this for Uncompressed for compatibility with the existing [tarEntries] helper.
			if forcedCompression == sdkcore.ImageLayerCompressionUncompressed {
				base, err := layerFile.Name(ctx)
				require.NoError(t, err)
				layerFileDir, err := layerFile.Export(ctx, t.TempDir(), sdkcore.FileExportOpts{
					AllowParentDirPath: true,
				})
				layerFilePath := filepath.Join(layerFileDir, base)
				require.NoError(t, err)
				entries := tarEntries(t, layerFilePath)
				for _, entry := range []string{
					"etc/os-release",
					"bin/busybox",
				} {
					require.Contains(t, entries, entry)
				}
			}

			// Assert that the layer also appears in the full export, indicating parity.
			tarPath := filepath.Join(t.TempDir(), "export.tar")
			_, err = ctr.Export(ctx, tarPath, sdkcore.ContainerExportOpts{
				ForcedCompression: forcedCompression,
			})
			require.NoError(t, err)
			exportedLayerBytes := readTarFile(t, tarPath, "blobs/sha256/"+layer.Digest.Encoded())
			require.Len(t, exportedLayerBytes, layerFileSize)
		})
	}

	defaultManifestContents, err := ctr.Manifest().Contents(ctx)
	require.NoError(t, err)
	var defaultManifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal([]byte(defaultManifestContents), &defaultManifest))
	require.NotEmpty(t, defaultManifest.Layers)
	defaultLayer := defaultManifest.Layers[0]
	defaultLayerName, err := ctr.Layer(defaultLayer.Digest.String()).Name(ctx)
	require.NoError(t, err)
	switch defaultLayer.MediaType {
	case ocispecs.MediaTypeImageLayer:
		require.Equal(t, defaultLayer.Digest.Encoded()+".tar", defaultLayerName)
	case ocispecs.MediaTypeImageLayerGzip:
		require.Equal(t, defaultLayer.Digest.Encoded()+".tar.gz", defaultLayerName)
	case ocispecs.MediaTypeImageLayerZstd:
		require.Equal(t, defaultLayer.Digest.Encoded()+".tar.zst", defaultLayerName)
	default:
		require.Equal(t, defaultLayer.Digest.Encoded(), defaultLayerName)
	}
}

func (ContainerSuite) TestLayerLargerThanFileContentsLimit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{
			"sh",
			"-c",
			fmt.Sprintf("head -c %d /dev/zero > /large.bin", engineutil.MaxFileContentsSize+1),
		})

	manifestContents, err := ctr.Manifest(sdkcore.ContainerManifestOpts{
		ForcedCompression: sdkcore.ImageLayerCompressionUncompressed,
	}).Contents(ctx)
	require.NoError(t, err)

	var manifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal([]byte(manifestContents), &manifest))
	require.NotEmpty(t, manifest.Layers)
	layer := manifest.Layers[len(manifest.Layers)-1]
	require.Greater(t, layer.Size, int64(engineutil.MaxFileContentsSize))

	layerFile := ctr.Layer(layer.Digest.String(), sdkcore.ContainerLayerOpts{
		ForcedCompression: sdkcore.ImageLayerCompressionUncompressed,
	})
	layerFileSize, err := layerFile.Size(ctx)
	require.NoError(t, err)
	require.Equal(t, layer.Size, int64(layerFileSize))

	exportPath := filepath.Join(t.TempDir(), "layer.tar")
	_, err = layerFile.Export(ctx, exportPath)
	require.NoError(t, err)

	exported, err := os.Open(exportPath)
	require.NoError(t, err)
	defer exported.Close()

	hash := sha256.New()
	_, err = io.Copy(hash, exported)
	require.NoError(t, err)
	require.Equal(t, layer.Digest.Encoded(), hex.EncodeToString(hash.Sum(nil)))
}

func (ContainerSuite) TestLayersConcurrent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := sdkcore.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"sh", "-c", "echo one > /one"}).
		WithExec([]string{"sh", "-c", "echo two > /two"})

	manifestContents, err := ctr.Manifest(sdkcore.ContainerManifestOpts{
		ForcedCompression: sdkcore.ImageLayerCompressionGzip,
	}).Contents(ctx)
	require.NoError(t, err)

	var manifest ocispecs.Manifest
	require.NoError(t, json.Unmarshal([]byte(manifestContents), &manifest))
	descriptors := make([]ocispecs.Descriptor, 0, len(manifest.Layers)+1)
	descriptors = append(descriptors, manifest.Layers...)
	descriptors = append(descriptors, manifest.Config)
	require.Greater(t, len(descriptors), 2)

	sizes := make([]int, len(descriptors))
	eg, egctx := errgroup.WithContext(ctx)
	for i, desc := range descriptors {
		i, desc := i, desc
		eg.Go(func() error {
			var err error
			sizes[i], err = ctr.Layer(desc.Digest.String(), sdkcore.ContainerLayerOpts{
				ForcedCompression: sdkcore.ImageLayerCompressionGzip,
			}).Size(egctx)
			return err
		})
	}
	require.NoError(t, eg.Wait())

	for i, desc := range descriptors {
		require.Equal(t, desc.Size, int64(sizes[i]))
	}
}
