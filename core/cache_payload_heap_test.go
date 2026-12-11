package core

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

// heapRatio builds n values with build, which a collection finds the program
// holding, and returns the bytes the values report holding (CachePayloadBytes)
// as a share of the heap they take, with both figures. Each value is built the
// way a request builds it, from strings made at the time, so none of its memory
// is a constant the compiler shares.
func heapRatio[T interface{ CachePayloadBytes() int64 }](n int, build func(i int) T) (ratio float64, reported int64, heap uint64) {
	return heapRatioLess(n, build, func(T) int64 { return 0 })
}

// heapRatioLess is heapRatio for values whose report holds an allowance for what
// the engine's values have and a fixture does not, such as the borrowed parts of a
// container: it takes from each value what allowances says is their share. The
// fixture must not hold the objects that an allowance stands for, because the
// heap would keep them and the report would not.
func heapRatioLess[T interface{ CachePayloadBytes() int64 }](n int, build func(i int) T, allowances func(T) int64) (ratio float64, reported int64, heap uint64) {
	base := liveHeapBytes()
	values := make([]T, 0, n)
	for i := range n {
		values = append(values, build(i))
	}
	// The slice of values is the test's, not the cache's.
	heap = liveHeapBytes() - base - uint64(n)*uint64(8)
	for _, v := range values {
		reported += v.CachePayloadBytes() - allowances(v)
	}
	runtime.KeepAlive(values)
	return float64(reported) / float64(heap), reported, heap
}

// The bytes the cached core values report holding follow the heap they take,
// within a band: the sizers add the lengths of what a value holds and don't
// follow what it refers to, and the allocator rounds each object up to its
// size class, so they are not equal, and a ratio far from 1 means a sizer misses
// something a value holds or counts it twice. The values are built with the
// fields a real one has: a container's image configuration and mounts, a
// directory's and a file's operations with the bytes their recipes keep, and an
// object's fields. A container's lazy operation is the allowance that the
// profiles fit, so the fixture holds none.
func TestCachePayloadBytesTrackTheHeapOfRealisticValues(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	const n = 20000

	t.Run("containers", func(t *testing.T) {
		ratio, reported, heap := heapRatioLess(n, realisticContainer, func(*Container) int64 {
			// The sizer charges the borrowed parts of every container, and the fixture
			// holds none. It has no lazy operation, whose allowance stands for the
			// state of a real one, and none of the accessors, which it is not charged for.
			return containerBorrowedPartsBytes
		})
		t.Logf("containers: reported %d bytes, the heap holds %d, ratio %.2f (%d reported a value, %d held)", reported, heap, ratio, reported/n, heap/n)
		require.InDelta(t, 1.1, ratio, 0.3, "reported bytes against live heap")
	})

	t.Run("directories", func(t *testing.T) {
		ratio, reported, heap := heapRatio(n, func(i int) *Directory {
			dir := &Directory{}
			dir.Dir = &LazyAccessor[string, *Directory]{}
			dir.Dir.SetValue(fmt.Sprintf("/work/dir-%d", i))
			dir.Lazy = &DirectoryWithNewFileLazy{
				LazyState: NewLazyState(),
				Dest:      fmt.Sprintf("path/to/file-%d.txt", i),
				Content:   []byte(strings.Repeat(fmt.Sprint(i%10), 100+i%900)),
			}
			return dir
		})
		t.Logf("directories: reported %d bytes, the heap holds %d, ratio %.2f (%d reported a value, %d held)", reported, heap, ratio, reported/n, heap/n)
		require.InDelta(t, 1.1, ratio, 0.3, "reported bytes against live heap")
	})

	t.Run("files", func(t *testing.T) {
		ratio, reported, heap := heapRatio(n, func(i int) *File {
			file := &File{}
			file.File = &LazyAccessor[string, *File]{}
			file.File.SetValue(fmt.Sprintf("/work/file-%d.txt", i))
			file.Lazy = &FileBlobLazy{
				LazyState: NewLazyState(),
				Filename:  fmt.Sprintf("file-%d.txt", i),
				Contents:  []byte(strings.Repeat(fmt.Sprint(i%10), 50+i%500)),
			}
			return file
		})
		t.Logf("files: reported %d bytes, the heap holds %d, ratio %.2f (%d reported a value, %d held)", reported, heap, ratio, reported/n, heap/n)
		require.InDelta(t, 1.1, ratio, 0.3, "reported bytes against live heap")
	})

	t.Run("module objects", func(t *testing.T) {
		ratio, reported, heap := heapRatio(n, func(i int) *ModuleObject {
			obj := &ModuleObject{Fields: map[string]any{
				"name":    fmt.Sprintf("object-%d", i),
				"version": "v1.2.3",
				"enabled": true,
				"count":   i,
				"tags":    []any{fmt.Sprintf("tag-%d", i), "stable", "linux"},
				"nested":  map[string]any{"owner": fmt.Sprintf("owner-%d", i), "region": "us-central1"},
			}}
			return obj
		})
		t.Logf("module objects: reported %d bytes, the heap holds %d, ratio %.2f (%d reported a value, %d held)", reported, heap, ratio, reported/n, heap/n)
		require.InDelta(t, 1.1, ratio, 0.3, "reported bytes against live heap")
	})
}

