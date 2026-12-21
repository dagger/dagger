package core

import (
	"unsafe"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/heapmodel"
)

// The sizers of the module type definitions and of the git values. Like the
// others of this package (cache_payload_bytes.go) each adds up what its value
// holds and follows no reference to another cached result: a field that is a
// result, or an array of them, counts its handles, and the result it refers to
// counts what it holds. They count each allocation at what the allocator takes
// for it (heapmodel.AllocBytes), because the values hold many short strings,
// such as the names and the commit hashes of refs, and a string of 40 bytes takes
// 48.

// structBytes is what the allocator takes for a value of type T that holds
// pointers.
func structBytes[T any]() int64 {
	var zero T
	return heapmodel.AllocBytes(int64(unsafe.Sizeof(zero)), true)
}

// stringBytes is what the allocator takes for the bytes of the strings.
func stringBytes(ss ...string) int64 {
	var n int64
	for _, s := range ss {
		n += heapmodel.AllocBytes(int64(len(s)), false)
	}
	return n
}

// arrayBytes is what the allocator takes for the array of a slice, at its
// capacity: its elements count as the slice's handles, and not what they refer
// to.
func arrayBytes[E any](s []E) int64 {
	var zero E
	return heapmodel.AllocBytes(int64(cap(s))*int64(unsafe.Sizeof(zero)), true)
}

// stringPointerBytes is the memory of a string that a pointer holds: its header,
// allocated alone, and its bytes.
func stringPointerBytes(s *string) int64 {
	if s == nil {
		return 0
	}
	return structBytes[string]() + stringBytes(*s)
}

var (
	_ dagql.CachePayloadSizer = (*TypeDef)(nil)
	_ dagql.CachePayloadSizer = (*ObjectTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*FieldTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*InterfaceTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*ScalarTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*ListTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*InputTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*EnumTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*EnumMemberTypeDef)(nil)
	_ dagql.CachePayloadSizer = (*Function)(nil)
	_ dagql.CachePayloadSizer = (*FunctionArg)(nil)
	_ dagql.CachePayloadSizer = (*SourceMap)(nil)
	_ dagql.CachePayloadSizer = (*GitRepository)(nil)
	_ dagql.CachePayloadSizer = (*GitRef)(nil)
	_ dagql.CachePayloadSizer = (*GitCommit)(nil)
)

// CachePayloadBytes reports what the type definition holds: its struct and its
// name.
func (typeDef *TypeDef) CachePayloadBytes() int64 {
	if typeDef == nil {
		return 0
	}
	return structBytes[TypeDef]() + stringBytes(typeDef.Name)
}

// CachePayloadBytes reports what the object definition holds: its struct, its
// names and the arrays of its fields and functions.
func (obj *ObjectTypeDef) CachePayloadBytes() int64 {
	if obj == nil {
		return 0
	}
	n := structBytes[ObjectTypeDef]() + stringBytes(obj.Name, obj.Description, obj.SourceModuleName, obj.OriginalName)
	n += arrayBytes(obj.Fields) + arrayBytes(obj.Functions) + stringPointerBytes(obj.Deprecated)
	if obj.Collection != nil {
		n += structBytes[CollectionConfig]() + stringBytes(obj.Collection.Keys, obj.Collection.Get, obj.Collection.Delta)
	}
	return n
}

// CachePayloadBytes reports what the field definition holds: its struct and its
// names.
func (field *FieldTypeDef) CachePayloadBytes() int64 {
	if field == nil {
		return 0
	}
	return structBytes[FieldTypeDef]() + stringBytes(field.Name, field.Description, field.OriginalName) + stringPointerBytes(field.Deprecated)
}

// CachePayloadBytes reports what the interface definition holds: its struct, its
// names and the array of its functions.
func (iface *InterfaceTypeDef) CachePayloadBytes() int64 {
	if iface == nil {
		return 0
	}
	return structBytes[InterfaceTypeDef]() + stringBytes(iface.Name, iface.Description, iface.SourceModuleName, iface.OriginalName) + arrayBytes(iface.Functions)
}

