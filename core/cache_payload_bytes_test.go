package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

// A Directory's and a File's size is its own struct and what its accessors and
// lazy operation hold, with the bytes its recipe retains.
func TestFileCachePayloadBytes(t *testing.T) {
	t.Parallel()

	var nilFile *File
	require.Equal(t, int64(0), nilFile.CachePayloadBytes())

	floor := (&File{}).CachePayloadBytes()
	require.GreaterOrEqual(t, floor, int64(unsafe.Sizeof(File{})), "the file's own struct")

	// A file with a lazy operation adds the allowance for the operation, and a
	// blob's contents stay after evaluation as its recipe.
	lazyFloor := (&File{Lazy: &FileWithNameLazy{LazyState: NewLazyState(), Filename: "x"}}).CachePayloadBytes()
	require.Equal(t, floor+filesystemLazyBytes, lazyFloor)
	file := &File{Lazy: &FileBlobLazy{LazyState: NewLazyState(), Filename: "schema.json", Contents: make([]byte, 1000)}}
	require.Equal(t, lazyFloor+1000, file.CachePayloadBytes())

	// A restored file keeps its saved operation bytes instead, which it holds
	// at their capacity.
	restored := &File{Lazy: &FileRestoreLazy{LazyState: NewLazyState()}, lazyJSON: json.RawMessage(`{"contents":"AAAA"}`)}
	require.Equal(t, lazyFloor+int64(cap(restored.lazyJSON)), restored.CachePayloadBytes())

	pending := &File{transferPending: &persistedFilePayload{LazyJSON: json.RawMessage(`{}`)}}
	require.Equal(t, floor+2, pending.CachePayloadBytes())
}

func TestDirectoryCachePayloadBytes(t *testing.T) {
	t.Parallel()

	var nilDir *Directory
	require.Equal(t, int64(0), nilDir.CachePayloadBytes())

	floor := (&Directory{}).CachePayloadBytes()
	require.GreaterOrEqual(t, floor, int64(unsafe.Sizeof(Directory{})), "the directory's own struct")

	lazyFloor := (&Directory{Lazy: &DirectoryWithNewFileLazy{LazyState: NewLazyState(), Dest: "a.txt"}}).CachePayloadBytes()
	require.Equal(t, floor+filesystemLazyBytes, lazyFloor)
	dir := &Directory{Lazy: &DirectoryWithNewFileLazy{LazyState: NewLazyState(), Dest: "a.txt", Content: make([]byte, 300)}}
	require.Equal(t, lazyFloor+300, dir.CachePayloadBytes())

	restored := &Directory{Lazy: &DirectoryRestoreLazy{LazyState: NewLazyState()}, lazyJSON: json.RawMessage(`{"content":"AAAA"}`)}
	require.Equal(t, lazyFloor+int64(cap(restored.lazyJSON)), restored.CachePayloadBytes())
}

func TestJSONCachePayloadBytes(t *testing.T) {
	t.Parallel()

	require.Equal(t, int64(7), JSON(`{"a":1}`).CachePayloadBytes())
	require.Equal(t, int64(4), (&JSONValue{Data: []byte(`null`)}).CachePayloadBytes())
	require.Equal(t, int64(0), (*JSONValue)(nil).CachePayloadBytes())
}