// The module type definitions and the git values follow the heap they take too.
// Each is built from strings made at the time, with the fields a module's
// definitions and a repository's listing have: the arrays of a definition's
// arguments, fields and functions, and the refs of a repository.
func TestCachePayloadBytesTrackTheHeapOfTypeDefinitionsAndGitValues(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	check := func(t *testing.T, name string, ratio float64, reported int64, heap uint64, n int) {
		t.Helper()
		t.Logf("%s: reported %d bytes, the heap holds %d, ratio %.2f (%d reported a value, %d held)", name, reported, heap, ratio, reported/int64(n), heap/uint64(n))
		require.InDelta(t, 1.0, ratio, 0.15, "reported bytes against live heap")
	}

	t.Run("functions", func(t *testing.T) {
		const n = 20000
		ratio, reported, heap := heapRatio(n, func(i int) *Function {
			// A literal and not NewFunction: the namer keeps every name it formats
			// in a cache of its own, which this population would grow by one entry
			// for each function.
			fn := &Function{Name: fmt.Sprintf("function%d", i), OriginalName: fmt.Sprintf("function_%d", i)}
			fn.Description = fmt.Sprintf("Runs the function number %d of the module, with a description of a usual length.", i)
			fn.SourceModuleName = fmt.Sprintf("module-%d", i%50)
			fn.ParentOriginalName = fmt.Sprintf("Parent%d", i%50)
			fn.Args = make(dagql.ObjectResultArray[*FunctionArg], 3+i%4)
			if i%5 == 0 {
				reason := fmt.Sprintf("replaced by function%d", i+1)
				fn.Deprecated = &reason
			}
			return fn
		})
		check(t, "functions", ratio, reported, heap, n)
	})

	t.Run("function arguments", func(t *testing.T) {
		const n = 20000
		ratio, reported, heap := heapRatio(n, func(i int) *FunctionArg {
			arg := &FunctionArg{
				Name:         fmt.Sprintf("argument%d", i),
				Description:  fmt.Sprintf("The argument number %d, and what the function does with it.", i),
				OriginalName: fmt.Sprintf("argument_%d", i),
			}
			if i%3 == 0 {
				arg.DefaultValue = JSON(fmt.Sprintf(`{"value":%d,"name":"default-%d"}`, i, i))
			}
			if i%7 == 0 {
				arg.DefaultPath = fmt.Sprintf("/path/to/%d", i)
				arg.Ignore = []string{fmt.Sprintf("**/node_modules-%d", i), "**/.git", "*.tmp"}
			}
			return arg
		})
		check(t, "function arguments", ratio, reported, heap, n)
	})

	t.Run("object definitions", func(t *testing.T) {
		const n = 20000
		ratio, reported, heap := heapRatio(n, func(i int) *ObjectTypeDef {
			obj := &ObjectTypeDef{Name: fmt.Sprintf("Object%d", i), OriginalName: fmt.Sprintf("Object_%d", i), Description: fmt.Sprintf("The object number %d of a module.", i)}
			obj.SourceModuleName = fmt.Sprintf("module-%d", i%50)
			obj.Fields = make(dagql.ObjectResultArray[*FieldTypeDef], 4+i%5)
			obj.Functions = make(dagql.ObjectResultArray[*Function], 6+i%9)
			return obj
		})
		check(t, "object definitions", ratio, reported, heap, n)
	})

	t.Run("type definitions", func(t *testing.T) {
		const n = 20000
		ratio, reported, heap := heapRatio(n, func(i int) *TypeDef {
			return &TypeDef{Name: fmt.Sprintf("Object%d", i), Kind: TypeDefKindObject}
		})
		check(t, "type definitions", ratio, reported, heap, n)
	})

	t.Run("fields and enums", func(t *testing.T) {
		const n = 20000
		ratio, reported, heap := heapRatio(n, func(i int) *EnumTypeDef {
			enum := &EnumTypeDef{Name: fmt.Sprintf("Enum%d", i), OriginalName: fmt.Sprintf("Enum_%d", i), Description: fmt.Sprintf("The enum number %d.", i)}
			enum.Members = make(dagql.ObjectResultArray[*EnumMemberTypeDef], 3+i%6)
			return enum
		})
		check(t, "enum definitions", ratio, reported, heap, n)
		ratio, reported, heap = heapRatio(n, func(i int) *FieldTypeDef {
			return &FieldTypeDef{Name: fmt.Sprintf("field%d", i), Description: fmt.Sprintf("The field number %d.", i), OriginalName: fmt.Sprintf("field_%d", i)}
		})
		check(t, "field definitions", ratio, reported, heap, n)
		ratio, reported, heap = heapRatio(n, func(i int) *SourceMap {
			return &SourceMap{Module: fmt.Sprintf("module-%d", i%50), Filename: fmt.Sprintf("src/path/to/file-%d.go", i), Line: i, Column: 3, URL: fmt.Sprintf("https://example.com/repo/blob/main/src/path/to/file-%d.go#L%d", i, i)}
		})
		check(t, "source maps", ratio, reported, heap, n)
	})

	t.Run("git repositories", func(t *testing.T) {
		const n = 400
		ratio, reported, heap := heapRatio(n, func(i int) *GitRepository {
			remote := &gitutil.Remote{Symrefs: map[string]string{"HEAD": "refs/heads/main"}}
			for j := range 150 {
				remote.Refs = append(remote.Refs, &gitutil.Ref{
					Name: fmt.Sprintf("refs/heads/feature/%d-%d-branch-name", i, j),
					SHA:  fmt.Sprintf("%040x", i*1000+j),
				})
			}
			return &GitRepository{
				URL:           dagql.NonNull(dagql.String(fmt.Sprintf("https://github.com/example/repository-%d", i))),
				Remote:        remote,
				remoteSession: fmt.Sprintf("session-%d", i),
			}
		})
		check(t, "git repositories", ratio, reported, heap, n)
		// A commit's metadata is parsed from the commit object, as the engine does,
		// so its strings are substrings of one allocation that stays whole, and every
		// other commit is signed, with a header that no field of the metadata has.
		ratio, reported, heap = heapRatio(n*50, func(i int) *GitCommit {
			sha := fmt.Sprintf("%040x", i)
			raw := fmt.Sprintf("tree %040x\nparent %040x\nauthor Author %d <author%d@example.com> %d -0700\ncommitter Committer %d <committer%d@example.com> %d -0700\n",
				i+1, i-1, i, i, 1700000000+i, i%90, i%90, 1700000000+i)
			if i%2 == 0 {
				raw += "gpgsig " + gitTestSignature + "\n"
			}
			raw += fmt.Sprintf("\nChange number %d\n\nWith a body that explains it at a usual length.\n", i)
			meta, err := parseGitCommitMetadata(sha, raw)
			require.NoError(t, err)
			// The commit's ref has the hash, as Metadata reads it.
			ref := &gitutil.Ref{SHA: sha}
			return &GitCommit{Ref: ref, FetchRef: ref, metadata: meta}
		})
		check(t, "git commits", ratio, reported, heap, n*50)
	})
}

