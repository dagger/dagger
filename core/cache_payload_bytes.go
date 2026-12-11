package core

import (
	"unsafe"

	"github.com/dagger/dagger/dagql"
)

// The in-memory size of cached core values, which the dagql cache counts in its
// memory estimate (dagql.CachePayloadSizer). Each sizer adds up the lengths and
// capacities it can read without a walk: the value's own struct, its strings and
// slices, and a fixed allowance for the objects its lazy state holds. None of
// them follows a reference to another cached result (an ObjectResult, a
// *Module, an *ObjectTypeDef): that result's own entry counts what it holds,
// and a sizer that followed it would count the same memory once for each result
// that refers to it.
//
// A sizer reads only fields that don't change once the value is published, or
// that the value's own lock guards.

const (
	stringHeaderBytes = int64(unsafe.Sizeof(""))
	pointerBytes      = int64(unsafe.Sizeof(uintptr(0)))
	sliceHeaderBytes  = int64(unsafe.Sizeof([]byte(nil)))
	interfaceBytes    = int64(unsafe.Sizeof(any(nil)))

	// mapHeaderBytes is what a map takes before it holds an entry.
	mapHeaderBytes = 48

	// The allowances: what the heap holds under a field of a value that no sizer
	// can read from the value's own fields, for each value that has the field.
	// Each but the two for mounts is the bytes under the field over the values of
	// its type, in the heap-reachability profiles of two engines at rest taken
	// together, one that had run cli/cli to a prune and one that had run a second,
	// much larger workload. A profile gives the bytes under a field by the first
	// path to reach them, so no object is in two buckets. The profiles read them
	// differently, because the workloads hold different values. In bytes for each
	// value, the cli/cli profile, the second workload's, and the allowance:
	//
	//	field                              cli/cli  second  allowance
	//	container lazy operation              1481    1389       1458
	//	container FS                           681     577        645
	//	container borrowedParts                317     203        277
	//	container MetaSnapshot                 147     103        132
	//	container directory mount accessor     527     390        527
	//	container file mount accessor          444      48        444
	//	directory and file lazy operation      294     225        284
	//	directory Snapshot accessor            311     309        310
	//	file Snapshot accessor                 143     160        147
	//	directory and file path accessor        55      71         57
	//
	// A reading of the other rows is the bytes under the field over the values that
	// the sizer charges for it. Every value of the type holds each field but the
	// lazy operation. A lazy operation is held by 20,726 of cli/cli's 20,780
	// containers and 25,039 of its 25,047 directories and files, and by 6,936 of the
	// second workload's 11,115 containers and 4,033 of its 4,136 directories and
	// files.
	//
	// Of those rows, three are more than 25% above what the second workload's
	// profile holds, which holds fewer of what they cover: the borrowed parts of a
	// container (277 against 203), its MetaSnapshot (132 against 103) and the lazy
	// operation of a directory or a file (284 against 225). Together they charge
	// that workload 1.3 MiB more than it holds (0.78, 0.31 and 0.23 MiB).
	//
	// The two mount rows are fitted on the cli/cli profile alone. A reading is the
	// bytes under the accessors that the profile finds, over their number: the
	// objects that a path through a container's mounts ends at, so an accessor that
	// the profile reaches first by another path is not in it. The profile of the
	// second workload finds 177 directory accessors, with 99 directory structs
	// beneath them, and 9 file accessors, with no file struct beneath them, against
	// 10,107 and 3,507 in the cli/cli profile the fit is from. Its readings are 390
	// and 48, and why they differ from the allowances is not established: it has too
	// few accessors to move a pooled reading. A second cli/cli profile reads 528
	// and 443, and pooled with the second workload's it reads 526 and 443, which
	// keeps the allowances. They would charge the second workload's
	// accessors 0.03 MiB more than the profile holds under them (a projection from
	// the profile's counts: that engine did not run this sizer). The sizer charges
	// each mount that has an accessor, and in the second cli/cli round it charged
	// 10,858 directory mounts against 9,959 directory accessors in the profile,
	// which is a limit that internal-docs/cache_pruning.md records, without a cause.
	//
	// containerLazyBytes is what an unevaluated container's lazy operation holds:
	// its own struct and its state, which hold locks, channels and the parent
	// result's handle, and what they reach.
	containerLazyBytes = 1458
	// containerFSBytes is what a container's FS holds under the accessor: the
	// accessor, the directory it holds, that directory's accessors and the
	// snapshot reference.
	containerFSBytes = 645
	// containerBorrowedPartsBytes is what a container's map of borrowed parts
	// holds, for every container, whether or not it borrowed.
	containerBorrowedPartsBytes = 277
	// containerMetaSnapshotBytes is what a container's MetaSnapshot holds under
	// the accessor: the accessor and the snapshot reference.
	containerMetaSnapshotBytes = 132
	// containerMountDirectoryBytes and containerMountFileBytes are what the
	// accessor of a directory mount and of a file mount of a container hold: the
	// accessor, the detached copy of the directory or file that it holds, that
	// copy's accessors and its snapshot reference. A mount's copy is the
	// container's own (cloneDetachedDirectoryForContainerResult), and no other
	// entry counts it.
	containerMountDirectoryBytes = 527
	containerMountFileBytes      = 444
	// filesystemLazyBytes is what a directory's or a file's lazy operation holds,
	// less the contents its recipe keeps, which the sizers count.
	filesystemLazyBytes = 284
	// directorySnapshotBytes and fileSnapshotBytes are what the Snapshot accessor
	// of a directory and of a file hold, with the snapshot reference.
	directorySnapshotBytes = 310
	fileSnapshotBytes      = 147
	// filesystemPathBytes is what the accessor of a directory's or a file's path
	// holds.
	filesystemPathBytes = 57

	// acquiredOutputBytes is what a container restored from storage holds beyond
	// its fields for its acquired output: the view of its persisted payload. No
	// profile has restored containers, so it is a round figure.
	acquiredOutputBytes = 192
)