// CachePayloadBytes reports what the scalar definition holds: its struct and its
// names.
func (typeDef *ScalarTypeDef) CachePayloadBytes() int64 {
	if typeDef == nil {
		return 0
	}
	return structBytes[ScalarTypeDef]() + stringBytes(typeDef.Name, typeDef.Description, typeDef.OriginalName, typeDef.SourceModuleName)
}

// CachePayloadBytes reports what the list definition holds: its struct.
func (typeDef *ListTypeDef) CachePayloadBytes() int64 {
	if typeDef == nil {
		return 0
	}
	return structBytes[ListTypeDef]()
}

// CachePayloadBytes reports what the input definition holds: its struct, its
// name and the array of its fields.
func (typeDef *InputTypeDef) CachePayloadBytes() int64 {
	if typeDef == nil {
		return 0
	}
	return structBytes[InputTypeDef]() + stringBytes(typeDef.Name) + arrayBytes(typeDef.Fields)
}

// CachePayloadBytes reports what the enum definition holds: its struct, its names
// and the array of its members.
func (enum *EnumTypeDef) CachePayloadBytes() int64 {
	if enum == nil {
		return 0
	}
	return structBytes[EnumTypeDef]() + stringBytes(enum.Name, enum.Description, enum.SourceModuleName, enum.OriginalName) + arrayBytes(enum.Members)
}

// CachePayloadBytes reports what the enum member holds: its struct and its names.
func (enumValue *EnumMemberTypeDef) CachePayloadBytes() int64 {
	if enumValue == nil {
		return 0
	}
	return structBytes[EnumMemberTypeDef]() + stringBytes(enumValue.Name, enumValue.Value, enumValue.Description, enumValue.OriginalName) + stringPointerBytes(enumValue.Deprecated)
}

// CachePayloadBytes reports what the function holds: its struct, its names and the
// array of its arguments.
func (fn *Function) CachePayloadBytes() int64 {
	if fn == nil {
		return 0
	}
	return structBytes[Function]() + stringBytes(fn.Name, fn.Description, fn.SourceModuleName, fn.ParentOriginalName, fn.OriginalName) +
		arrayBytes(fn.Args) + stringPointerBytes(fn.Deprecated)
}

// CachePayloadBytes reports what the argument holds: its struct, its names, its
// default value and its ignore patterns.
func (arg *FunctionArg) CachePayloadBytes() int64 {
	if arg == nil {
		return 0
	}
	n := structBytes[FunctionArg]() + stringBytes(arg.Name, arg.Description, arg.DefaultPath, arg.DefaultAddress, arg.OriginalName)
	n += heapmodel.AllocBytes(int64(cap(arg.DefaultValue)), false) + arrayBytes(arg.Ignore) + stringBytes(arg.Ignore...) + stringPointerBytes(arg.Deprecated)
	return n
}

// CachePayloadBytes reports what the source map holds: its struct and its names.
func (sourceMap *SourceMap) CachePayloadBytes() int64 {
	if sourceMap == nil {
		return 0
	}
	return structBytes[SourceMap]() + stringBytes(sourceMap.Module, sourceMap.Filename, sourceMap.URL)
}

