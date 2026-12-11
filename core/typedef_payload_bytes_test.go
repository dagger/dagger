package core

import (
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/heapmodel"
)

// Each type definition reports its struct, and adds the strings and the arrays it
// holds, an array at its capacity and a string at what the allocator takes for it.
func TestTypeDefinitionSizersCountWhatTheValueHolds(t *testing.T) {
	t.Parallel()

	var (
		nilFunction *Function
		nilArg      *FunctionArg
		nilObject   *ObjectTypeDef
		nilRepo     *GitRepository
	)
	require.Zero(t, nilFunction.CachePayloadBytes())
	require.Zero(t, nilArg.CachePayloadBytes())
	require.Zero(t, nilObject.CachePayloadBytes())
	require.Zero(t, nilRepo.CachePayloadBytes())

	long := strings.Repeat("n", 100)
	reason := strings.Repeat("r", 50)

	fnFloor := (&Function{}).CachePayloadBytes()
	require.Equal(t, structBytes[Function](), fnFloor)
	require.Equal(t, fnFloor+stringBytes(long), (&Function{Name: long}).CachePayloadBytes())
	require.Equal(t, fnFloor+stringBytes(long, long, long), (&Function{Description: long, OriginalName: long, ParentOriginalName: long}).CachePayloadBytes())
	require.Equal(t, fnFloor+stringPointerBytes(&reason), (&Function{Deprecated: &reason}).CachePayloadBytes())
	args := make(dagql.ObjectResultArray[*FunctionArg], 2, 7)
	require.Equal(t, fnFloor+arrayBytes(args), (&Function{Args: args}).CachePayloadBytes())
	require.Greater(t, arrayBytes(args), arrayBytes(args[:2:2]), "an array counts at its capacity and not its length")

	argFloor := (&FunctionArg{}).CachePayloadBytes()
	require.Equal(t, structBytes[FunctionArg](), argFloor)
	ignore := []string{long, "**/.git"}
	arg := &FunctionArg{Name: long, DefaultValue: JSON(long), Ignore: ignore}
	require.Equal(t, argFloor+stringBytes(long)+stringBytes(long)+arrayBytes(ignore)+stringBytes(ignore...), arg.CachePayloadBytes())

	objFloor := (&ObjectTypeDef{}).CachePayloadBytes()
	require.Equal(t, structBytes[ObjectTypeDef](), objFloor)
	fields := make(dagql.ObjectResultArray[*FieldTypeDef], 3, 4)
	functions := make(dagql.ObjectResultArray[*Function], 5)
	require.Equal(t, objFloor+stringBytes(long)+arrayBytes(fields)+arrayBytes(functions), (&ObjectTypeDef{Name: long, Fields: fields, Functions: functions}).CachePayloadBytes())
	require.Equal(t, objFloor+structBytes[CollectionConfig]()+stringBytes(long), (&ObjectTypeDef{Collection: &CollectionConfig{Keys: long}}).CachePayloadBytes())

	require.Equal(t, structBytes[TypeDef]()+stringBytes(long), (&TypeDef{Name: long}).CachePayloadBytes())
	require.Equal(t, structBytes[ListTypeDef](), (&ListTypeDef{}).CachePayloadBytes())
	require.Equal(t, structBytes[InputTypeDef]()+stringBytes(long)+arrayBytes(fields), (&InputTypeDef{Name: long, Fields: fields}).CachePayloadBytes())
	require.Equal(t, structBytes[ScalarTypeDef]()+stringBytes(long, long), (&ScalarTypeDef{Name: long, Description: long}).CachePayloadBytes())
	members := make(dagql.ObjectResultArray[*EnumMemberTypeDef], 2, 6)
	require.Equal(t, structBytes[EnumTypeDef]()+stringBytes(long)+arrayBytes(members), (&EnumTypeDef{Name: long, Members: members}).CachePayloadBytes())
	require.Equal(t, structBytes[EnumMemberTypeDef]()+stringBytes(long, long)+stringPointerBytes(&reason), (&EnumMemberTypeDef{Name: long, Value: long, Deprecated: &reason}).CachePayloadBytes())
	require.Equal(t, structBytes[FieldTypeDef]()+stringBytes(long), (&FieldTypeDef{Name: long}).CachePayloadBytes())
	require.Equal(t, structBytes[InterfaceTypeDef]()+stringBytes(long)+arrayBytes(functions), (&InterfaceTypeDef{Name: long, Functions: functions}).CachePayloadBytes())
	require.Equal(t, structBytes[SourceMap]()+stringBytes(long, long, long), (&SourceMap{Module: long, Filename: long, URL: long}).CachePayloadBytes())
}