// elemBytes is the size of one element of a slice, which names the type.
func elemBytes[T any](_ []T) int64 {
	var zero T
	return int64(unsafe.Sizeof(zero))
}

// stringSliceBytes is the memory of a slice of strings: its array and, when
// strs, the strings.
func stringSliceBytes(ss []string, strs bool) int64 {
	n := int64(cap(ss)) * stringHeaderBytes
	if strs {
		for _, s := range ss {
			n += int64(len(s))
		}
	}
	return n
}

// mapBytes is what a map of n entries takes in its header and its slots, each
// slot of slotBytes, with the slot's control byte: the one group of eight slots
// that holds up to eight entries, which a map allocates for its first entry,
// and then the smallest table that holds n entries at a load of seven in eight.
// It counts what the entries' keys and values refer to separately.
func mapBytes(n int, slotBytes int64) int64 {
	if n == 0 {
		return mapHeaderBytes
	}
	slots := int64(8)
	for n > 8 && slots*7/8 < int64(n) {
		slots *= 2
	}
	return mapHeaderBytes + slots*(slotBytes+1)
}

// stringMapBytes is the memory of a map of strings to strings: its slots and,
// when strs, the strings.
func stringMapBytes(m map[string]string, strs bool) int64 {
	if m == nil {
		return 0
	}
	n := mapBytes(len(m), 2*stringHeaderBytes)
	if strs {
		for k, v := range m {
			n += int64(len(k) + len(v))
		}
	}
	return n
}

// keySetBytes is the size of a map used as a set, such as an image's exposed
// ports: its slots and, when strs, its keys.
func keySetBytes[V any](m map[string]V, strs bool) int64 {
	if m == nil {
		return 0
	}
	n := mapBytes(len(m), stringHeaderBytes+int64(unsafe.Sizeof(*new(V))))
	if strs {
		for k := range m {
			n += int64(len(k))
		}
	}
	return n
}

// mountedFilesBytes is the memory a slice of mounted files holds: its array and
// the names. It counts none of what the files' handles refer to.
func mountedFilesBytes(files []MountedFile) int64 {
	return mountedFilesArrayBytes(files) + mountedFilesNamesBytes(files)
}