// A container's size is its struct and what its configuration, mounts, secrets
// and bindings hold, each adding what it holds and nothing it refers to.
func TestContainerCachePayloadBytes(t *testing.T) {
	t.Parallel()

	var nilCtr *Container
	require.Equal(t, int64(0), nilCtr.CachePayloadBytes())

	floor := (&Container{}).CachePayloadBytes()
	require.GreaterOrEqual(t, floor, int64(unsafe.Sizeof(Container{})), "the container's own struct")

	withEnv := &Container{}
	withEnv.Config.Env = []string{strings.Repeat("e", 1000)}
	withEnv.Config.Labels = map[string]string{"label": strings.Repeat("l", 400)}
	require.GreaterOrEqual(t, withEnv.CachePayloadBytes()-floor, int64(1400))

	withMounts := &Container{Mounts: ContainerMounts{{Target: strings.Repeat("t", 500)}, {Target: "/b"}}}
	require.GreaterOrEqual(t, withMounts.CachePayloadBytes()-floor, int64(500+2))

	withSecrets := &Container{Secrets: []ContainerSecret{{EnvName: strings.Repeat("s", 300)}}}
	require.GreaterOrEqual(t, withSecrets.CachePayloadBytes()-floor, int64(300))

	// The recipe of a mount of files keeps its files. The mount holds the same
	// array until the recipe is evaluated, and then a copy of it, which is a
	// second array that counts, and the copy refers to the names of the
	// recipe's, whose bytes count once.
	files := make([]MountedFile, 50)
	for i := range files {
		files[i].Name = strings.Repeat("n", 100)
	}
	recipe := func() *ContainerWithMountedFilesLazy {
		return &ContainerWithMountedFilesLazy{LazyState: NewLazyState(), Target: "/m", Files: files}
	}
	sharing := &Container{Lazy: recipe(), Mounts: ContainerMounts{{Target: "/m", FilesSource: &FilesMountSource{Files: files}}}}
	copied := slices.Clone(files)
	evaluated := &Container{Lazy: recipe(), Mounts: ContainerMounts{{Target: "/m", FilesSource: &FilesMountSource{Files: copied}}}}
	require.Equal(t, int64(cap(copied))*int64(unsafe.Sizeof(MountedFile{})), evaluated.CachePayloadBytes()-sharing.CachePayloadBytes(),
		"the evaluated recipe's files are an array of their own, which the shared one is not, and their names count once")

	withBindings := &Container{Services: ServiceBindings{{Hostname: strings.Repeat("h", 200), Aliases: []string{strings.Repeat("a", 100)}}}}
	require.GreaterOrEqual(t, withBindings.CachePayloadBytes()-floor, int64(300))

	// The operation bytes a restored container retains.
	restored := &Container{lazyJSON: json.RawMessage(strings.Repeat("j", 700))}
	require.Equal(t, floor+int64(cap(restored.lazyJSON)), restored.CachePayloadBytes())
	require.GreaterOrEqual(t, int64(cap(restored.lazyJSON)), int64(700))

	// A container that grows its slices' capacity counts the capacity.
	grown := &Container{EnabledGPUs: make([]string, 0, 64)}
	require.GreaterOrEqual(t, grown.CachePayloadBytes()-floor, 64*stringHeaderBytes)
}

// An object's size counts its fields shallowly: a value that is a list or a
// record counts its entries, and any value of another kind, which may be a
// result of its own, counts one word.
func TestModuleObjectCachePayloadBytes(t *testing.T) {
	t.Parallel()

	var nilObj *ModuleObject
	require.Equal(t, int64(0), nilObj.CachePayloadBytes())

	floor := (&ModuleObject{}).CachePayloadBytes()
	require.GreaterOrEqual(t, floor, int64(unsafe.Sizeof(ModuleObject{})), "the object's own struct")

	withString := &ModuleObject{Fields: map[string]any{"name": strings.Repeat("n", 1000)}}
	require.GreaterOrEqual(t, withString.CachePayloadBytes()-floor, int64(1000))

	withList := &ModuleObject{Fields: map[string]any{"items": []any{strings.Repeat("a", 500), strings.Repeat("b", 500)}}}
	require.GreaterOrEqual(t, withList.CachePayloadBytes()-floor, int64(1000))

	// A value of another kind is one word, whatever it refers to.
	type referrer struct{ big [1 << 16]byte }
	referred := &referrer{}
	require.Len(t, referred.big, 1<<16, "the value refers to 64 KiB")
	withReference := &ModuleObject{Fields: map[string]any{"other": referred}}
	one := withReference.CachePayloadBytes() - floor
	require.Less(t, one, int64(512), "the map, its one slot and the name; not the 64 KiB the value refers to")

	// A list nested more deeply than the walk goes counts what it reached.
	nested := any("x")
	for range 10 {
		nested = []any{nested}
	}
	require.Less(t, (&ModuleObject{Fields: map[string]any{"deep": nested}}).CachePayloadBytes()-floor, int64(1024))
}