// CachePayloadBytes reports what the repository holds: its struct, its URL and the
// refs of its remote listing, which it holds alone: a ref that a git ref or a git
// commit has from the listing is one of these, and counts with them. The listing
// is replaced when a session lists the repository's refs again, under the
// repository's lock, and not changed in place. That lock is held across the
// listing (LoadRemote runs ls-remote under it), and a sizer does not wait for it:
// a repository that is listing counts without its listing.
//
// A local repository loads its listing before it is returned, and counts it. A
// remote repository is returned with an empty listing, which LoadRemote fills in
// when a resolver first needs it, after the repository is published. Nothing
// measures a repository again, so those refs count only when the repository is
// decoded. The profile of a second workload's engine at rest holds 2.94 MiB under
// its repositories' listings, whether they were loaded before publication, when
// decoded or afterwards, so that is the most this gap leaves out there, under 0.5%
// of its heap.
func (repo *GitRepository) CachePayloadBytes() int64 {
	if repo == nil {
		return 0
	}
	var remote, completeRemote *gitutil.Remote
	var session string
	if repo.remoteMu.TryLock() {
		remote, completeRemote, session = repo.Remote, repo.completeRemote, repo.remoteSession
		repo.remoteMu.Unlock()
	}
	n := structBytes[GitRepository]() + stringBytes(string(repo.URL.Value), session) + arrayBytes(repo.Remotes)
	for _, registered := range repo.Remotes {
		n += stringBytes(registered.Name, registered.URL, registered.PushURL)
	}
	n += stringPointerBytes(repo.UpstreamRemote)
	if remote != nil {
		n += gitRemoteBytes(remote)
	}
	if completeRemote != nil {
		n += gitRemoteBytes(completeRemote)
	}
	return n
}

// gitRemoteBytes is the memory of a remote listing: its struct, the array of its
// refs, each ref with its two strings, and its symbolic refs. Its head is a ref of
// the list or one made for the listing, and is not counted.
func gitRemoteBytes(remote *gitutil.Remote) int64 {
	n := structBytes[gitutil.Remote]() + arrayBytes(remote.Refs)
	for _, ref := range remote.Refs {
		if ref != nil {
			n += structBytes[gitutil.Ref]() + stringBytes(ref.Name, ref.SHA)
		}
	}
	if remote.Symrefs != nil {
		n += mapBytes(len(remote.Symrefs), 2*stringHeaderBytes)
		for name, target := range remote.Symrefs {
			n += stringBytes(name, target)
		}
	}
	return n
}

// CachePayloadBytes reports what the git ref holds: its struct. A ref that comes
// from the repository's listing is counted with the repository. The decoders, the
// merge base, the history walk and the lookups by name or by hash (the schema's
// gitRefResult) each make a ref of their own, a struct and two strings, which this
// does not count. They are too many places to mark each one where it allocates, as
// a container's copies are, and the profiles of two engines at rest hold under 3
// KiB of such refs.
func (ref *GitRef) CachePayloadBytes() int64 {
	if ref == nil {
		return 0
	}
	return structBytes[GitRef]()
}

// CachePayloadBytes reports what the git commit holds: its struct and the
// metadata it has read, where the commit object that the metadata was parsed from
// counts once, by its length, whatever it holds (GitCommitMetadata.rawBytes): the
// names, the emails, the message and the hashes of the tree and the parents are
// substrings of it, and a signature that the metadata has no field for stays
// with them. Its two dates are strings of their own, and its hash is counted
// once, though its short form and its ref's hash are the same bytes. The commit's
// own refs are not counted (GitRef.CachePayloadBytes).
//
// The metadata's lock is held while the commit is read (Metadata mounts the
// repository under it), and a sizer does not wait for it: a commit that is being
// read counts without its metadata. A commit measures once, when it is published,
// and a log that fills in the metadata of the commits it returned afterwards
// (PrefillMetadata, from the schema's log field) is not measured again, so the
// metadata of those commits does not count. The profiles of two engines at rest
// hold no commit metadata.
func (commit *GitCommit) CachePayloadBytes() int64 {
	if commit == nil {
		return 0
	}
	n := structBytes[GitCommit]()
	var meta *GitCommitMetadata
	if commit.metadataMu.TryLock() {
		meta = commit.metadata
		commit.metadataMu.Unlock()
	}
	if meta != nil {
		n += structBytes[GitCommitMetadata]() + heapmodel.AllocBytes(int64(meta.rawBytes), false) +
			stringBytes(meta.SHA, meta.AuthoredDate, meta.CommittedDate) + arrayBytes(meta.ParentSHAs)
	}
	return n
}