// mountedFilesArrayBytes is the memory of the array of a slice of mounted
// files alone. Two arrays that hold the same files, as the recipe's and the
// evaluated mount's do, share the names' bytes, which count once.
func mountedFilesArrayBytes(files []MountedFile) int64 {
	return int64(cap(files)) * int64(unsafe.Sizeof(MountedFile{}))
}

// mountedFilesNamesBytes is the memory of the names of a slice of mounted files.
func mountedFilesNamesBytes(files []MountedFile) int64 {
	var n int64
	for i := range files {
		n += int64(len(files[i].Name))
	}
	return n
}

// mountedFilesOwnBytes is what a mount's source of files holds that the mount
// allocated, and so counts: the source and the array of its files, and the names,
// except what the mount refers to and another container's mount allocated
// (mountedFilesShare).
func mountedFilesOwnBytes(files *FilesMountSource, shared mountedFilesShare) int64 {
	var n int64
	if shared&filesArrayShared == 0 {
		n += int64(unsafe.Sizeof(*files)) + mountedFilesArrayBytes(files.Files)
	}
	if shared&filesNamesShared == 0 {
		n += mountedFilesNamesBytes(files.Files)
	}
	return n
}

// mountsHoldNamesOf is whether a mount holds the very strings that name the
// recipe's files: the mount that evaluating the recipe installs holds a copy of
// its array that refers to the same strings. A mount that was decoded beside a
// decoded recipe holds strings of its own, and the recipe's are another copy.
func mountsHoldNamesOf(mounts ContainerMounts, files []MountedFile) bool {
	if len(files) == 0 {
		return false
	}
	for i := range mounts {
		src := mounts[i].FilesSource
		if src == nil || len(src.Files) != len(files) {
			continue
		}
		same := true
		for j := range files {
			if unsafe.StringData(src.Files[j].Name) != unsafe.StringData(files[j].Name) {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	return false
}

// mountedFilesRecipe is the withMountedFiles recipe that a container's lazy
// operation is, or that it wraps when the container was restored from storage.
func mountedFilesRecipe(lazy Lazy[*Container]) *ContainerWithMountedFilesLazy {
	var op any = lazy
	if restore, ok := lazy.(*ContainerRestoreLazy); ok && restore.recipe != nil {
		op = restore.recipe
	}
	recipe, _ := op.(*ContainerWithMountedFilesLazy)
	return recipe
}

// mountsShareFiles is whether a mount holds files as the array they are, so
// that the memory is counted once.
func mountsShareFiles(mounts ContainerMounts, files []MountedFile) bool {
	if len(files) == 0 {
		return false
	}
	for i := range mounts {
		if src := mounts[i].FilesSource; src != nil && len(src.Files) > 0 && &src.Files[0] == &files[0] {
			return true
		}
	}
	return false
}

func serviceBindingsBytes(bindings ServiceBindings) int64 {
	n := int64(cap(bindings)) * int64(unsafe.Sizeof(ServiceBinding{}))
	for i := range bindings {
		n += int64(len(bindings[i].Hostname)) + int64(cap(bindings[i].Aliases))*stringHeaderBytes
		for _, alias := range bindings[i].Aliases {
			n += int64(len(alias))
		}
	}
	return n
}

var _ dagql.CachePayloadSizer = (*Container)(nil)

// CachePayloadBytes reports what the container holds in memory: its struct, its
// image configuration, its mounts, secrets, sockets, ports and services, the
// operation bytes it retains, a fixed allowance for its lazy operation and the
// part state of its row. A container derived from another refers to
// memory that the other allocated and counts, and counts none of it: the
// strings of a configuration its parent's (configShared), and the source, the
// array and the names of a mount of files (filesShared). The marks are made
// where the copies are, so the size reads nothing of the container's parent.
func (container *Container) CachePayloadBytes() int64 {
	if container == nil {
		return 0
	}
	n := int64(unsafe.Sizeof(Container{}))
	n += stringHeaderBytes // the container's own stored parts, a map header

	cfg := &container.Config
	strs := !container.configShared
	if strs {
		n += int64(len(cfg.User) + len(cfg.WorkingDir))
	}
	n += stringSliceBytes(cfg.Env, strs) + stringSliceBytes(cfg.Entrypoint, strs) + stringSliceBytes(cfg.Cmd, strs)
	n += stringMapBytes(cfg.Labels, strs) + keySetBytes(cfg.ExposedPorts, strs) + keySetBytes(cfg.Volumes, strs)

	n += stringSliceBytes(container.EnabledGPUs, true) + stringSliceBytes(container.VolatileEnv, true) + stringSliceBytes(container.SystemEnvNames, true)
	n += int64(len(container.ImageRef)) + int64(len(container.Platform.OS)+len(container.Platform.Architecture)+len(container.Platform.Variant))
	n += stringSliceBytes(container.DefaultTerminalCmd.Args, true) + stringSliceBytes(container.DefaultTerminalCmd.Batch, true)

	n += int64(cap(container.Mounts)) * int64(unsafe.Sizeof(ContainerMount{}))
	for i := range container.Mounts {
		mnt := &container.Mounts[i]
		n += int64(len(mnt.Target))
		if mnt.DirectorySource != nil {
			n += containerMountDirectoryBytes
		}
		if mnt.FileSource != nil {
			n += containerMountFileBytes
		}
		if mnt.CacheSource != nil {
			n += int64(unsafe.Sizeof(*mnt.CacheSource))
		}
		if mnt.VolumeSource != nil {
			n += int64(unsafe.Sizeof(*mnt.VolumeSource))
		}
		if mnt.TmpfsSource != nil {
			n += int64(unsafe.Sizeof(*mnt.TmpfsSource))
		}
		if files := mnt.FilesSource; files != nil {
			n += mountedFilesOwnBytes(files, mnt.filesShared)
		}
	}

	n += int64(cap(container.Secrets)) * int64(unsafe.Sizeof(ContainerSecret{}))
	for i := range container.Secrets {
		n += int64(len(container.Secrets[i].EnvName) + len(container.Secrets[i].MountPath))
	}
	n += int64(cap(container.Sockets)) * int64(unsafe.Sizeof(ContainerSocket{}))
	for i := range container.Sockets {
		n += int64(len(container.Sockets[i].ContainerPath))
	}
	n += int64(cap(container.Ports)) * int64(unsafe.Sizeof(Port{}))
	n += int64(cap(container.Annotations)) * elemBytes(container.Annotations)
	n += serviceBindingsBytes(container.Services)

	// The operation bytes a restored value retains, and the allowances.
	n += int64(cap(container.lazyJSON))
	if len(container.storedParts) > 0 {
		n += mapBytes(len(container.storedParts), stringHeaderBytes+int64(unsafe.Sizeof(containerStoredPart{})))
	}
	n += containerBorrowedPartsBytes
	if lazy := container.lazyOpForRouting(); lazy != nil {
		n += containerLazyBytes
		// The recipe of a mount of files keeps its files, and the mount holds
		// the same array until the recipe is evaluated, which installs a copy
		// in the mount (WithMountedFiles): then the recipe's array is a second
		// allocation, one the mount's count doesn't have. The copy refers to the
		// strings of the recipe's names, so those count once, with the mount's,
		// while a mount holds the same strings, and not at all when they are the
		// files' (namesOfFiles). A container restored from storage has strings of
		// its own in the recipe and in the mount, and counts both.
		if files := mountedFilesRecipe(lazy); files != nil && !mountsShareFiles(container.Mounts, files.Files) {
			if files.namesOfFiles || mountsHoldNamesOf(container.Mounts, files.Files) {
				n += mountedFilesArrayBytes(files.Files)
			} else {
				n += mountedFilesBytes(files.Files)
			}
		}
	}
	// The part state of the container's row, which grows with the groups it ran:
	// the cell, and the gate with its entries. It is read from the gate under the
	// gate's own lock (dagql.PartHost.StateBytes).
	n += container.partHost.Load().StateBytes()
	if container.acquiredOutput.Load() != nil {
		n += acquiredOutputBytes
	}
	if container.FS != nil {
		n += containerFSBytes
	}
	if container.MetaSnapshot != nil {
		n += containerMetaSnapshotBytes
	}
	return n
}

// filesystemOutputBytes is what a Directory or File holds beyond its recipe's
// contents: its struct, its accessors, its service bindings and kind string,
// and a fixed allowance for its lazy operation.
func filesystemOutputBytes(self any, platform Platform, services ServiceBindings, lazyKind string, hasLazy bool) int64 {
	var n int64
	switch v := self.(type) {
	case *Directory:
		n = int64(unsafe.Sizeof(Directory{}))
		if v.Dir != nil {
			n += filesystemPathBytes
		}
		if v.Snapshot != nil {
			n += directorySnapshotBytes
		}
	case *File:
		n = int64(unsafe.Sizeof(File{}))
		if v.File != nil {
			n += filesystemPathBytes
		}
		if v.Snapshot != nil {
			n += fileSnapshotBytes
		}
	}
	n += int64(len(platform.OS)+len(platform.Architecture)+len(platform.Variant)) + int64(len(lazyKind))
	n += serviceBindingsBytes(services)
	if hasLazy {
		n += filesystemLazyBytes
	}
	return n
}

var _ dagql.CachePayloadSizer = (*ModuleObject)(nil)

// CachePayloadBytes reports what the object holds in memory: its struct and its
// fields' names and values, each value counted shallowly, so that a field that
// holds a result or a list of them counts its handles and not what they refer
// to.
func (obj *ModuleObject) CachePayloadBytes() int64 {
	if obj == nil {
		return 0
	}
	n := int64(unsafe.Sizeof(ModuleObject{}))
	if obj.Fields != nil {
		n += mapBytes(len(obj.Fields), stringHeaderBytes+interfaceBytes)
	}
	for name, value := range obj.Fields {
		n += int64(len(name)) + shallowValueBytes(value, 0)
	}
	return n
}

// shallowValueBytes is the memory a field value holds in the object, beyond the
// interface that holds it: a string or a slice is boxed, so its header counts
// with its bytes, and a list's or a record's entries count, to a few levels. A
// value of any other kind counts as one word.
func shallowValueBytes(value any, depth int) int64 {
	if depth > 3 {
		return 0
	}
	switch v := value.(type) {
	case nil:
		return 0
	case string:
		return stringHeaderBytes + int64(len(v))
	case []byte:
		return sliceHeaderBytes + int64(cap(v))
	case []any:
		n := sliceHeaderBytes + int64(cap(v))*interfaceBytes
		for _, item := range v {
			n += shallowValueBytes(item, depth+1)
		}
		return n
	case map[string]any:
		n := mapBytes(len(v), stringHeaderBytes+interfaceBytes)
		for k, item := range v {
			n += int64(len(k)) + shallowValueBytes(item, depth+1)
		}
		return n
	default:
		return pointerBytes
	}
}

var _ dagql.CachePayloadSizer = (*Module)(nil)

// CachePayloadBytes reports what the module holds in memory beyond the results
// it refers to: its struct, its names and its handles to type definitions.
func (mod *Module) CachePayloadBytes() int64 {
	if mod == nil {
		return 0
	}
	n := int64(unsafe.Sizeof(Module{}))
	n += int64(len(mod.NameField) + len(mod.OriginalName) + len(mod.Description) + len(mod.AsModuleVariantDigest))
	// Each element is a result and its class, held inline.
	n += int64(cap(mod.ObjectDefs))*elemBytes(mod.ObjectDefs) +
		int64(cap(mod.InterfaceDefs))*elemBytes(mod.InterfaceDefs) +
		int64(cap(mod.EnumDefs))*elemBytes(mod.EnumDefs)
	n += int64(cap(mod.LegacyArgCustomizations)) * pointerBytes
	if mod.WorkspaceConfig != nil {
		n += mapBytes(len(mod.WorkspaceConfig), stringHeaderBytes+interfaceBytes)
	}
	for k, v := range mod.WorkspaceConfig {
		n += int64(len(k)) + shallowValueBytes(v, 0)
	}
	return n
}