func TestModuleCachePayloadBytes(t *testing.T) {
	t.Parallel()

	var nilMod *Module
	require.Equal(t, int64(0), nilMod.CachePayloadBytes())

	floor := (&Module{}).CachePayloadBytes()
	require.GreaterOrEqual(t, floor, int64(unsafe.Sizeof(Module{})), "the module's own struct")

	named := &Module{NameField: strings.Repeat("n", 100), Description: strings.Repeat("d", 900)}
	require.Equal(t, floor+1000, named.CachePayloadBytes())

	// Each type definition is a result and its class held inline, and counts as
	// the element it is.
	var def dagql.ObjectResult[*TypeDef]
	defs := &Module{ObjectDefs: make(dagql.ObjectResultArray[*TypeDef], 0, 10)}
	require.Equal(t, floor+10*int64(unsafe.Sizeof(def)), defs.CachePayloadBytes())
}

// A Go map holds up to eight entries in the one group of eight slots it
// allocates for its first, and grows to the smallest table that keeps seven in
// eight slots full after that.
func TestMapBytesFollowsGosMapGrowth(t *testing.T) {
	t.Parallel()

	const slot = 24
	group := func(slots int64) int64 { return mapHeaderBytes + slots*(slot+1) }
	require.Equal(t, int64(mapHeaderBytes), mapBytes(0, slot))
	for n := 1; n <= 8; n++ {
		require.Equal(t, group(8), mapBytes(n, slot), "%d entries fit in the first group", n)
	}
	require.Equal(t, group(16), mapBytes(9, slot))
	require.Equal(t, group(16), mapBytes(14, slot))
	require.Equal(t, group(32), mapBytes(15, slot))
}

// payloadParent is a container that allocated what a child refers to once it
// copies it: a configuration with strings and a mount of files with names. It
// returns the bytes of the strings, and of the source, the array and the names.
func payloadParent() (parent *Container, stringBytes, filesBytes int64) {
	files := make([]MountedFile, 50)
	for i := range files {
		files[i].Name = strings.Repeat("n", 100)
	}
	parent = &Container{Mounts: ContainerMounts{
		{Target: "/m", Readonly: true, FilesSource: &FilesMountSource{Files: files}},
		{Target: "/b"},
	}}
	parent.Config.User = strings.Repeat("u", 40)
	parent.Config.Env = []string{strings.Repeat("e", 1000), strings.Repeat("f", 500)}
	parent.Config.Labels = map[string]string{"label": strings.Repeat("l", 400)}
	parent.Config.ExposedPorts = map[string]struct{}{"8080/tcp": {}}
	stringBytes = int64(40 + 1000 + 500 + len("label") + 400 + len("8080/tcp"))
	filesBytes = int64(unsafe.Sizeof(FilesMountSource{})) + mountedFilesBytes(files)
	return parent, stringBytes, filesBytes
}

// payloadBytesUnmarked is the size the container would have if no memory it holds
// were marked as another container's, so that the difference with its size is what
// the marks leave out.
func payloadBytesUnmarked(ctr *Container) int64 {
	configShared := ctr.configShared
	marks := make([]mountedFilesShare, len(ctr.Mounts))
	for i := range ctr.Mounts {
		marks[i] = ctr.Mounts[i].filesShared
		ctr.Mounts[i].filesShared = 0
	}
	ctr.configShared = false
	n := ctr.CachePayloadBytes()
	ctr.configShared = configShared
	for i := range marks {
		ctr.Mounts[i].filesShared = marks[i]
	}
	return n
}

// payloadBytesWith is the size the container would have with its configuration marked
// as another's, or not, as configShared says.
func payloadBytesWith(ctr *Container, configShared bool) int64 {
	was := ctr.configShared
	ctr.configShared = configShared
	defer func() { ctr.configShared = was }()
	return ctr.CachePayloadBytes()
}

// requireRefersToParentMemory is that the child's strings and mounted files are the
// memory of the parent's, the same strings and the same source.
func requireRefersToParentMemory(t *testing.T, parent, child *Container) {
	t.Helper()
	require.Same(t, parent.Mounts[0].FilesSource, child.Mounts[0].FilesSource, "the source of files is the parent's")
	require.Same(t, unsafe.StringData(parent.Config.Env[0]), unsafe.StringData(child.Config.Env[0]), "the strings of the configuration are the parent's")
	require.NotSame(t, unsafe.SliceData(parent.Config.Env), unsafe.SliceData(child.Config.Env), "the array of the strings is the child's own")
}