// A repository counts the refs of its listing, each with its two strings, and a
// git ref counts none of them, because its ref is one of the repository's.
func TestGitSizersCountTheRefsOfTheListingOnce(t *testing.T) {
	t.Parallel()

	refs := []*gitutil.Ref{
		{Name: "refs/heads/main", SHA: strings.Repeat("a", 40)},
		{Name: "refs/tags/v1.0.0", SHA: strings.Repeat("b", 40)},
	}
	bare := (&GitRepository{}).CachePayloadBytes()
	require.Equal(t, structBytes[GitRepository](), bare)
	repo := &GitRepository{Remote: &gitutil.Remote{Refs: refs}}
	withRefs := repo.CachePayloadBytes()
	perRef := structBytes[gitutil.Ref]() + stringBytes(refs[0].Name, refs[0].SHA)
	require.Greater(t, withRefs, bare+perRef, "the listing counts its struct, its array and its refs")
	more := &GitRepository{Remote: &gitutil.Remote{Refs: append(refs[:2:2], &gitutil.Ref{Name: "refs/heads/dev", SHA: strings.Repeat("c", 40)})}}
	require.Greater(t, more.CachePayloadBytes(), withRefs, "a ref more is more bytes")

	ref := &GitRef{Ref: refs[0]}
	require.Equal(t, structBytes[GitRef](), ref.CachePayloadBytes())
	commit := &GitCommit{Ref: refs[0]}
	require.Equal(t, structBytes[GitCommit](), commit.CachePayloadBytes())
}

// signedCommitObject is a commit object as git prints it, with a signature of
// signatureBytes characters in a header that the metadata has no field for.
func signedCommitObject(signatureBytes int) string {
	object := "tree " + strings.Repeat("a", 40) + "\n" +
		"parent " + strings.Repeat("b", 40) + "\n" +
		"author An Author <author@example.com> 1667499276 -0700\n" +
		"committer A Committer <committer@example.com> 1667499276 -0700\n"
	if signatureBytes > 0 {
		object += "gpgsig -----BEGIN PGP SIGNATURE-----\n \n " + strings.Repeat("s", signatureBytes) + "\n -----END PGP SIGNATURE-----\n"
	}
	return object + "\nA message that says what the change does.\n"
}

