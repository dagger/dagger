package core

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
)

// A call's span reports the complete parts of its result, and on an engine
// with the remote cache their sizes, as it ends (CacheDecision.ResultState,
// which reads them with Cache.spanPartKeysAndSizes). BenchmarkSpanPartRead
// times that read, once for each row it makes, of a call's result of each
// kind of value:
//
//   - File, Directory and Container values on real snapshots, which describe
//     their own parts;
//   - SDKConfig, a family with no parts, as most of a session's records
//     (modules, functions, types) are, with a payload of about 7 KB.
//
// With remote=true the cache has the remote cache's bridge attached, so the
// read takes each part's size from its snapshot, as an engine with the remote
// cache does; with remote=false it reads the parts alone. The benchmark
// reports, for the read alone and without what it takes to make the row:
// read-us, read-B and read-allocs for its time, bytes allocated and
// allocations, and parts and sizes for what it returned. Each iteration reads
// a row of its own, so the benchmark takes a few seconds, and -benchtime=500x
// fixes the rows to read.
func BenchmarkSpanPartRead(b *testing.B) {
	for _, kind := range []string{"File", "Directory", "Container", "NoParts"} {
		for _, remote := range []bool{true, false} {
			b.Run(fmt.Sprintf("%s/remote=%t", kind, remote), func(b *testing.B) {
				store := testutil.NewStore(b)
				ctx, cache, srv := transferCache(b, store, "", "a")
				srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*SDKConfig]{}))
				if remote {
					_, _, err := cache.AttachRemoteCacheBridge()
					require.NoError(b, err)
				}
				platform := Platform{OS: "linux", Architecture: "amd64"}
				newDir := func(ref bkcache.ImmutableRef) *Directory {
					dir := &Directory{Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]), Platform: platform}
					dir.SetPath("/")
					dir.SetSnapshot(ref)
					return dir
				}
				// The values of every row share a few snapshots, a chain of two
				// layers each, as the values of a session's calls share theirs.
				var snapshots, sources []bkcache.ImmutableRef
				for i := range 4 {
					base, _ := store.Build(b, nil, fmt.Sprintf("base-%d.txt", i), strings.Repeat("base\n", 1000))
					top, _ := store.Build(b, base, fmt.Sprintf("top-%d.txt", i), strings.Repeat("top\n", 1000))
					src, _ := store.Build(b, nil, fmt.Sprintf("src-%d/main.go", i), "package main")
					snapshots, sources = append(snapshots, top), append(sources, src)
				}
				config := map[string]any{}
				for i := range 60 {
					config[fmt.Sprintf("setting-%02d", i)] = strings.Repeat(fmt.Sprintf("value-%02d ", i), 12)
				}
				newValue := func(i int) dagql.Typed {
					ref, src := snapshots[i%len(snapshots)], sources[i%len(sources)]
					switch kind {
					case "File":
						file := &File{File: new(LazyAccessor[string, *File]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]), Platform: platform}
						file.File.setValue(fmt.Sprintf("/top-%d.txt", i%len(snapshots)))
						file.Snapshot.setValue(ref)
						return file
					case "Directory":
						return newDir(ref)
					case "Container":
						ctr := NewContainer(platform)
						ctr.FS.setValue(newDir(ref))
						srcMount := new(LazyAccessor[*Directory, *Container])
						srcMount.setValue(newDir(src))
						ctr.Mounts = ContainerMounts{{Target: "/src", DirectorySource: srcMount}}
						ctr.Config.WorkingDir = "/src"
						for e := range 12 {
							ctr.Config.Env = append(ctr.Config.Env, fmt.Sprintf("VAR_%d=/go/pkg/mod/github.com/dagger/dagger@v0.0.0-%d", e, e))
						}
						return ctr
					default:
						return &SDKConfig{Source: "github.com/acme/sdk", Config: config}
					}
				}

				var elapsed time.Duration
				var allocated, mallocs uint64
				var parts, sizes int
				for i := 0; i < b.N; i++ {
					value := newValue(i)
					frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: fmt.Sprintf("span-read-%d", i), Type: dagql.NewResultCallType(value.Type())}
					req := &dagql.CallRequest{ResultCall: frame, IsPersistable: true, CacheEvidence: dagql.NewCacheDecision()}
					res, err := cache.GetOrInitCall(ctx, "a", srv, req, func(context.Context) (dagql.AnyResult, error) {
						switch value := value.(type) {
						case *File:
							return dagql.NewObjectResultForCall(value, srv, frame)
						case *Directory:
							return dagql.NewObjectResultForCall(value, srv, frame)
						case *Container:
							return dagql.NewObjectResultForCall(value, srv, frame)
						case *SDKConfig:
							return dagql.NewObjectResultForCall(value, srv, frame)
						}
						return nil, fmt.Errorf("unexpected benchmark value %T", value)
					})
					require.NoError(b, err)

					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					started := time.Now()
					state, ok := req.CacheEvidence.ResultState(ctx, res)
					elapsed += time.Since(started)
					runtime.ReadMemStats(&after)
					allocated += after.TotalAlloc - before.TotalAlloc
					mallocs += after.Mallocs - before.Mallocs

					require.True(b, ok)
					if kind == "NoParts" {
						require.Empty(b, state.Parts)
					} else {
						require.NotEmpty(b, state.Parts, "the value's parts are read")
					}
					if remote && len(state.Parts) > 0 {
						require.Len(b, state.PartSizes, len(state.Parts))
					} else {
						require.Empty(b, state.PartSizes)
					}
					parts, sizes = len(state.Parts), len(state.PartSizes)
				}
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N)/1000, "read-us")
				b.ReportMetric(float64(allocated)/float64(b.N), "read-B")
				b.ReportMetric(float64(mallocs)/float64(b.N), "read-allocs")
				b.ReportMetric(float64(parts), "parts")
				b.ReportMetric(float64(sizes), "sizes")
			})
		}
	}
}