// A mount cloned to a child, and the configuration cloned with it, refer to memory
// that the parent allocated and counts, so the child counts neither.
func TestCloneContainerMountsMarksTheFilesAsTheParents(t *testing.T) {
	t.Parallel()

	parent, stringBytes, filesBytes := payloadParent()
	require.Equal(t, parent.CachePayloadBytes(), payloadBytesUnmarked(parent), "the container that allocated them counts them")

	mounts, err := CloneContainerMounts(t.Context(), parent.Mounts)
	require.NoError(t, err)
	child := &Container{Mounts: mounts}
	child.CloneConfigOf(parent)

	requireRefersToParentMemory(t, parent, child)
	require.Equal(t, stringBytes+filesBytes, payloadBytesUnmarked(child)-child.CachePayloadBytes())
}

// The mounts and the configuration that a child takes from its parent when its
// metadata is evaluated are the parent's too.
func TestCopyContainerMetadataMarksWhatItCopiesAsTheParents(t *testing.T) {
	t.Parallel()

	parent, stringBytes, filesBytes := payloadParent()
	child := &Container{}
	CopyContainerMetadata(child, parent)

	requireRefersToParentMemory(t, parent, child)
	require.Equal(t, stringBytes+filesBytes, payloadBytesUnmarked(child)-child.CachePayloadBytes())
}

// Publishing a container gives its mounts of files a source and an array of its own
// and leaves it the names, which are still the parent's: the container counts the
// source and the array and not the names.
func TestAttachingAContainerGivesItsFilesAnArrayOfItsOwn(t *testing.T) {
	t.Parallel()

	parent, _, filesBytes := payloadParent()
	mounts, err := CloneContainerMounts(t.Context(), parent.Mounts)
	require.NoError(t, err)
	child := &Container{Mounts: mounts}
	before := child.CachePayloadBytes()
	require.Equal(t, int64(0), payloadBytesUnmarked(child)-before-filesBytes, "the clone counts none of the files")

	_, err = child.AttachDependencyResultsKinds(t.Context(), nil, func(res dagql.AnyResult) (dagql.AnyResult, error) { return res, nil })
	require.NoError(t, err)

	source := child.Mounts[0].FilesSource
	require.NotSame(t, parent.Mounts[0].FilesSource, source, "a source of its own")
	require.NotSame(t, &parent.Mounts[0].FilesSource.Files[0], &source.Files[0], "an array of its own")
	require.Same(t, unsafe.StringData(parent.Mounts[0].FilesSource.Files[0].Name), unsafe.StringData(source.Files[0].Name), "and the parent's names")
	require.Equal(t, int64(unsafe.Sizeof(FilesMountSource{}))+mountedFilesArrayBytes(source.Files), child.CachePayloadBytes()-before,
		"the container counts what it allocated and not what it refers to")
	require.Equal(t, mountedFilesNamesBytes(source.Files), payloadBytesUnmarked(child)-child.CachePayloadBytes())
}

// A container that mounts files allocates the source, the array and the names, and
// counts them, whatever it was cloned from.
func TestWithMountedFilesCountsTheFilesItMounts(t *testing.T) {
	t.Parallel()

	parent, stringBytes, filesBytes := payloadParent()
	mounts, err := CloneContainerMounts(t.Context(), parent.Mounts)
	require.NoError(t, err)
	child := &Container{Mounts: mounts}
	child.CloneConfigOf(parent)

	made := make([]MountedFile, 3)
	for i := range made {
		made[i].Name = strings.Repeat("m", 70)
	}
	_, err = child.WithMountedFiles(t.Context(), "/made", made, false)
	require.NoError(t, err)

	require.Equal(t, stringBytes+filesBytes, payloadBytesUnmarked(child)-child.CachePayloadBytes(),
		"only what the clone refers to is left out, and not what the mount of files allocated")
	var mount *ContainerMount
	for i := range child.Mounts {
		if child.Mounts[i].Target == "/made" {
			mount = &child.Mounts[i]
		}
	}
	require.NotNil(t, mount)
	require.Zero(t, mount.filesShared)
}