// The metadata of a commit holds substrings of the commit object it was parsed
// from, so the object stays in memory whole while any field does, and the commit
// counts it once, by its length, signature included. The fields themselves add
// nothing.
func TestGitCommitCountsTheObjectItsMetadataWasParsedFrom(t *testing.T) {
	t.Parallel()

	sha := strings.Repeat("c", 40)
	size := func(object string) (int64, *GitCommitMetadata) {
		meta, err := parseGitCommitMetadata(sha, object)
		require.NoError(t, err)
		commit := &GitCommit{Ref: &gitutil.Ref{SHA: sha}, metadata: meta}
		return commit.CachePayloadBytes(), meta
	}
	unsigned := signedCommitObject(0)
	signed := signedCommitObject(6000)
	unsignedBytes, meta := size(unsigned)
	signedBytes, signedMeta := size(signed)

	// The premise of counting the object: the fields are not copies.
	within := func(field string) bool {
		object, start := unsafe.StringData(signed), uintptr(unsafe.Pointer(unsafe.StringData(field)))
		return start >= uintptr(unsafe.Pointer(object)) && start+uintptr(len(field)) <= uintptr(unsafe.Pointer(object))+uintptr(len(signed))
	}
	for name, field := range map[string]string{"tree": signedMeta.TreeSHA, "parent": signedMeta.ParentSHAs[0], "author": signedMeta.AuthorName,
		"email": signedMeta.AuthorEmail, "committer": signedMeta.CommitterName, "message": signedMeta.Message} {
		require.True(t, within(field), "the %s is a substring of the commit object", name)
	}

	require.Equal(t, int64(len(unsigned)), int64(meta.rawBytes))
	require.Equal(t, structBytes[GitCommit]()+structBytes[GitCommitMetadata]()+heapmodel.AllocBytes(int64(len(signed)), false)+
		stringBytes(sha, signedMeta.AuthoredDate, signedMeta.CommittedDate)+arrayBytes(signedMeta.ParentSHAs), signedBytes)
	require.GreaterOrEqual(t, signedBytes-unsignedBytes, int64(6000), "the signature stays in memory with the fields, and counts")
}

// The sizers follow no reference to another cached result: a definition that holds
// a handle to a large definition is as large as one that holds none.
func TestTypeDefinitionSizersFollowNoHandle(t *testing.T) {
	ctx, _, cache, srv, _ := executionFixture(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*TypeDef]{}))
	big := attachTransferObject(t, ctx, cache, srv, "operation-execution", "typedef", &TypeDef{Name: strings.Repeat("t", 5000)})
	require.NotNil(t, big.Self())

	require.Equal(t, (&Function{}).CachePayloadBytes(), (&Function{ReturnType: big, AuthoredReturnType: big}).CachePayloadBytes())
	require.Equal(t, (&FunctionArg{}).CachePayloadBytes(), (&FunctionArg{TypeDef: big}).CachePayloadBytes())
	require.Equal(t, (&FieldTypeDef{}).CachePayloadBytes(), (&FieldTypeDef{TypeDef: big}).CachePayloadBytes())
	require.Equal(t, (&ListTypeDef{}).CachePayloadBytes(), (&ListTypeDef{ElementTypeDef: big}).CachePayloadBytes())
}

// LoadRemote holds a repository's lock while it lists the remote's refs, and
// Metadata holds a commit's while it reads the commit. A sizer is called while a
// value is published and must not wait for a network call or a mount, so it
// counts what it can see without the lock.
func TestGitSizersDoNotWaitForALockHeldAcrossAnOperation(t *testing.T) {
	t.Parallel()

	sizeWithin := func(t *testing.T, name string, size func() int64) int64 {
		t.Helper()
		done := make(chan int64, 1)
		go func() { done <- size() }()
		select {
		case n := <-done:
			return n
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the sizer waited for a lock that its holder keeps while it works", name)
			return 0
		}
	}

	repo := &GitRepository{Remote: &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/heads/main", SHA: strings.Repeat("a", 40)}}}}
	listed := repo.CachePayloadBytes()
	repo.remoteMu.Lock()
	listing := sizeWithin(t, "repository", repo.CachePayloadBytes)
	repo.remoteMu.Unlock()
	require.Equal(t, structBytes[GitRepository](), listing, "a repository that is listing counts without its listing")
	require.Greater(t, listed, listing)

	commit := &GitCommit{metadata: &GitCommitMetadata{SHA: strings.Repeat("d", 40)}}
	read := commit.CachePayloadBytes()
	commit.metadataMu.Lock()
	reading := sizeWithin(t, "commit", commit.CachePayloadBytes)
	commit.metadataMu.Unlock()
	require.Equal(t, structBytes[GitCommit](), reading)
	require.Greater(t, read, reading)
}