// realisticContainer is the i-th container of the heap-ratio tests: the fields
// of a real one, built from strings made at the time, so none of its memory is a
// constant the compiler shares.
func realisticContainer(i int) *Container {
	ctr := &Container{ImageRef: fmt.Sprintf("registry.example.com/team/image-%d:v1.2.3@sha256:%064d", i, i)}
	ctr.Config.User = "app"
	ctr.Config.WorkingDir = fmt.Sprintf("/work/%d", i)
	for j := range 18 {
		ctr.Config.Env = append(ctr.Config.Env, fmt.Sprintf("ENV_VARIABLE_%02d=value-%d-%s", j, i, strings.Repeat("v", j*3)))
	}
	ctr.Config.Entrypoint = []string{"/usr/local/bin/entrypoint", "--flag"}
	ctr.Config.Cmd = []string{"serve", "--port", fmt.Sprint(8000 + i%100)}
	ctr.Config.Labels = map[string]string{
		"org.opencontainers.image.source":  fmt.Sprintf("https://github.com/example/repo-%d", i),
		"org.opencontainers.image.version": "1.2.3",
		"org.opencontainers.image.title":   "an example image",
	}
	ctr.Config.ExposedPorts = map[string]struct{}{"8080/tcp": {}, "9090/tcp": {}}
	for j := range 3 {
		ctr.Mounts = append(ctr.Mounts, ContainerMount{Target: fmt.Sprintf("/mnt/target-%d-%d", i, j)})
	}
	return ctr
}

// gitTestSignature is a signature header of a signed commit, in the form git
// writes it: the lines after the first start with a space.
var gitTestSignature = "-----BEGIN PGP SIGNATURE-----\n \n" + strings.Repeat(" "+strings.Repeat("s", 64)+"\n", 12) + " -----END PGP SIGNATURE-----"