// Files that are named for the base of their paths have names that are substrings
// of the path strings the File values hold, which those values count: a container
// that mounts them counts no name, whether its recipe is yet to run (the mount and
// the recipe that the constructor makes) or has run (the mount that the recipe
// installs, which holds a copy of its array). Names of its own count, as the others
// always have.
func TestMountedFilesNamedForTheirPathsCountNoNames(t *testing.T) {
	t.Parallel()

	files := func(nameBytes int) []MountedFile {
		mounted := make([]MountedFile, 20)
		for i := range mounted {
			mounted[i].Name = strings.Repeat("n", nameBytes)
		}
		return mounted
	}
	// container is the container of a withMountedFiles call, made as the call
	// makes it (the real constructor) or with names of its own, and evaluated or
	// not.
	container := func(nameBytes int, ofFiles, evaluate bool) *Container {
		mounted := files(nameBytes)
		ctr := &Container{}
		var lazy *ContainerWithMountedFilesLazy
		if ofFiles {
			var mount ContainerMount
			lazy, mount = NewContainerWithMountedFiles(dagql.ObjectResult[*Container]{}, "/m", mounted)
			ctr.Mounts = ContainerMounts{mount}
		} else {
			lazy = &ContainerWithMountedFilesLazy{LazyState: NewLazyState(), Target: "/m", Files: mounted}
			ctr.Mounts = ContainerMounts{{Target: "/m", Readonly: true, FilesSource: &FilesMountSource{Files: mounted}}}
		}
		ctr.Lazy = lazy
		if evaluate {
			// The recipe's own installation, as its metadata group runs it: the mount
			// that replaces the first holds a copy of the array, so the recipe's array
			// counts beside it.
			require.NoError(t, lazy.installMount(t.Context(), ctr))
			require.False(t, mountsShareFiles(ctr.Mounts, lazy.Files), "the recipe's array is not the mount's")
		}
		return ctr
	}
	size := func(nameBytes int, ofFiles, evaluate bool) int64 {
		return container(nameBytes, ofFiles, evaluate).CachePayloadBytes()
	}

	for _, evaluate := range []bool{false, true} {
		require.Equal(t, size(10, true, evaluate), size(1000, true, evaluate), "the names of the files' paths add nothing, evaluated: %v", evaluate)
		require.GreaterOrEqual(t, size(1000, false, evaluate)-size(10, false, evaluate), int64(20*990), "names of its own count, evaluated: %v", evaluate)
	}

	_, mount := NewContainerWithMountedFiles(dagql.ObjectResult[*Container]{}, "/m", files(5))
	require.Equal(t, filesNamesShared, mount.filesShared, "the array and the source are the mount's own")
}

// A container restored from storage has two copies of the names of the files that
// its recipe mounts: the mount's are decoded from the container's metadata, and the
// recipe's from its own record. Both are in memory, and both count, wherever the
// recipe is: it is the container's operation until the metadata is completed, and
// is wrapped by the restore operation after.
func TestRestoredMountedFilesCountTheNamesOfTheRecipeAndOfTheMount(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "payload-restored-files")
	ctx, cache, srv := env.open(t)
	platform := Platform{OS: "linux", Architecture: "amd64"}
	parent := env.attach(t, ctx, cache, srv, "restored-files-parent", NewContainer(platform)).(dagql.ObjectResult[*Container])

	var files []MountedFile
	for _, name := range []string{strings.Repeat("a", 90), strings.Repeat("b", 90)} {
		file := attachStoredSnapshotTestValue(t, ctx, cache, srv, env.session, "restored-file-"+name[:1], storedSnapshotTestValue("File", "file-"+name[:1], "/"+name[:1]+".txt", false), true)
		files = append(files, MountedFile{Name: name, File: file.(dagql.ObjectResult[*File])})
	}
	child := NewContainer(platform)
	lazy, mount := NewContainerWithMountedFiles(parent, "/m", files)
	child.Lazy, child.Mounts = lazy, ContainerMounts{mount}
	childRes := env.attach(t, ctx, cache, srv, "withMountedFiles", child)
	childID, err := cache.PersistedResultID(childRes)
	require.NoError(t, err)
	frame, err := childRes.ResultCall()
	require.NoError(t, err)
	encoded, err := child.EncodePersistedObject(ctx, dagql.NewPersistEncodeContext(cache, childID, frame))
	require.NoError(t, err)

	decode := func(wrapped bool) *Container {
		value, err := (&Container{}).DecodePersistedObject(ctx, dagql.NewPersistDecodeContext(srv, childID, frame), encoded.JSON)
		require.NoError(t, err)
		restored := value.(*Container)
		if wrapped {
			// What installing completed parts makes of a pending recipe.
			state := NewLazyState()
			restored.Lazy = &ContainerRestoreLazy{LazyState: &state, recipe: restored.Lazy.(LazyContainerParts)}
		}
		return restored
	}
	for _, wrapped := range []bool{false, true} {
		restored := decode(wrapped)
		recipe := mountedFilesRecipe(restored.Lazy)
		require.NotNil(t, recipe, "wrapped: %v", wrapped)
		require.False(t, recipe.namesOfFiles, "the recipe's names are strings of its own")
		require.Zero(t, restored.Mounts[0].filesShared)
		require.NotSame(t, unsafe.StringData(recipe.Files[0].Name), unsafe.StringData(restored.Mounts[0].FilesSource.Files[0].Name), "two copies of the names")

		// The same container with the recipe's names the mount's counts them once.
		shared := decode(wrapped)
		sharedRecipe := mountedFilesRecipe(shared.Lazy)
		for i := range sharedRecipe.Files {
			sharedRecipe.Files[i].Name = shared.Mounts[0].FilesSource.Files[i].Name
		}
		require.Equal(t, mountedFilesNamesBytes(recipe.Files), restored.CachePayloadBytes()-shared.CachePayloadBytes(),
			"the recipe's copy of the names counts, wrapped: %v", wrapped)
	}
}

// A container decoded from the persisted store allocates its strings and its mounts
// of files anew, as every container does that is not copied from another, and counts
// them, though the operation that made it has a parent.
func TestDecodedContainerCountsWhatItDecodedWhateverItsParent(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "payload-decode")
	ctx, cache, srv := env.open(t)
	platform := Platform{OS: "linux", Architecture: "amd64"}
	parent := env.attach(t, ctx, cache, srv, "decode-parent", NewContainer(platform)).(dagql.ObjectResult[*Container])

	names := []string{strings.Repeat("a", 90), strings.Repeat("b", 90)}
	var files []MountedFile
	for _, name := range names {
		file := attachStoredSnapshotTestValue(t, ctx, cache, srv, env.session, "decode-file-"+name[:1], storedSnapshotTestValue("File", "file-"+name[:1], "/"+name[:1]+".txt", false), true)
		files = append(files, MountedFile{Name: name, File: file.(dagql.ObjectResult[*File])})
	}
	child := NewContainer(platform)
	child.Config.Env = []string{strings.Repeat("e", 300)}
	child.Mounts = ContainerMounts{{Target: "/m", Readonly: true, FilesSource: &FilesMountSource{Files: files}}}
	child.Lazy = &ContainerWithEnvVariableLazy{LazyState: NewLazyState(), Parent: parent, Name: "A", Value: strings.Repeat("e", 300)}
	childRes := env.attach(t, ctx, cache, srv, "withEnvVariable", child)
	childID, err := cache.PersistedResultID(childRes)
	require.NoError(t, err)
	frame, err := childRes.ResultCall()
	require.NoError(t, err)
	encoded, err := child.EncodePersistedObject(ctx, dagql.NewPersistEncodeContext(cache, childID, frame))
	require.NoError(t, err)

	decode := func() *Container {
		value, err := (&Container{}).DecodePersistedObject(ctx, dagql.NewPersistDecodeContext(srv, childID, frame), encoded.JSON)
		require.NoError(t, err)
		return value.(*Container)
	}
	restored := decode()
	lazy, ok := restored.Lazy.(LazyContainerParts)
	require.True(t, ok)
	require.NotNil(t, lazy.ContainerLazyParent().Self(), "the restored container has a parent")

	require.Len(t, restored.Mounts, 1)
	source := restored.Mounts[0].FilesSource
	require.Len(t, source.Files, len(names))
	require.NotSame(t, unsafe.StringData(names[0]), unsafe.StringData(source.Files[0].Name), "the names are strings of its own")
	require.NotSame(t, unsafe.StringData(child.Config.Env[0]), unsafe.StringData(restored.Config.Env[0]), "and so are the strings of its configuration")

	// What a copy of it would leave out is all there is of the source and the
	// names, and of the strings of its configuration.
	copied := decode()
	copied.configShared = true
	copied.Mounts[0].filesShared = filesAllShared
	require.Equal(t,
		int64(unsafe.Sizeof(FilesMountSource{}))+mountedFilesBytes(source.Files)+int64(len(restored.Config.Env[0])),
		restored.CachePayloadBytes()-copied.CachePayloadBytes(),
		"the decoded container counts what it decoded")
}

// Publishing the metadata that a persisted part decoded installs its configuration and
// its mounts in a container that may have been cloned from its parent, and the strings
// and the files it installs are the decode's, not the parent's: the container counts
// them.
func TestPublishingDecodedMetadataCountsWhatItInstalls(t *testing.T) {
	t.Parallel()

	parent, _, _ := payloadParent()
	mounts, err := CloneContainerMounts(t.Context(), parent.Mounts)
	require.NoError(t, err)
	receiver := &Container{Mounts: mounts}
	receiver.CloneConfigOf(parent)
	before := receiver.CachePayloadBytes()

	decoded, stringBytes, filesBytes := payloadParent()
	(&containerPartStore{receiver: receiver, next: decoded, parts: []dagql.PartKey{ContainerPartMetadata}}).Publish()

	require.Zero(t, receiver.Mounts[0].filesShared)
	require.False(t, receiver.configShared)
	require.Equal(t, decoded.CachePayloadBytes(), receiver.CachePayloadBytes())
	require.Equal(t, stringBytes+filesBytes, receiver.CachePayloadBytes()-before)
}

// Evaluating the recipe of an image replaces the container's configuration with the
// image's, whose strings are the container's own and not its parent's, so the
// container counts them, as it did before the evaluation.
func TestEvaluatingAnImageRecipeCountsTheImagesStrings(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "payload-from")
	ctx, cache, srv := env.open(t)
	platform := Platform{OS: "linux", Architecture: "amd64"}
	parent := env.attach(t, ctx, cache, srv, "from-parent", NewContainer(platform)).(dagql.ObjectResult[*Container])

	recipe := &ContainerFromImageRefLazy{LazyState: NewLazyState(), Parent: parent, ImageRef: "registry/image:tag", Platform: platform}
	recipe.Config.Env = []string{"IMAGE=" + strings.Repeat("i", 700)}

	child := &Container{}
	require.NoError(t, recipe.EvaluateContainerGroup(ctx, child, ContainerLazyGroupMetadata))

	require.False(t, child.configShared)
	require.Equal(t, int64(len(child.Config.Env[0])), child.CachePayloadBytes()-payloadBytesWith(child, true),
		"the strings of the image's configuration count")
}

// Importing an image archive into a container cloned from its parent replaces the
// clone's configuration with the image's, whose strings the container made and
// counts, and the parent's are gone.
func TestImportingAnImageCountsTheImagesStrings(t *testing.T) {
	ctx, _, cache, srv, _ := executionFixture(t)
	parent := NewContainer(Platform{OS: "linux", Architecture: "amd64"})
	parent.Config.Env = []string{"PARENT=" + strings.Repeat("p", 300)}
	workdir := "/" + strings.Repeat("w", 600)
	imported, _ := importTestContainerOn(t, ctx, cache, srv, workdir, parent)

	require.NoError(t, cache.Evaluate(ctx, imported))
	ctr := imported.Self()
	require.Equal(t, workdir, ctr.Config.WorkingDir)
	require.Empty(t, ctr.Config.Env, "the image's configuration replaced the parent's")
	require.False(t, ctr.configShared)
	require.Equal(t, int64(len(workdir)), ctr.CachePayloadBytes()-payloadBytesWith(ctr, true))
}

// A container's size is recorded when it is published, and attaching its
// dependencies, which gives each mount of files that it cloned from its parent a
// source and an array of its own, comes after: the size the cache records is the
// one the container has when it is attached.
func TestPublishingAContainerRecordsWhatAttachingItAllocated(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "payload-publish")
	ctx, cache, srv := env.open(t)
	var files []MountedFile
	for _, name := range []string{strings.Repeat("a", 90), strings.Repeat("b", 90), strings.Repeat("c", 90)} {
		file := attachStoredSnapshotTestValue(t, ctx, cache, srv, env.session, "publish-file-"+name[:1], storedSnapshotTestValue("File", "file-"+name[:1], "/"+name[:1]+".txt", false), true)
		files = append(files, MountedFile{Name: name, File: file.(dagql.ObjectResult[*File])})
	}
	parent := &Container{Mounts: ContainerMounts{{Target: "/m", Readonly: true, FilesSource: &FilesMountSource{Files: files}}}}
	mounts, err := CloneContainerMounts(ctx, parent.Mounts)
	require.NoError(t, err)
	child := &Container{Mounts: mounts}
	unattached := child.CachePayloadBytes()

	before := cache.MetadataEstimate().PayloadBytes
	published := env.attach(t, ctx, cache, srv, "publish-child", child).(dagql.ObjectResult[*Container]).Self()
	recorded := cache.MetadataEstimate().PayloadBytes - before

	require.NotSame(t, parent.Mounts[0].FilesSource, published.Mounts[0].FilesSource, "attaching gave the mount a source of its own")
	require.Greater(t, published.CachePayloadBytes(), unattached)
	require.Equal(t, published.CachePayloadBytes(), recorded, "the cache records the size the container has once it is attached")
}

// Each allowance is charged once for the field it stands for, and for no other.
func TestPayloadAllowancesAreChargedForTheirFields(t *testing.T) {
	t.Parallel()

	ctrFloor := (&Container{}).CachePayloadBytes()
	require.Equal(t, int64(unsafe.Sizeof(Container{}))+stringHeaderBytes+containerBorrowedPartsBytes, ctrFloor,
		"a container counts its struct, and its borrowed parts whether or not it borrowed")
	require.Equal(t, ctrFloor+containerFSBytes, (&Container{FS: new(LazyAccessor[*Directory, *Container])}).CachePayloadBytes())
	require.Equal(t, ctrFloor+containerMetaSnapshotBytes, (&Container{MetaSnapshot: new(LazyAccessor[bkcache.ImmutableRef, *Container])}).CachePayloadBytes())
	require.Equal(t, ctrFloor+containerLazyBytes, (&Container{Lazy: &ContainerWithEntrypointLazy{LazyState: NewLazyState()}}).CachePayloadBytes())
	mountSlot := int64(unsafe.Sizeof(ContainerMount{}))
	require.Equal(t, ctrFloor+mountSlot+containerMountDirectoryBytes,
		(&Container{Mounts: ContainerMounts{{DirectorySource: new(LazyAccessor[*Directory, *Container])}}}).CachePayloadBytes())
	require.Equal(t, ctrFloor+mountSlot+containerMountFileBytes,
		(&Container{Mounts: ContainerMounts{{FileSource: new(LazyAccessor[*File, *Container])}}}).CachePayloadBytes())

	dirFloor := (&Directory{}).CachePayloadBytes()
	require.Equal(t, dirFloor+filesystemPathBytes, (&Directory{Dir: new(LazyAccessor[string, *Directory])}).CachePayloadBytes())
	require.Equal(t, dirFloor+directorySnapshotBytes, (&Directory{Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory])}).CachePayloadBytes())
	fileFloor := (&File{}).CachePayloadBytes()
	require.Equal(t, fileFloor+filesystemPathBytes, (&File{File: new(LazyAccessor[string, *File])}).CachePayloadBytes())
	require.Equal(t, fileFloor+fileSnapshotBytes, (&File{Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File])}).CachePayloadBytes())
}
