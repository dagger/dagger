package core

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	containerdfs "github.com/containerd/continuity/fs"
	bkcontenthash "github.com/dagger/dagger/engine/contenthash"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/dagger/dagger/util/patternmatcher"
	"github.com/dustin/go-humanize"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
	"github.com/moby/go-archive"
	"github.com/moby/go-archive/chrootarchive"
	"github.com/moby/go-archive/compression"
)

// Directory is a content-addressed directory.
type Directory struct {
	filesystemOutput
	transferPending *persistedDirectoryPayload
	// transferShell is set when the directory decoded from another engine's
	// record without its recipe, and never changes after.
	transferShell bool
	// completedElsewhere is set when the directory decoded from another
	// engine's record of an operation that completed there, and never
	// changes after.
	completedElsewhere bool
	// filesDigest is the hash of the files under the directory's root,
	// without the root, for a directory rooted below / whose content digest
	// was made from that hash and its root (GetContentHashFromDirectory). A
	// copy keeps those files and not where they were rooted, so a copy of the
	// directory is keyed by it. It is set before the directory is published,
	// or when it is decoded, and never changes after.
	filesDigest digest.Digest
	Platform    Platform
	// Services necessary to provision the directory.
	Services ServiceBindings

	// sparseParts is what this read's own tree keeps of the fetches of its
	// parts (WithGitSparsePartRead). It's on the directory and not on its
	// recipe, which one held as another engine's record doesn't have.
	sparseParts gitSparseParts

	storedDiagnostics *storedSnapshotDiagnostics
	stored            *storedSnapshot
	Lazy              Lazy[*Directory]

	// Retained operation bytes for snapshot restore and acquired values.
	lazyKind string
	lazyJSON json.RawMessage

	Dir      *LazyAccessor[string, *Directory] // a selected subdir of the rootfs of the on-disk Result, if any
	Snapshot *LazyAccessor[bkcache.ImmutableRef, *Directory]
}

func (*Directory) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Directory",
		NonNull:   true,
	}
}

func (*Directory) TypeDescription() string {
	return "A directory."
}

var _ dagql.OnReleaser = (*Directory)(nil)
var _ dagql.HasDependencyResults = (*Directory)(nil)
var _ dagql.HasDependencyResultsKinds = (*Directory)(nil)
var _ dagql.HasLazyEvaluation = (*Directory)(nil)

var _ dagql.CachePayloadSizer = (*Directory)(nil)

// CachePayloadBytes reports the new-file contents and saved operation bytes
// the directory keeps in memory, and the part state of its row. New-file
// contents stay after evaluation as its recipe.
func (dir *Directory) CachePayloadBytes() int64 {
	if dir == nil {
		return 0
	}
	// The part state is read first, because the gate's lock is taken in it and
	// the sizer holds nothing when it takes it.
	n := dir.partHost.Load().StateBytes()
	dir.outputMu.RLock()
	defer dir.outputMu.RUnlock()
	n += int64(cap(dir.lazyJSON)) + filesystemOutputBytes(dir, dir.Platform, dir.Services, dir.lazyKind, dir.Lazy != nil)
	if dir.transferPending != nil {
		n += int64(len(dir.transferPending.LazyJSON))
	}
	if lazy, ok := dir.Lazy.(*DirectoryWithNewFileLazy); ok {
		n += int64(len(lazy.Content))
	}
	return n
}

func (dir *Directory) OnRelease(ctx context.Context) error {
	if dir == nil || dir.Snapshot == nil {
		return nil
	}
	snapshot, ok := dir.Snapshot.Peek()
	if ok && snapshot != nil {
		return snapshot.Release(ctx)
	}
	return nil
}

func (dir *Directory) AttachDependencyResults(
	ctx context.Context,
	self dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	depsWithKinds, err := dir.AttachDependencyResultsKinds(ctx, self, attach)
	if err != nil {
		return nil, err
	}
	deps := make([]dagql.AnyResult, 0, len(depsWithKinds))
	for _, dep := range depsWithKinds {
		deps = append(deps, dep.Result)
	}
	return deps, nil
}

func (dir *Directory) AttachDependencyResultsKinds(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.DependencyResult, error) {
	if dir == nil {
		return nil, nil
	}
	return attachFilesystemDependencyResultsKinds(ctx, "directory", dir.Services, dir.Lazy, attach)
}

func (dir *Directory) LazyEvalFunc() dagql.LazyEvalFunc {
	if dir == nil {
		return nil
	}
	return dir.filesystemOutput.lazyEvalFunc("Directory", func() (bool, *lazyEvalBody) {
		lazy := dir.Lazy
		if lazy == nil {
			return dir.transferPending != nil, nil
		}
		_, opens := lazy.(*DirectoryRestoreLazy)
		return dir.transferPending != nil, &lazyEvalBody{
			evaluated: lazy.IsEvaluated,
			evaluate:  func(ctx context.Context) error { return lazy.Evaluate(ctx, dir) },
			opens:     opens,
		}
	})
}

func (dir *Directory) snapshotIdentity() (string, bool) {
	if dir == nil {
		return "", false
	}
	dir.outputMu.RLock()
	defer dir.outputMu.RUnlock()
	return dir.snapshotIdentityLocked()
}

func (dir *Directory) snapshotIdentityLocked() (string, bool) {
	if dir == nil {
		return "", false
	}
	if dir.Snapshot != nil {
		if snapshot, ok := dir.Snapshot.Peek(); ok && snapshot != nil {
			return snapshot.SnapshotID(), true
		}
	}
	if dir.stored != nil {
		return dir.stored.SnapshotID, true
	}
	return "", false
}

func (dir *Directory) CacheUsageSize(ctx context.Context, provider dagql.CacheUsageSizeProvider, identity string) (int64, bool, error) {
	if dir == nil {
		return 0, false, nil
	}
	if dir.Snapshot != nil {
		if snapshot, ok := dir.Snapshot.Peek(); ok && snapshot != nil && snapshot.SnapshotID() == identity {
			size, err := snapshot.Size(ctx)
			return size, err == nil, err
		}
	}
	if dir.stored != nil && dir.stored.SnapshotID == identity && provider != nil {
		size, err := provider.SnapshotSize(ctx, identity)
		return size, err == nil, err
	}
	return 0, false, nil
}

func (dir *Directory) CacheUsageIdentities() []string {
	if identity, ok := dir.snapshotIdentity(); ok {
		return []string{identity}
	}
	return nil
}

func (dir *Directory) PersistedSnapshotRefLinks() []dagql.PersistedSnapshotRefLink {
	if identity, ok := dir.snapshotIdentity(); ok {
		return []dagql.PersistedSnapshotRefLink{{RefKey: identity, Role: "snapshot"}}
	}
	return nil
}

const (
	persistedDirectoryFormSnapshot = "snapshot"
	persistedDirectoryFormLazy     = "lazy"
)

const (
	persistedDirectoryLazyKindScratch                       = "scratch"
	persistedDirectoryLazyKindContainerRootFS               = "container.rootfs"
	persistedDirectoryLazyKindContainerDirectory            = "container.directory"
	persistedDirectoryLazyKindWithDirectory                 = "directory.withDirectory"
	persistedDirectoryLazyKindWithDirectoryDockerfileCompat = "directory.__withDirectoryDockerfileCompat"
	persistedDirectoryLazyKindWithPatchFile                 = "directory.withPatchFile"
	persistedDirectoryLazyKindWithNewFile                   = "directory.withNewFile"
	persistedDirectoryLazyKindWithFile                      = "directory.withFile"
	persistedDirectoryLazyKindWithFiles                     = "directory.withFiles"
	persistedDirectoryLazyKindWithTimestamps                = "directory.withTimestamps"
	persistedDirectoryLazyKindWithNewDirectory              = "directory.withNewDirectory"
	persistedDirectoryLazyKindSubdirectory                  = "directory.directory"
	persistedDirectoryLazyKindDiff                          = "directory.diff"
	persistedDirectoryLazyKindWithChanges                   = "directory.withChanges"
	persistedDirectoryLazyKindWithout                       = "directory.without"
	persistedDirectoryLazyKindWithSymlink                   = "directory.withSymlink"
	persistedDirectoryLazyKindChown                         = "directory.chown"
)

type persistedDirectoryPayload struct {
	ValueKnown     bool                      `json:"valueKnown,omitempty"`
	OperationState string                    `json:"operationState,omitempty"`
	Form           string                    `json:"form"`
	Dir            string                    `json:"dir,omitempty"`
	FilesDigest    digest.Digest             `json:"filesDigest,omitempty"`
	Platform       Platform                  `json:"platform"`
	Services       []persistedServiceBinding `json:"services,omitempty"`
	LazyKind       string                    `json:"lazyKind,omitempty"`
	LazyJSON       json.RawMessage           `json:"lazyJSON,omitempty"`
}

func (dir *Directory) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	if dir == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted directory: nil directory")
	}
	unlock, err := dir.lockForPersistence()
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	defer unlock()
	if dir.transferPending != nil {
		return encodePersistedObjectPayload(dir.transferPending)
	}
	payload, links, err := dir.persistedPayloadLocked(ctx, enc)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted directory payload: %w", err)
	}
	return dagql.PersistedObjectEncoding{JSON: payloadJSON, SnapshotLinks: links}, nil
}

// DescribePersistedParts describes the directory's part from the payload
// EncodePersistedObject builds. A pending transfer, which is encoded as it
// was received, isn't described here.
func (dir *Directory) DescribePersistedParts(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedPartsDescription, bool, error) {
	if dir == nil {
		return dagql.PersistedPartsDescription{}, false, nil
	}
	unlock, err := dir.lockForPersistence()
	if err != nil {
		return dagql.PersistedPartsDescription{}, false, err
	}
	defer unlock()
	if dir.transferPending != nil {
		return dagql.PersistedPartsDescription{}, false, nil
	}
	payload, links, err := dir.persistedPayloadLocked(ctx, enc)
	if err != nil {
		return dagql.PersistedPartsDescription{}, false, err
	}
	return foreignFamilyCodec("Directory").describeLivePayload(enc, &partPayload{directory: payload}, links)
}

// persistedPayloadLocked builds the directory's native payload and the
// snapshot links its encoding carries. It requires the directory's
// persistence lock.
func (dir *Directory) persistedPayloadLocked(ctx context.Context, enc *dagql.PersistEncodeContext) (persistedDirectoryPayload, []dagql.PersistedSnapshotRefLink, error) {
	valueKnown := false
	dirPath := ""
	if dir.Dir != nil {
		if peekedDir, ok := dir.Dir.Peek(); ok {
			dirPath = peekedDir
			valueKnown = true
		}
	}
	services, err := encodePersistedServiceBindings(enc, "directory", dir.Services)
	if err != nil {
		return persistedDirectoryPayload{}, nil, err
	}
	payload := persistedDirectoryPayload{
		ValueKnown:  valueKnown,
		Dir:         dirPath,
		FilesDigest: dir.filesDigest,
		Platform:    dir.Platform,
		Services:    services,
	}
	if identity, ok := dir.snapshotIdentityLocked(); ok {
		payload.Form = persistedDirectoryFormSnapshot
		payload.LazyKind = dir.lazyKind
		payload.LazyJSON = dir.lazyJSON
		var recipe Lazy[*Directory]
		if dir.Lazy != nil {
			if _, restored := dir.Lazy.(*DirectoryRestoreLazy); !restored {
				recipe = dir.Lazy
			}
		}
		if recipe != nil {
			payload.LazyKind, payload.LazyJSON, err = encodePersistedDirectoryLazy(ctx, enc, recipe)
			if err != nil {
				return persistedDirectoryPayload{}, nil, err
			}
		}
		return payload, []dagql.PersistedSnapshotRefLink{{
			RefKey: identity,
			Role:   "snapshot",
		}}, nil
	}
	if dir.Lazy != nil {
		payload.Form = persistedDirectoryFormLazy
		if dir.completedElsewhere {
			// Its operation completed on the engine it came from, though not
			// here: a record of it says so, as the one it came in did.
			payload.OperationState = "evaluated"
		}
		payload.LazyKind, payload.LazyJSON, err = encodePersistedDirectoryLazy(ctx, enc, dir.Lazy)
		if err != nil {
			return persistedDirectoryPayload{}, nil, err
		}
		return payload, nil, nil
	}
	slog.Error(
		"encode persisted directory: neither snapshot nor lazy op is available",
		"dir", dirPath,
		"platform", dir.Platform,
		"services", len(dir.Services),
	)
	return persistedDirectoryPayload{}, nil, fmt.Errorf("%w: encode persisted directory: missing snapshot and lazy op", dagql.ErrPersistStateNotReady)
}

//nolint:dupl // symmetric with decodePersistedFileWithSnapshotRole in file.go; sharing hides type specifics
func decodePersistedDirectoryWithSnapshotRole(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage, snapshotRole string) (*Directory, error) {
	var persisted persistedDirectoryPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted directory payload: %w", err)
	}
	services, err := decodePersistedServiceBindings(ctx, dec, "directory", persisted.Services)
	if err != nil {
		return nil, err
	}

	dir := &Directory{
		filesDigest: persisted.FilesDigest,
		Platform:    persisted.Platform,
		Services:    services,
		Dir:         new(LazyAccessor[string, *Directory]),
		Snapshot:    new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	defer func() {
		dir.outputMu.Lock()
		dir.OutputRev++ // private decoded output, before publication
		dir.outputMu.Unlock()
	}()
	dir.completedElsewhere = persisted.OperationState == "evaluated"
	// A record from another engine that holds no download address decodes
	// as local persistence decodes a pending directory: its recipe armed.
	if persisted.Form == transferPending && persisted.LazyKind != "" && dec.ArmRecipe() {
		if err := foreignFamilyCodec("Directory").ValidateForeign(dagql.PersistedPayloadVisit{Payload: payload, Call: dec.Call()}); err != nil {
			return nil, err
		}
		persisted.Form = persistedDirectoryFormLazy
	}
	if persisted.Dir != "" && persisted.Form != transferPending {
		dir.SetPath(persisted.Dir)
	}
	switch persisted.Form {
	case transferPending:
		if err := foreignFamilyCodec("Directory").ValidateForeign(dagql.PersistedPayloadVisit{Payload: payload, Call: dec.Call()}); err != nil {
			return nil, err
		}
		dir.transferPending = &persisted
		dir.transferShell = true
		if persisted.ValueKnown {
			dir.SetPath(persisted.Dir)
		}
		return dir, nil
	case persistedDirectoryFormSnapshot:
		link, err := loadPersistedSnapshotLinkByResultID(ctx, dec, "directory", snapshotRole)
		if err != nil {
			return nil, err
		}
		dir.stored = &storedSnapshot{SnapshotID: link.RefKey}
		dir.lazyKind = persisted.LazyKind
		dir.lazyJSON = slices.Clone(persisted.LazyJSON)
		dir.storedDiagnostics = newStoredSnapshotDiagnostics()
		dir.SetPath(persisted.Dir)
		dir.Lazy = &DirectoryRestoreLazy{LazyState: NewLazyState()}
		return dir, nil
	case persistedDirectoryFormLazy:
		if persisted.LazyKind == "" {
			return nil, fmt.Errorf("decode persisted directory payload: missing lazy kind")
		}
		lazy, err := decodePersistedDirectoryLazy(ctx, dec, persisted.LazyKind, persisted.LazyJSON)
		if err != nil {
			return nil, err
		}
		dir.Lazy = lazy
		return dir, nil
	default:
		return nil, fmt.Errorf("decode persisted directory payload: unsupported form %q", persisted.Form)
	}
}

func (*Directory) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	return decodePersistedDirectoryWithSnapshotRole(ctx, dec, payload, "snapshot")
}

// PartTransferShell reports whether the directory decoded from another
// engine's record without its recipe, so that its content comes only through
// part acquisition.
func (dir *Directory) PartTransferShell() bool { return dir.transferShell }

// OperationCompletedElsewhere reports whether the directory decoded from
// another engine's record of an operation that completed there.
func (dir *Directory) OperationCompletedElsewhere() bool { return dir.completedElsewhere }

// FilesDigest is the hash of the files under the directory's root, without
// the root, or "" when the directory has none apart from its content digest: a
// directory rooted at / is keyed by its files alone, and one whose content
// digest wasn't made from its files has none.
func (dir *Directory) FilesDigest() digest.Digest {
	if dir == nil {
		return ""
	}
	return dir.filesDigest
}

// SetFilesDigest records the files hash GetContentHashFromDirectory returned
// with the content digest given to the directory's result. It is for a
// directory its call has just made, before the result is returned: a
// published directory never changes it.
func (dir *Directory) SetFilesDigest(dgst digest.Digest) { dir.filesDigest = dgst }

func loadCanonicalScratchDirectory(ctx context.Context) (string, bkcache.ImmutableRef, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("load canonical scratch directory: %w", err)
	}
	scratchSnapshot, err := query.SnapshotManager().Scratch(ctx)
	if err != nil {
		return "", nil, err
	}
	return "/", scratchSnapshot, nil
}

type DirectoryWithDirectoryLazy struct {
	LazyState
	Parent      dagql.ObjectResult[*Directory]
	DestDir     string
	Source      dagql.ObjectResult[*Directory]
	SourcePath  string
	Filter      CopyFilter
	Owner       string
	Permissions *int
	// DeclaredPlatform is the platform Directory.withPlatform declares the
	// result as made for, when it is that declaration: evaluated, the result
	// also takes the identity the declaration has with Source's inputs'
	// contents known (DeclaredPlatformDigest).
	DeclaredPlatform *Platform
}

type DirectoryWithDirectoryDockerfileCompatLazy struct {
	LazyState
	Parent                           dagql.ObjectResult[*Directory]
	DestDir                          string
	SrcPath                          string
	Source                           dagql.ObjectResult[*Directory]
	Filter                           CopyFilter
	Owner                            string
	Permissions                      *int
	FollowSymlink                    bool
	DirCopyContents                  bool
	AttemptUnpackDockerCompatibility bool
	CreateDestPath                   bool
	AllowWildcard                    bool
	AllowEmptyWildcard               bool
	AlwaysReplaceExistingDestPaths   bool
}

// PatchConflict configures how withPatch handles hunks that no longer apply
// to the target content.
type PatchConflict string

var PatchConflicts = dagql.NewEnum[PatchConflict]()

var (
	PatchConflictFail = PatchConflicts.Register("FAIL",
		"Fail the operation if any part of the patch does not apply.")
	PatchConflictLeaveMarkers = PatchConflicts.Register("LEAVE_CONFLICT_MARKERS",
		"Apply the hunks that fit and insert conflict markers where hunks no longer match, instead of failing.")
)

func (PatchConflict) Type() *ast.Type {
	return &ast.Type{
		NamedType: "PatchConflict",
		NonNull:   true,
	}
}

func (t PatchConflict) TypeDescription() string {
	return "How to handle patch hunks that no longer apply to the target content."
}

func (t PatchConflict) Decoder() dagql.InputDecoder {
	return PatchConflicts
}

func (t PatchConflict) ToLiteral() call.Literal {
	return PatchConflicts.Literal(t)
}

type DirectoryWithPatchFileLazy struct {
	LazyState
	Parent     dagql.ObjectResult[*Directory]
	Patch      dagql.ObjectResult[*File]
	OnConflict PatchConflict
}

type DirectoryWithNewFileLazy struct {
	LazyState
	Parent      dagql.ObjectResult[*Directory]
	Dest        string
	Content     []byte
	Permissions fs.FileMode
	Ownership   *Ownership
}

type DirectoryWithFileLazy struct {
	LazyState
	Parent                           dagql.ObjectResult[*Directory]
	DestPath                         string
	Source                           dagql.ObjectResult[*File]
	Permissions                      *int
	Owner                            string
	DoNotCreateDestPath              bool
	AttemptUnpackDockerCompatibility bool
}

type DirectoryWithFilesLazy struct {
	LazyState
	Parent      dagql.ObjectResult[*Directory]
	DestPaths   []string
	Sources     []dagql.ObjectResult[*File]
	Permissions *int
}

type DirectoryWithTimestampsLazy struct {
	LazyState
	Parent    dagql.ObjectResult[*Directory]
	Timestamp int
}

type DirectoryWithNewDirectoryLazy struct {
	LazyState
	Parent      dagql.ObjectResult[*Directory]
	Dest        string
	Permissions fs.FileMode
}

type DirectorySubdirectoryLazy struct {
	ResolveBrokenSymlinks bool
	LazyState
	Parent dagql.ObjectResult[*Directory]
	Subdir string
}

type DirectoryDiffLazy struct {
	LazyState
	Parent dagql.ObjectResult[*Directory]
	Other  dagql.ObjectResult[*Directory]
}

type DirectoryWithChangesLazy struct {
	LazyState
	Parent  dagql.ObjectResult[*Directory]
	Changes dagql.ObjectResult[*Changeset]
}

type DirectoryWithoutLazy struct {
	LazyState
	Parent dagql.ObjectResult[*Directory]
	Paths  []string
}

type DirectoryWithSymlinkLazy struct {
	LazyState
	Parent   dagql.ObjectResult[*Directory]
	Target   string
	LinkName string
}

type DirectoryChownLazy struct {
	LazyState
	Parent    dagql.ObjectResult[*Directory]
	ChownPath string
	Owner     string
}

type persistedDirectoryWithDirectoryLazy struct {
	ParentResultID   uint64     `json:"parentResultID"`
	DestDir          string     `json:"destDir"`
	SourceResultID   uint64     `json:"sourceResultID"`
	SourcePath       string     `json:"sourcePath,omitempty"`
	Filter           CopyFilter `json:"filter"`
	Owner            string     `json:"owner,omitempty"`
	Permissions      *int       `json:"permissions,omitempty"`
	DeclaredPlatform *Platform  `json:"declaredPlatform,omitempty"`
}

type persistedDirectoryWithDirectoryDockerfileCompatLazy struct {
	ParentResultID                   uint64     `json:"parentResultID"`
	DestDir                          string     `json:"destDir"`
	SrcPath                          string     `json:"srcPath,omitempty"`
	SourceResultID                   uint64     `json:"sourceResultID"`
	Filter                           CopyFilter `json:"filter"`
	Owner                            string     `json:"owner,omitempty"`
	Permissions                      *int       `json:"permissions,omitempty"`
	FollowSymlink                    bool       `json:"followSymlink,omitempty"`
	DirCopyContents                  bool       `json:"dirCopyContents,omitempty"`
	AttemptUnpackDockerCompatibility bool       `json:"attemptUnpackDockerCompatibility,omitempty"`
	CreateDestPath                   bool       `json:"createDestPath,omitempty"`
	AllowWildcard                    bool       `json:"allowWildcard,omitempty"`
	AllowEmptyWildcard               bool       `json:"allowEmptyWildcard,omitempty"`
	AlwaysReplaceExistingDestPaths   bool       `json:"alwaysReplaceExistingDestPaths,omitempty"`
}

type persistedDirectoryWithPatchFileLazy struct {
	ParentResultID uint64        `json:"parentResultID"`
	PatchResultID  uint64        `json:"patchResultID"`
	OnConflict     PatchConflict `json:"onConflict,omitempty"`
}

type persistedDirectoryWithNewFileLazy struct {
	ParentResultID uint64      `json:"parentResultID"`
	Dest           string      `json:"dest"`
	Content        []byte      `json:"content"`
	Permissions    fs.FileMode `json:"permissions"`
	Ownership      *Ownership  `json:"ownership,omitempty"`
}

type persistedDirectoryWithFileLazy struct {
	ParentResultID                   uint64 `json:"parentResultID"`
	DestPath                         string `json:"destPath"`
	SourceResultID                   uint64 `json:"sourceResultID"`
	Permissions                      *int   `json:"permissions,omitempty"`
	Owner                            string `json:"owner,omitempty"`
	DoNotCreateDestPath              bool   `json:"doNotCreateDestPath,omitempty"`
	AttemptUnpackDockerCompatibility bool   `json:"attemptUnpackDockerCompatibility,omitempty"`
}

type persistedDirectoryWithFilesLazy struct {
	ParentResultID  uint64   `json:"parentResultID"`
	DestPaths       []string `json:"destPaths"`
	SourceResultIDs []uint64 `json:"sourceResultIDs"`
	Permissions     *int     `json:"permissions,omitempty"`
}

type persistedDirectoryWithTimestampsLazy struct {
	ParentResultID uint64 `json:"parentResultID"`
	Timestamp      int    `json:"timestamp"`
}

type persistedDirectoryWithNewDirectoryLazy struct {
	ParentResultID uint64      `json:"parentResultID"`
	Dest           string      `json:"dest"`
	Permissions    fs.FileMode `json:"permissions"`
}

type persistedDirectorySubdirectoryLazy struct {
	ResolveBrokenSymlinks bool   `json:"resolveBrokenSymlinks,omitempty"`
	ParentResultID        uint64 `json:"parentResultID"`
	Subdir                string `json:"subdir"`
}

type persistedDirectoryDiffLazy struct {
	ParentResultID uint64 `json:"parentResultID"`
	OtherResultID  uint64 `json:"otherResultID"`
}

type persistedDirectoryWithChangesLazy struct {
	ParentResultID  uint64 `json:"parentResultID"`
	ChangesResultID uint64 `json:"changesResultID"`
}

type persistedDirectoryWithoutLazy struct {
	ParentResultID uint64   `json:"parentResultID"`
	Paths          []string `json:"paths"`
}

type persistedDirectoryWithSymlinkLazy struct {
	ParentResultID uint64 `json:"parentResultID"`
	Target         string `json:"target"`
	LinkName       string `json:"linkName"`
}

type persistedDirectoryChownLazy struct {
	ParentResultID uint64 `json:"parentResultID"`
	ChownPath      string `json:"chownPath"`
	Owner          string `json:"owner"`
}

func attachDirectoryResult(attach func(dagql.AnyResult) (dagql.AnyResult, error), res dagql.ObjectResult[*Directory], label string) (dagql.ObjectResult[*Directory], error) {
	attached, err := attach(res)
	if err != nil {
		return dagql.ObjectResult[*Directory]{}, fmt.Errorf("%s: %w", label, err)
	}
	typed, ok := attached.(dagql.ObjectResult[*Directory])
	if !ok {
		return dagql.ObjectResult[*Directory]{}, fmt.Errorf("%s: unexpected result %T", label, attached)
	}
	return typed, nil
}

func attachFileResult(attach func(dagql.AnyResult) (dagql.AnyResult, error), res dagql.ObjectResult[*File], label string) (dagql.ObjectResult[*File], error) {
	attached, err := attach(res)
	if err != nil {
		return dagql.ObjectResult[*File]{}, fmt.Errorf("%s: %w", label, err)
	}
	typed, ok := attached.(dagql.ObjectResult[*File])
	if !ok {
		return dagql.ObjectResult[*File]{}, fmt.Errorf("%s: unexpected result %T", label, attached)
	}
	return typed, nil
}

func encodePersistedDirectoryLazy(ctx context.Context, enc *dagql.PersistEncodeContext, lazy Lazy[*Directory]) (string, json.RawMessage, error) {
	switch lazy := lazy.(type) {
	case *DirectoryScratchLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindScratch, payload, err

	case *DirectoryGitCommitTreeLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindGitCommitTree, payload, err

	case *DirectoryGitTreeLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		if lazy.KeepGitDir {
			return persistedDirectoryLazyKindGitFullCheckout, payload, err
		}
		return persistedDirectoryLazyKindGitTree, payload, err

	case *DirectoryGitBundleImportLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindGitBundleImport, payload, err

	case *DirectoryGitSparseFilesLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindGitSparseFiles, payload, err

	case *DirectoryGitCleanedLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindGitCleaned, payload, err

	case *ContainerRootFSLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindContainerRootFS, payload, err
	case *ContainerDirectoryLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindContainerDirectory, payload, err
	case *DirectoryWithDirectoryLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithDirectory, payload, err
	case *DirectoryWithDirectoryDockerfileCompatLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithDirectoryDockerfileCompat, payload, err
	case *DirectoryWithPatchFileLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithPatchFile, payload, err
	case *DirectoryWithNewFileLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithNewFile, payload, err
	case *DirectoryWithFileLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithFile, payload, err
	case *DirectoryWithFilesLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithFiles, payload, err
	case *DirectoryWithTimestampsLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithTimestamps, payload, err
	case *DirectoryWithNewDirectoryLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithNewDirectory, payload, err
	case *DirectorySubdirectoryLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindSubdirectory, payload, err
	case *DirectoryDiffLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindDiff, payload, err
	case *DirectoryWithChangesLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithChanges, payload, err
	case *DirectoryWithoutLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithout, payload, err
	case *DirectoryWithSymlinkLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWithSymlink, payload, err
	case *DirectoryChownLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindChown, payload, err
	case *DirectoryExtractLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindExtract, payload, err
	case *DirectoryMergeChangesetsLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindMergeChangesets, payload, err
	case *DirectoryGitCommitLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindGitCommit, payload, err
	case *DirectoryWorkspacePullLazy:
		payload, err := lazy.EncodePersisted(ctx, enc)
		return persistedDirectoryLazyKindWorkspacePull, payload, err
	default:
		return "", nil, fmt.Errorf("encode persisted directory lazy: unsupported lazy type %T", lazy)
	}
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func decodePersistedDirectoryLazy(ctx context.Context, dec *dagql.PersistDecodeContext, lazyKind string, payload json.RawMessage) (Lazy[*Directory], error) {
	switch lazyKind {
	case persistedDirectoryLazyKindScratch:
		if err := validateDirectoryScratchPayload(payload); err != nil {
			return nil, err
		}
		return &DirectoryScratchLazy{LazyState: NewLazyState()}, nil

	case persistedDirectoryLazyKindGitCommitTree:
		return decodeDirectoryGitCommitTreeLazy(ctx, dec, payload)

	case persistedDirectoryLazyKindGitTree:
		return decodeDirectoryGitTreeLazy(ctx, dec, payload, false)

	case persistedDirectoryLazyKindGitFullCheckout:
		return decodeDirectoryGitTreeLazy(ctx, dec, payload, true)

	case persistedDirectoryLazyKindGitBundleImport:
		return decodeDirectoryGitBundleImportLazy(ctx, dec, payload)

	case persistedDirectoryLazyKindGitSparseFiles:
		return decodeDirectoryGitSparseFilesLazy(ctx, dec, payload)

	case persistedDirectoryLazyKindGitCleaned:
		return decodeDirectoryGitCleanedLazy(ctx, dec, payload)

	case persistedDirectoryLazyKindExtract:
		return decodeDirectoryExtractLazy(ctx, dec, payload)

	case persistedDirectoryLazyKindContainerRootFS:
		var persisted persistedContainerRootFSLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted container rootfs lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Container](ctx, dec, persisted.ParentResultID, "container rootfs parent")
		if err != nil {
			return nil, err
		}
		return &ContainerRootFSLazy{LazyState: NewLazyState(), Parent: parent}, nil
	case persistedDirectoryLazyKindContainerDirectory:
		var persisted persistedContainerDirectoryLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted container directory lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Container](ctx, dec, persisted.ParentResultID, "container directory parent")
		if err != nil {
			return nil, err
		}
		return &ContainerDirectoryLazy{LazyState: NewLazyState(), Parent: parent, Path: persisted.Path, ResolveBrokenSymlinks: persisted.ResolveBrokenSymlinks}, nil
	case persistedDirectoryLazyKindWithDirectory:
		var persisted persistedDirectoryWithDirectoryLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withDirectory lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withDirectory parent")
		if err != nil {
			return nil, err
		}
		source, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.SourceResultID, "directory withDirectory source")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithDirectoryLazy{
			LazyState:        NewLazyState(),
			Parent:           parent,
			DestDir:          persisted.DestDir,
			Source:           source,
			SourcePath:       persisted.SourcePath,
			Filter:           persisted.Filter,
			Owner:            persisted.Owner,
			Permissions:      persisted.Permissions,
			DeclaredPlatform: persisted.DeclaredPlatform,
		}, nil
	case persistedDirectoryLazyKindWithDirectoryDockerfileCompat:
		var persisted persistedDirectoryWithDirectoryDockerfileCompatLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory __withDirectoryDockerfileCompat lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory __withDirectoryDockerfileCompat parent")
		if err != nil {
			return nil, err
		}
		source, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.SourceResultID, "directory __withDirectoryDockerfileCompat source")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithDirectoryDockerfileCompatLazy{
			LazyState:                        NewLazyState(),
			Parent:                           parent,
			DestDir:                          persisted.DestDir,
			SrcPath:                          persisted.SrcPath,
			Source:                           source,
			Filter:                           persisted.Filter,
			Owner:                            persisted.Owner,
			Permissions:                      persisted.Permissions,
			FollowSymlink:                    persisted.FollowSymlink,
			DirCopyContents:                  persisted.DirCopyContents,
			AttemptUnpackDockerCompatibility: persisted.AttemptUnpackDockerCompatibility,
			CreateDestPath:                   persisted.CreateDestPath,
			AllowWildcard:                    persisted.AllowWildcard,
			AllowEmptyWildcard:               persisted.AllowEmptyWildcard,
			AlwaysReplaceExistingDestPaths:   persisted.AlwaysReplaceExistingDestPaths,
		}, nil
	case persistedDirectoryLazyKindWithPatchFile:
		var persisted persistedDirectoryWithPatchFileLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withPatchFile lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withPatchFile parent")
		if err != nil {
			return nil, err
		}
		patch, err := loadPersistedObjectResultByResultID[*File](ctx, dec, persisted.PatchResultID, "directory withPatchFile patch")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithPatchFileLazy{LazyState: NewLazyState(), Parent: parent, Patch: patch, OnConflict: persisted.OnConflict}, nil
	case persistedDirectoryLazyKindWithNewFile:
		var persisted persistedDirectoryWithNewFileLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withNewFile lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withNewFile parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithNewFileLazy{
			LazyState:   NewLazyState(),
			Parent:      parent,
			Dest:        persisted.Dest,
			Content:     persisted.Content,
			Permissions: persisted.Permissions,
			Ownership:   persisted.Ownership,
		}, nil
	case persistedDirectoryLazyKindWithFile:
		var persisted persistedDirectoryWithFileLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withFile lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withFile parent")
		if err != nil {
			return nil, err
		}
		source, err := loadPersistedObjectResultByResultID[*File](ctx, dec, persisted.SourceResultID, "directory withFile source")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithFileLazy{
			LazyState:                        NewLazyState(),
			Parent:                           parent,
			DestPath:                         persisted.DestPath,
			Source:                           source,
			Permissions:                      persisted.Permissions,
			Owner:                            persisted.Owner,
			DoNotCreateDestPath:              persisted.DoNotCreateDestPath,
			AttemptUnpackDockerCompatibility: persisted.AttemptUnpackDockerCompatibility,
		}, nil
	case persistedDirectoryLazyKindWithFiles:
		return decodeDirectoryWithFilesLazy(ctx, dec, payload)
	case persistedDirectoryLazyKindWithTimestamps:
		var persisted persistedDirectoryWithTimestampsLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withTimestamps lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withTimestamps parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithTimestampsLazy{LazyState: NewLazyState(), Parent: parent, Timestamp: persisted.Timestamp}, nil
	case persistedDirectoryLazyKindWithNewDirectory:
		var persisted persistedDirectoryWithNewDirectoryLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withNewDirectory lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withNewDirectory parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithNewDirectoryLazy{LazyState: NewLazyState(), Parent: parent, Dest: persisted.Dest, Permissions: persisted.Permissions}, nil
	case persistedDirectoryLazyKindSubdirectory:
		var persisted persistedDirectorySubdirectoryLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory directory lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory subdirectory parent")
		if err != nil {
			return nil, err
		}
		return &DirectorySubdirectoryLazy{LazyState: NewLazyState(), Parent: parent, Subdir: persisted.Subdir, ResolveBrokenSymlinks: persisted.ResolveBrokenSymlinks}, nil
	case persistedDirectoryLazyKindDiff:
		var persisted persistedDirectoryDiffLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory diff lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory diff parent")
		if err != nil {
			return nil, err
		}
		other, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.OtherResultID, "directory diff other")
		if err != nil {
			return nil, err
		}
		return &DirectoryDiffLazy{LazyState: NewLazyState(), Parent: parent, Other: other}, nil
	case persistedDirectoryLazyKindWithChanges:
		var persisted persistedDirectoryWithChangesLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withChanges lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withChanges parent")
		if err != nil {
			return nil, err
		}
		changes, err := loadPersistedObjectResultByResultID[*Changeset](ctx, dec, persisted.ChangesResultID, "directory withChanges changes")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithChangesLazy{LazyState: NewLazyState(), Parent: parent, Changes: changes}, nil
	case persistedDirectoryLazyKindWithout:
		var persisted persistedDirectoryWithoutLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory without lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory without parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithoutLazy{LazyState: NewLazyState(), Parent: parent, Paths: persisted.Paths}, nil
	case persistedDirectoryLazyKindWithSymlink:
		var persisted persistedDirectoryWithSymlinkLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory withSymlink lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withSymlink parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryWithSymlinkLazy{LazyState: NewLazyState(), Parent: parent, Target: persisted.Target, LinkName: persisted.LinkName}, nil
	case persistedDirectoryLazyKindChown:
		var persisted persistedDirectoryChownLazy
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted directory chown lazy: %w", err)
		}
		parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory chown parent")
		if err != nil {
			return nil, err
		}
		return &DirectoryChownLazy{LazyState: NewLazyState(), Parent: parent, ChownPath: persisted.ChownPath, Owner: persisted.Owner}, nil
	case persistedDirectoryLazyKindMergeChangesets:
		return decodeDirectoryMergeChangesetsLazy(ctx, dec, payload)
	case persistedDirectoryLazyKindGitCommit:
		return decodeDirectoryGitCommitLazy(ctx, dec, payload)
	case persistedDirectoryLazyKindWorkspacePull:
		return decodeDirectoryWorkspacePullLazy(ctx, dec, payload)
	default:
		return nil, fmt.Errorf("decode persisted directory lazy payload: unsupported lazy kind %q", lazyKind)
	}
}

func (lazy *DirectoryWithDirectoryLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withDirectory", func(ctx context.Context) error {
		if err := dir.withDirectory(ctx, lazy.Parent, lazy.DestDir, lazy.Source, lazy.SourcePath, lazy.Filter, lazy.Owner, lazy.Permissions, nil); err != nil {
			return err
		}
		if lazy.DeclaredPlatform == nil {
			return nil
		}
		// Copying Source evaluated it and its inputs, so the contents they
		// learned on the way count now, as they do for a declaration made
		// after them, such as one on an engine that merged them.
		frame, err := lazy.Source.ResultCall()
		if err != nil {
			return err
		}
		dig, err := DeclaredPlatformDigest(ctx, frame, *lazy.DeclaredPlatform)
		if err != nil {
			return err
		}
		if host := dir.PartHostBinding(); host != nil {
			return host.SetContentDigestAfterEvaluation(ctx, dig, dagql.ExtraDigestLabelPlatform)
		}
		return nil
	})
}

func (lazy *DirectoryWithDirectoryLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withDirectory parent")
	if err != nil {
		return nil, err
	}
	source, err := attachDirectoryResult(attach, lazy.Source, "attach directory withDirectory source")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	lazy.Source = source
	return []dagql.AnyResult{parent, source}, nil
}

func (lazy *DirectoryWithDirectoryLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withDirectory parent")
	if err != nil {
		return nil, err
	}
	sourceID, err := encodePersistedObjectRef(enc, lazy.Source, "directory withDirectory source")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithDirectoryLazy{
		ParentResultID:   parentID,
		DestDir:          lazy.DestDir,
		SourceResultID:   sourceID,
		SourcePath:       lazy.SourcePath,
		Filter:           lazy.Filter,
		Owner:            lazy.Owner,
		Permissions:      lazy.Permissions,
		DeclaredPlatform: lazy.DeclaredPlatform,
	})
}

func (lazy *DirectoryWithDirectoryDockerfileCompatLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withDirectoryDockerfileCompat", func(ctx context.Context) error {
		return dir.WithDirectoryDockerfileCompat(
			ctx,
			lazy.Parent,
			lazy.DestDir,
			lazy.SrcPath,
			lazy.Source,
			lazy.Filter,
			lazy.Owner,
			lazy.Permissions,
			lazy.FollowSymlink,
			lazy.DirCopyContents,
			lazy.AttemptUnpackDockerCompatibility,
			lazy.CreateDestPath,
			lazy.AllowWildcard,
			lazy.AllowEmptyWildcard,
			lazy.AlwaysReplaceExistingDestPaths,
		)
	})
}

func (lazy *DirectoryWithDirectoryDockerfileCompatLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withDirectoryDockerfileCompat parent")
	if err != nil {
		return nil, err
	}
	source, err := attachDirectoryResult(attach, lazy.Source, "attach directory withDirectoryDockerfileCompat source")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	lazy.Source = source
	return []dagql.AnyResult{parent, source}, nil
}

func (lazy *DirectoryWithDirectoryDockerfileCompatLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withDirectoryDockerfileCompat parent")
	if err != nil {
		return nil, err
	}
	sourceID, err := encodePersistedObjectRef(enc, lazy.Source, "directory withDirectoryDockerfileCompat source")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithDirectoryDockerfileCompatLazy{
		ParentResultID:                   parentID,
		DestDir:                          lazy.DestDir,
		SrcPath:                          lazy.SrcPath,
		SourceResultID:                   sourceID,
		Filter:                           lazy.Filter,
		Owner:                            lazy.Owner,
		Permissions:                      lazy.Permissions,
		FollowSymlink:                    lazy.FollowSymlink,
		DirCopyContents:                  lazy.DirCopyContents,
		AttemptUnpackDockerCompatibility: lazy.AttemptUnpackDockerCompatibility,
		CreateDestPath:                   lazy.CreateDestPath,
		AllowWildcard:                    lazy.AllowWildcard,
		AllowEmptyWildcard:               lazy.AllowEmptyWildcard,
		AlwaysReplaceExistingDestPaths:   lazy.AlwaysReplaceExistingDestPaths,
	})
}

func (lazy *DirectoryWithPatchFileLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withPatchFile", func(ctx context.Context) error {
		return dir.applyPatchFileResult(ctx, lazy.Parent, lazy.Patch, lazy.OnConflict)
	})
}

func (lazy *DirectoryWithPatchFileLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withPatchFile parent")
	if err != nil {
		return nil, err
	}
	patch, err := attachFileResult(attach, lazy.Patch, "attach directory withPatchFile patch")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	lazy.Patch = patch
	return []dagql.AnyResult{parent, patch}, nil
}

func (lazy *DirectoryWithPatchFileLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withPatchFile parent")
	if err != nil {
		return nil, err
	}
	patchID, err := encodePersistedObjectRef(enc, lazy.Patch, "directory withPatchFile patch")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithPatchFileLazy{ParentResultID: parentID, PatchResultID: patchID, OnConflict: lazy.OnConflict})
}

func (lazy *DirectoryWithNewFileLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withNewFile", func(ctx context.Context) error {
		return dir.WithNewFile(ctx, lazy.Parent, lazy.Dest, lazy.Content, lazy.Permissions, lazy.Ownership)
	})
}

func (lazy *DirectoryWithNewFileLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withNewFile parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryWithNewFileLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withNewFile parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithNewFileLazy{
		ParentResultID: parentID,
		Dest:           lazy.Dest,
		Content:        lazy.Content,
		Permissions:    lazy.Permissions,
		Ownership:      lazy.Ownership,
	})
}

func (lazy *DirectoryWithFileLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withFile", func(ctx context.Context) error {
		return dir.WithFile(ctx, lazy.Parent, lazy.DestPath, lazy.Source, lazy.Permissions, lazy.Owner, lazy.DoNotCreateDestPath, lazy.AttemptUnpackDockerCompatibility)
	})
}

func (lazy *DirectoryWithFileLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withFile parent")
	if err != nil {
		return nil, err
	}
	source, err := attachFileResult(attach, lazy.Source, "attach directory withFile source")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	lazy.Source = source
	return []dagql.AnyResult{parent, source}, nil
}

func (lazy *DirectoryWithFileLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withFile parent")
	if err != nil {
		return nil, err
	}
	sourceID, err := encodePersistedObjectRef(enc, lazy.Source, "directory withFile source")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithFileLazy{
		ParentResultID:                   parentID,
		DestPath:                         lazy.DestPath,
		SourceResultID:                   sourceID,
		Permissions:                      lazy.Permissions,
		Owner:                            lazy.Owner,
		DoNotCreateDestPath:              lazy.DoNotCreateDestPath,
		AttemptUnpackDockerCompatibility: lazy.AttemptUnpackDockerCompatibility,
	})
}

func (lazy *DirectoryWithFilesLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withFiles", func(ctx context.Context) error {
		return dir.WithFiles(ctx, lazy.Parent, lazy.DestPaths, lazy.Sources, lazy.Permissions)
	})
}

func (lazy *DirectoryWithFilesLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withFiles parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	deps := []dagql.AnyResult{parent}
	for i, source := range lazy.Sources {
		attached, err := attachFileResult(attach, source, "attach directory withFiles source")
		if err != nil {
			return nil, err
		}
		lazy.Sources[i] = attached
		deps = append(deps, attached)
	}
	return deps, nil
}

func (lazy *DirectoryWithFilesLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withFiles parent")
	if err != nil {
		return nil, err
	}
	sourceIDs := make([]uint64, 0, len(lazy.Sources))
	for _, source := range lazy.Sources {
		id, err := encodePersistedObjectRef(enc, source, "directory withFiles source")
		if err != nil {
			return nil, err
		}
		sourceIDs = append(sourceIDs, id)
	}
	return json.Marshal(persistedDirectoryWithFilesLazy{
		ParentResultID:  parentID,
		DestPaths:       slices.Clone(lazy.DestPaths),
		SourceResultIDs: sourceIDs,
		Permissions:     lazy.Permissions,
	})
}

func decodeDirectoryWithFilesLazy(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (Lazy[*Directory], error) {
	var persisted persistedDirectoryWithFilesLazy
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted directory withFiles lazy: %w", err)
	}
	if len(persisted.DestPaths) != len(persisted.SourceResultIDs) {
		return nil, fmt.Errorf("decode persisted directory withFiles lazy: %d destination paths for %d sources", len(persisted.DestPaths), len(persisted.SourceResultIDs))
	}
	parent, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.ParentResultID, "directory withFiles parent")
	if err != nil {
		return nil, err
	}
	sources := make([]dagql.ObjectResult[*File], 0, len(persisted.SourceResultIDs))
	for _, id := range persisted.SourceResultIDs {
		source, err := loadPersistedObjectResultByResultID[*File](ctx, dec, id, "directory withFiles source")
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return &DirectoryWithFilesLazy{
		LazyState:   NewLazyState(),
		Parent:      parent,
		DestPaths:   persisted.DestPaths,
		Sources:     sources,
		Permissions: persisted.Permissions,
	}, nil
}

func (lazy *DirectoryWithTimestampsLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withTimestamps", func(ctx context.Context) error {
		return dir.WithTimestamps(ctx, lazy.Parent, lazy.Timestamp)
	})
}

func (lazy *DirectoryWithTimestampsLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withTimestamps parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryWithTimestampsLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withTimestamps parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithTimestampsLazy{ParentResultID: parentID, Timestamp: lazy.Timestamp})
}

func (lazy *DirectoryWithNewDirectoryLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withNewDirectory", func(ctx context.Context) error {
		return dir.WithNewDirectory(ctx, lazy.Parent, dagql.CurrentCall(ctx), lazy.Dest, lazy.Permissions)
	})
}

func (lazy *DirectoryWithNewDirectoryLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withNewDirectory parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryWithNewDirectoryLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withNewDirectory parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithNewDirectoryLazy{ParentResultID: parentID, Dest: lazy.Dest, Permissions: lazy.Permissions})
}

// viewSubpath returns where p, a path in the directory at dirPath of
// snapshot, is in the snapshot, resolved with the directory as the root (see
// ResolveInDir). It keeps p as written, so names stay as given, when that
// resolves to the same file however the directory is surrounded; otherwise,
// when resolving it leaves the directory, it returns the resolved path. It
// reads only the directory, so whatever is selected, and its name, depend on
// nothing else in the snapshot.
func viewSubpath(ctx context.Context, snapshot bkcache.ImmutableRef, dirPath, p string) (string, error) {
	written := path.Join(dirPath, path.Join("/", p))
	if snapshot == nil {
		return written, nil
	}
	out := written
	err := MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
		base, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		if base == root {
			// The directory is the whole snapshot: nothing surrounds it.
			return nil
		}
		leaves, err := leavesDir(base, p)
		if err != nil || !leaves {
			return err
		}
		resolved, err := containerdfs.RootPath(base, path.Join("/", p))
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return err
		}
		out = path.Join("/", filepath.ToSlash(rel))
		return nil
	}, mountRefAsReadOnly)
	return out, err
}

func (lazy *DirectorySubdirectoryLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.directory", func(ctx context.Context) error {
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return err
		}
		if err := cache.Evaluate(ctx, lazy.Parent); err != nil {
			return err
		}

		parentDir, err := lazy.Parent.Self().Dir.GetOrEval(ctx, lazy.Parent.Result)
		if err != nil {
			return fmt.Errorf("failed to get parent directory path: %w", err)
		}

		if lazy.ResolveBrokenSymlinks {
			ref, err := lazy.Parent.Self().Snapshot.GetOrEval(ctx, lazy.Parent.Result)
			if err != nil {
				return err
			}
			return dir.materializeSubdirectory(ctx, ref, parentDir, lazy.Subdir)
		}

		finalDir := parentDir
		if cleanDotsAndSlashes(lazy.Subdir) != "" {
			finalDir = path.Join(parentDir, path.Join("/", lazy.Subdir))

			query, err := CurrentQuery(ctx)
			if err != nil {
				return err
			}
			srv, err := query.Server.Server(ctx)
			if err != nil {
				return err
			}

			// Validate the subdirectory during lazy evaluation so unresolved
			// subdirectory selections stay cheap until they are actually needed.
			info, err := lazy.Parent.Self().Stat(ctx, lazy.Parent, srv, lazy.Subdir, false)
			if err != nil {
				return RestoreErrPath(err, lazy.Subdir)
			}
			if info.FileType != FileTypeDirectory {
				return notADirectoryError{fmt.Errorf("path %s is a file, not a directory", lazy.Subdir)}
			}
		}

		parentSnapshot, err := lazy.Parent.Self().Snapshot.GetOrEval(ctx, lazy.Parent.Result)
		if err != nil {
			return fmt.Errorf("failed to get parent directory snapshot: %w", err)
		}

		if parentSnapshot == nil {
			scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
			if err != nil {
				return err
			}
			dir.SetPath(scratchDir)
			dir.SetSnapshot(scratchSnapshot)
			return nil
		}
		if finalDir != parentDir {
			finalDir, err = viewSubpath(ctx, parentSnapshot, parentDir, lazy.Subdir)
			if err != nil {
				return RestoreErrPath(err, lazy.Subdir)
			}
		}
		dir.SetPath(finalDir)

		query, err := CurrentQuery(ctx)
		if err != nil {
			return err
		}
		reopened, err := query.SnapshotManager().GetBySnapshotID(ctx, parentSnapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
		if err != nil {
			return err
		}
		dir.SetSnapshot(reopened)
		return nil
	})
}

func (lazy *DirectorySubdirectoryLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory directory parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectorySubdirectoryLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory directory parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectorySubdirectoryLazy{ParentResultID: parentID, Subdir: lazy.Subdir, ResolveBrokenSymlinks: lazy.ResolveBrokenSymlinks})
}

func (lazy *DirectoryDiffLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.diff", func(ctx context.Context) error {
		return dir.Diff(ctx, lazy.Parent, lazy.Other)
	})
}

func (lazy *DirectoryDiffLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory diff parent")
	if err != nil {
		return nil, err
	}
	other, err := attachDirectoryResult(attach, lazy.Other, "attach directory diff other")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	lazy.Other = other
	return []dagql.AnyResult{parent, other}, nil
}

func (lazy *DirectoryDiffLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory diff parent")
	if err != nil {
		return nil, err
	}
	otherID, err := encodePersistedObjectRef(enc, lazy.Other, "directory diff other")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryDiffLazy{ParentResultID: parentID, OtherResultID: otherID})
}

func (lazy *DirectoryWithChangesLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withChanges", func(ctx context.Context) error {
		return dir.WithChanges(ctx, lazy.Parent, lazy.Changes)
	})
}

func (lazy *DirectoryWithChangesLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withChanges parent")
	if err != nil {
		return nil, err
	}
	attached, err := attach(lazy.Changes)
	if err != nil {
		return nil, fmt.Errorf("attach directory withChanges changes: %w", err)
	}
	changes, ok := attached.(dagql.ObjectResult[*Changeset])
	if !ok {
		return nil, fmt.Errorf("attach directory withChanges changes: unexpected result %T", attached)
	}
	lazy.Parent = parent
	lazy.Changes = changes
	return []dagql.AnyResult{parent, changes}, nil
}

func (lazy *DirectoryWithChangesLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withChanges parent")
	if err != nil {
		return nil, err
	}
	changesID, err := encodePersistedObjectRef(enc, lazy.Changes, "directory withChanges changes")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithChangesLazy{ParentResultID: parentID, ChangesResultID: changesID})
}

func (lazy *DirectoryWithoutLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.without", func(ctx context.Context) error {
		return dir.Without(ctx, lazy.Parent, dagql.CurrentCall(ctx), true, lazy.Paths...)
	})
}

func (lazy *DirectoryWithoutLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory without parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryWithoutLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory without parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithoutLazy{ParentResultID: parentID, Paths: slices.Clone(lazy.Paths)})
}

func (lazy *DirectoryWithSymlinkLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.withSymlink", func(ctx context.Context) error {
		return dir.WithSymlink(ctx, lazy.Parent, lazy.Target, lazy.LinkName)
	})
}

func (lazy *DirectoryWithSymlinkLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory withSymlink parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryWithSymlinkLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory withSymlink parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryWithSymlinkLazy{ParentResultID: parentID, Target: lazy.Target, LinkName: lazy.LinkName})
}

func (lazy *DirectoryChownLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Directory.chown", func(ctx context.Context) error {
		return dir.Chown(ctx, lazy.Parent, lazy.ChownPath, lazy.Owner)
	})
}

func (lazy *DirectoryChownLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	parent, err := attachDirectoryResult(attach, lazy.Parent, "attach directory chown parent")
	if err != nil {
		return nil, err
	}
	lazy.Parent = parent
	return []dagql.AnyResult{parent}, nil
}

func (lazy *DirectoryChownLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	parentID, err := encodePersistedObjectRef(enc, lazy.Parent, "directory chown parent")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryChownLazy{ParentResultID: parentID, ChownPath: lazy.ChownPath, Owner: lazy.Owner})
}

func (dir *Directory) Digest(ctx context.Context, self dagql.ObjectResult[*Directory]) (string, error) {
	return dir.digest(ctx, self, bkcontenthash.ChecksumOpts{})
}

// DigestExcluding is Digest without the entries matching excludes, which are
// patterns relative to the directory.
func (dir *Directory) DigestExcluding(ctx context.Context, self dagql.ObjectResult[*Directory], excludes []string) (string, error) {
	return dir.digest(ctx, self, bkcontenthash.ChecksumOpts{ExcludePatterns: excludes})
}

func (dir *Directory) digest(ctx context.Context, self dagql.ObjectResult[*Directory], opts bkcontenthash.ChecksumOpts) (string, error) {
	snapshot, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return "", fmt.Errorf("failed to evaluate directory: %w", err)
	}
	if snapshot == nil {
		return "", fmt.Errorf("failed to evaluate null directory")
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return "", fmt.Errorf("failed to get directory path: %w", err)
	}

	digest, err := bkcontenthash.Checksum(
		ctx,
		snapshot,
		dirPath,
		opts,
	)
	if err != nil {
		return "", fmt.Errorf("failed to compute digest: %w", err)
	}

	return digest.String(), nil
}

func (dir *Directory) Entries(ctx context.Context, self dagql.ObjectResult[*Directory], src string) ([]string, error) {
	paths := []string{}
	useSlash := SupportsDirSlash(ctx)
	snapshot, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		err = errEmptyResultRef
	} else {
		err = MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
			resolvedDir, err := ResolveInDir(root, dirPath, src)
			if err != nil {
				return err
			}
			entries, err := os.ReadDir(resolvedDir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				path := entry.Name()
				if useSlash && entry.IsDir() {
					path += "/"
				}
				paths = append(paths, path)
			}
			return nil
		}, mountRefAsReadOnly)
	}
	if err != nil {
		if errors.Is(err, errEmptyResultRef) {
			// empty directory, i.e. llb.Scratch()
			if clean := path.Clean(src); clean == "." || clean == "/" {
				return []string{}, nil
			}
			return nil, fmt.Errorf("%s: %w", src, os.ErrNotExist)
		}
		return nil, err
	}
	return paths, nil
}

// patternWithoutTrailingGlob is from fsuitls
func patternWithoutTrailingGlob(p *patternmatcher.Pattern) string {
	patStr := p.String()
	// We use filepath.Separator here because patternmatcher.Pattern patterns
	// get transformed to use the native path separator:
	// https://github.com/moby/patternmatcher/blob/130b41bafc16209dc1b52a103fdac1decad04f1a/patternmatcher.go#L52
	// Strip only one trailing glob: stripping both would turn "a/*/**" into
	// the literal "a", which does not cover a/b.
	if trimmed, ok := strings.CutSuffix(patStr, string(filepath.Separator)+"**"); ok {
		return trimmed
	}
	return strings.TrimSuffix(patStr, string(filepath.Separator)+"*")
}

// globMatcher decides what a glob selects of the entries a walk of a tree
// visits, in the order it visits them. A directory's glob and the evaluation of
// a glob from a Git tree's list of paths (GitSparseLists.Glob) both walk with
// it, so they select by one rule.
type globMatcher struct {
	pat                *patternmatcher.Pattern
	onlyPrefixIncludes bool
	useSlash           bool
}

func newGlobMatcher(ctx context.Context, pattern string) (*globMatcher, error) {
	return newGlobMatcherWithSlash(pattern, SupportsDirSlash(ctx))
}

func newGlobMatcherWithSlash(pattern string, useSlash bool) (*globMatcher, error) {
	pat, err := patternmatcher.NewPattern(pattern)
	if err != nil {
		return nil, fmt.Errorf("failed to create glob pattern matcher: %w", err)
	}

	// from fsutils
	patternChars := "*[]?^"
	if filepath.Separator != '\\' {
		patternChars += `\`
	}
	return &globMatcher{
		pat:                pat,
		onlyPrefixIncludes: !strings.ContainsAny(patternWithoutTrailingGlob(pat), patternChars),
		useSlash:           useSlash,
	}, nil
}

// visit says what the walk does at the entry at path, relative to the root of
// the walk: the path to report if the entry matches, with a slash after a
// directory's where the view has one, and whether the walk skips what is below
// a directory.
func (g *globMatcher) visit(path string, isDir bool) (reported string, matched, skipDir bool, _ error) {
	match, err := g.pat.Match(path)
	if err != nil {
		return "", false, false, err
	}
	if match {
		if g.useSlash && isDir {
			path += "/"
		}
		return path, true, false, nil
	}
	if isDir && g.onlyPrefixIncludes {
		// fsutils Optimization: we can skip walking this dir if no include
		// patterns could match anything inside it.
		dirSlash := path + string(filepath.Separator)
		if !g.pat.Exclusion() {
			patStr := patternWithoutTrailingGlob(g.pat) + string(filepath.Separator)
			if !strings.HasPrefix(patStr, dirSlash) {
				return "", false, true, nil
			}
		}
	}
	return "", false, false, nil
}

// Glob returns a list of files that matches the given pattern.
func (dir *Directory) Glob(ctx context.Context, self dagql.ObjectResult[*Directory], pattern string) ([]string, error) {
	paths := []string{}

	matcher, err := newGlobMatcher(ctx, pattern)
	if err != nil {
		return nil, err
	}

	snapshot, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		err = errEmptyResultRef
	} else {
		err = MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
			resolvedDir, err := containerdfs.RootPath(root, dirPath)
			if err != nil {
				return err
			}

			return filepath.WalkDir(resolvedDir, func(path string, d fs.DirEntry, prevErr error) error {
				if prevErr != nil {
					return prevErr
				}

				path, err := filepath.Rel(resolvedDir, path)
				if err != nil {
					return err
				}
				// Skip root
				if path == "." {
					return nil
				}

				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
					break
				}

				reported, matched, skipDir, err := matcher.visit(path, d.IsDir())
				if err != nil {
					return err
				}
				if matched {
					paths = append(paths, reported)
				}
				if skipDir {
					return filepath.SkipDir
				}
				return nil
			})
		}, mountRefAsReadOnly)
	}
	if err != nil {
		if errors.Is(err, errEmptyResultRef) {
			// empty directory, i.e. llb.Scratch()
			return []string{}, nil
		}
		return nil, err
	}

	return paths, nil
}

func (dir *Directory) WithNewFile(ctx context.Context, parent dagql.ObjectResult[*Directory], dest string, content []byte, permissions fs.FileMode, ownership *Ownership) error {
	err := validateFileName(dest)
	if err != nil {
		return err
	}

	if permissions == 0 {
		permissions = 0o644
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("withNewFile %s (%s)", dest, humanize.Bytes(uint64(len(content))))),
	)
	if err != nil {
		return err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		resolvedDest, err := ResolveInDir(root, parentDir, dest)
		if err != nil {
			return err
		}
		destPathDir, _ := filepath.Split(resolvedDest)
		err = os.MkdirAll(filepath.Dir(destPathDir), 0755)
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(resolvedDest, os.O_RDWR|os.O_CREATE|os.O_TRUNC, permissions)
		if err != nil {
			return err
		}
		defer func() {
			if dst != nil {
				_ = dst.Close()
			}
		}()

		_, err = dst.Write(content)
		if err != nil {
			return err
		}

		err = dst.Close()
		if err != nil {
			return err
		}
		dst = nil

		if ownership != nil {
			err = os.Chown(resolvedDest, ownership.UID, ownership.GID)
			if err != nil {
				return fmt.Errorf("failed to set chown %s: err", resolvedDest)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snapshot)
	return nil
}

func (dir *Directory) applyPatchToSnapshot(ctx context.Context, parentRef bkcache.ImmutableRef, dirPath string, patch dagql.ObjectResult[*File], onConflict PatchConflict) (bkcache.ImmutableRef, error) {
	reopenParent := func() (bkcache.ImmutableRef, error) {
		if parentRef == nil {
			return nil, nil
		}
		query, err := CurrentQuery(ctx)
		if err != nil {
			return nil, err
		}
		return query.SnapshotManager().GetBySnapshotID(ctx, parentRef.SnapshotID(), bkcache.NoUpdateLastUsed)
	}

	patchSnapshot, err := patch.Self().Snapshot.GetOrEval(ctx, patch.Result)
	if err != nil {
		return nil, err
	}
	if patchSnapshot == nil {
		return reopenParent()
	}
	patchPath, err := patch.Self().File.GetOrEval(ctx, patch.Result)
	if err != nil {
		return nil, err
	}

	patchIsEmpty := false
	err = MountRef(ctx, patchSnapshot, func(patchRoot string, _ *mount.Mount) error {
		resolvedPatchPath, err := containerdfs.RootPath(patchRoot, patchPath)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolvedPatchPath)
		if err != nil {
			return fmt.Errorf("stat patch file: %w", err)
		}
		patchIsEmpty = info.Size() == 0
		return nil
	}, mountRefAsReadOnly)
	if err != nil {
		return nil, err
	}
	if patchIsEmpty {
		return reopenParent()
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}

	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()

	newRef, err := query.SnapshotManager().New(ctx, parentRef, bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("patch"))
	if err != nil {
		return nil, err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		resolvedDir, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		return MountRef(ctx, patchSnapshot, func(patchRoot string, _ *mount.Mount) error {
			resolvedPatchPath, err := containerdfs.RootPath(patchRoot, patchPath)
			if err != nil {
				return err
			}
			patchFile, err := os.Open(resolvedPatchPath)
			if err != nil {
				return fmt.Errorf("open patch file: %w", err)
			}
			defer patchFile.Close()
			return applyGitPatch(ctx, resolvedDir, patchFile, stdio, onConflict)
		}, mountRefAsReadOnly)
	})
	if err != nil {
		return nil, err
	}
	return newRef.Commit(ctx)
}

func (dir *Directory) withoutPathsFromSnapshot(ctx context.Context, parentSnapshot bkcache.ImmutableRef, dirPath string, paths ...string) (bkcache.ImmutableRef, bool, error) {
	if parentSnapshot == nil {
		return nil, false, nil
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, false, err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("without %s", strings.Join(paths, ","))),
	)
	if err != nil {
		return nil, false, err
	}

	var anyPathsRemoved bool
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		// Paths resolve with the directory as the root (see ResolveInDir).
		base, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		for _, p := range paths {
			p = path.Join("/", p)
			var matches []string
			if strings.Contains(p, "*") {
				var err error
				matches, err = layercopy.ResolveWildcards(base, p, true)
				if err != nil {
					return err
				}
			} else {
				matches = []string{p}
			}

			for _, m := range matches {
				fullPath, err := RootPathWithoutFinalSymlink(base, m)
				if err != nil {
					return err
				}
				_, statErr := os.Lstat(fullPath)
				if errors.Is(statErr, os.ErrNotExist) {
					continue
				} else if statErr != nil {
					return statErr
				}

				anyPathsRemoved = true
				if err := os.RemoveAll(fullPath); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return nil, false, err
	}
	return snapshot, anyPathsRemoved, nil
}

func (dir *Directory) applyPatchFileResult(ctx context.Context, parent dagql.ObjectResult[*Directory], patch dagql.ObjectResult[*File], onConflict PatchConflict) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent, patch); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentRef, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	snap, err := dir.applyPatchToSnapshot(ctx, parentRef, parentDir, patch, onConflict)
	if err != nil {
		return err
	}
	if snap == nil {
		scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return err
		}
		dir.SetPath(scratchDir)
		dir.SetSnapshot(scratchSnapshot)
		return nil
	}
	dir.SetSnapshot(snap)
	return nil
}

func applyGitPatch(ctx context.Context, dir string, patch io.Reader, stdio telemetry.SpanStreams, onConflict PatchConflict) error {
	leaveMarkers := onConflict == PatchConflictLeaveMarkers
	args := []string{"apply", "--allow-empty"}
	var preexisting map[string]bool
	if leaveMarkers {
		// --reject applies every hunk that fits and writes the rest to
		// <file>.rej; the rejects are converted to conflict markers below.
		args = append(args, "--reject")
		var err error
		preexisting, err = findRejectFiles(dir)
		if err != nil {
			return err
		}
	}
	args = append(args, "-")
	// The directory is a client's, so the command sees it and nothing else of
	// the engine's filesystem.
	apply := newGitCommand(ctx, dir, args...)
	// Under the engine's umask, 0, every file git writes is writable by all.
	apply.view.Umask = 0o022
	// wholeFileApplyErrors reads git's messages, so pin their language.
	apply.Env = append(apply.Env, "GIT_CONFIG_NOSYSTEM=1", "HOME=/dev/null", "LC_ALL=C")
	apply.Stdin = patch
	apply.Stdout = stdio.Stdout
	apply.Stderr = stdio.Stderr
	var stderr strings.Builder
	if leaveMarkers {
		apply.Stderr = io.MultiWriter(stdio.Stderr, &stderr)
	}
	finish := enginetel.PrepareCommandNetwork(ctx, apply.Cmd)
	defer finish()
	runErr := apply.Run()
	if runErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if !leaveMarkers {
		if runErr != nil {
			return fmt.Errorf("git apply: %w", runErr)
		}
		return nil
	}
	rejects, err := findRejectFiles(dir)
	if err != nil {
		return err
	}
	conflicted := make([]string, 0, len(rejects))
	for rej := range rejects {
		if !preexisting[rej] {
			conflicted = append(conflicted, rej)
		}
	}
	if runErr != nil {
		// --reject reports a hunk it could not place and a file it could not
		// patch at all with the same exit status, but only the former leaves
		// a .rej behind. The latter — creating a file that already exists,
		// editing one that is gone, a binary diff without full index lines —
		// is skipped outright, leaving nothing in the tree to show that the
		// change was dropped. The markers below cannot express that, so it
		// stays a failure rather than passing for a conflict whenever some
		// other hunk happened to be rejected as well.
		if failed := wholeFileApplyErrors(stderr.String()); len(failed) > 0 {
			return wholeFileApplyError(failed)
		}
		if len(conflicted) == 0 {
			// No rejects written: a hard failure (bad patch, not a content
			// conflict).
			return fmt.Errorf("git apply: %w", runErr)
		}
	}
	if len(conflicted) == 0 {
		return nil
	}
	sort.Strings(conflicted)
	conflictedTargets := make([]string, 0, len(conflicted))
	for _, rej := range conflicted {
		target := strings.TrimSuffix(rej, ".rej")
		if err := convertRejectToMarkers(filepath.Join(dir, target), filepath.Join(dir, rej)); err != nil {
			return fmt.Errorf("convert %s to conflict markers: %w", rej, err)
		}
		if err := os.Remove(filepath.Join(dir, rej)); err != nil {
			return err
		}
		conflictedTargets = append(conflictedTargets, target)
	}
	fmt.Fprintf(stdio.Stderr, "WARNING: %d file(s) no longer match the patch; conflict markers were left in: %s\n",
		len(conflictedTargets), strings.Join(conflictedTargets, ", "))
	return nil
}

// wholeFileApplyError is applyGitPatch's error under LEAVE_CONFLICT_MARKERS
// for files git apply --reject skipped outright.
func wholeFileApplyError(failed []string) error {
	return fmt.Errorf("git apply: %d file(s) could not be patched at all, which conflict markers cannot express:\n%s",
		len(failed), strings.Join(failed, "\n"))
}

// PatchCreatesExistingError is the error applying a patch gives when the
// files it creates (new files, rename and copy targets) already exist, as
// `git apply` words it: with FAIL it is git's own message, and with
// LEAVE_CONFLICT_MARKERS it is the whole-file failure applyGitPatch reports,
// since --reject skips such a file without writing a reject for it.
func PatchCreatesExistingError(onConflict PatchConflict, existing []string) error {
	failed := make([]string, len(existing))
	for i, p := range existing {
		failed[i] = p + ": already exists in working directory"
	}
	if onConflict == PatchConflictLeaveMarkers {
		return wholeFileApplyError(failed)
	}
	return fmt.Errorf("git apply: %s", strings.Join(failed, "\n"))
}

// wholeFileApplyErrors picks out of git apply --reject's stderr the errors
// that are not rejected hunks. A hunk that no longer matches is reported as
// "patch failed", preceded by "while searching for:" and the context it looked
// for, and lands in a .rej file; any other error line means git skipped a
// whole file: it already exists, it is gone, a binary diff has no full index
// lines. Only the "error:" lines are looked at, minus the context block, whose
// lines are file content and may say anything.
func wholeFileApplyErrors(stderr string) []string {
	var failed []string
	inContext := false
	for line := range strings.SplitSeq(stderr, "\n") {
		msg, ok := strings.CutPrefix(line, "error: ")
		if inContext {
			// The context block ends with the verdict on its hunk.
			if ok && strings.HasPrefix(msg, "patch failed: ") {
				inContext = false
			}
			continue
		}
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(msg, "while searching for:"):
			inContext = true
		case strings.HasPrefix(msg, "patch failed: "):
		default:
			failed = append(failed, msg)
		}
	}
	return failed
}

// findRejectFiles returns the set of *.rej paths under dir, relative to dir.
func findRejectFiles(dir string) (map[string]bool, error) {
	rejects := map[string]bool{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".rej") {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			rejects[rel] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rejects, nil
}

// rejectHunk is one hunk from a git-apply reject file: the 1-based line in
// the pre-image where it wanted to apply, and the post-image lines (context
// plus additions) it wanted to produce.
type rejectHunk struct {
	oldStart int
	theirs   []string
}

var rejectHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+\d+(?:,\d+)? @@`)

// convertRejectToMarkers folds a git-apply .rej file into its target as
// git-style conflict markers: the surrounding content is left in place (the
// "workspace" side) and each rejected hunk's intended result is inserted at
// its recorded pre-image position (the "patch" side). Best-effort placement:
// the content has drifted from what the hunk expected — that is why it was
// rejected — so the markers flag the intent for a human or agent to resolve
// rather than reproduce the edit exactly.
func convertRejectToMarkers(targetPath, rejPath string) error {
	rejBytes, err := os.ReadFile(rejPath)
	if err != nil {
		return err
	}
	var hunks []rejectHunk
	for _, line := range strings.Split(string(rejBytes), "\n") {
		if m := rejectHunkHeader.FindStringSubmatch(line); m != nil {
			oldStart, err := strconv.Atoi(m[1])
			if err != nil {
				return fmt.Errorf("parse hunk header %q: %w", line, err)
			}
			hunks = append(hunks, rejectHunk{oldStart: oldStart})
			continue
		}
		if len(hunks) == 0 {
			continue // file header
		}
		h := &hunks[len(hunks)-1]
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") {
			h.theirs = append(h.theirs, line[1:])
		}
	}
	if len(hunks) == 0 {
		return nil
	}

	var lines []string
	trailingNewline := true
	if targetBytes, err := os.ReadFile(targetPath); err == nil {
		content := string(targetBytes)
		trailingNewline = content == "" || strings.HasSuffix(content, "\n")
		lines = strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	} else if !os.IsNotExist(err) {
		return err
	}

	// Insert from the bottom up so earlier insertions don't shift later
	// positions.
	sort.Slice(hunks, func(i, j int) bool { return hunks[i].oldStart > hunks[j].oldStart })
	for _, h := range hunks {
		at := min(max(h.oldStart-1, 0), len(lines))
		block := make([]string, 0, len(h.theirs)+3)
		block = append(block, "<<<<<<< workspace")
		block = append(block, "=======")
		block = append(block, h.theirs...)
		block = append(block, fmt.Sprintf(">>>>>>> patch (rejected hunk at line %d)", h.oldStart))
		lines = append(lines[:at], append(block, lines[at:]...)...)
	}

	out := strings.Join(lines, "\n")
	if trailingNewline {
		out += "\n"
	}
	return os.WriteFile(targetPath, []byte(out), 0o644)
}

func (dir *Directory) Search(ctx context.Context, self dagql.ObjectResult[*Directory], opts SearchOpts, verbose bool, paths []string, globs []string) ([]*SearchResult, error) {
	// Validate and normalize paths so they cannot resolve outside the directory.
	for i, p := range paths {
		// If absolute, make it relative to the directory
		if filepath.IsAbs(p) {
			paths[i] = strings.TrimPrefix(p, "/")
		}

		// Clean the path (e.g., remove ../, ./, etc.)
		paths[i] = filepath.Clean(paths[i])

		// Check if the normalized path would escape the directory
		if !filepath.IsLocal(paths[i]) {
			return nil, fmt.Errorf("path cannot escape directory: %s", p)
		}
	}

	ref, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		// empty directory, i.e. llb.Scratch()
		return []*SearchResult{}, nil
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}

	results := []*SearchResult{}
	err = MountRef(ctx, ref, func(root string, _ *mount.Mount) error {
		resolvedDir, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		if opts.SkipIgnored {
			// ripgrep also applies ignore files in the directories above the
			// one it searches, so search the directory mounted on its own.
			return withIgnoreFilesConfined(resolvedDir, func(resolvedDir string) error {
				return withDirMountedAlone(resolvedDir, func(resolvedDir string) error {
					results, err = searchIn(ctx, opts, verbose, resolvedDir, paths, globs)
					return err
				})
			})
		}
		results, err = searchIn(ctx, opts, verbose, resolvedDir, paths, globs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// searchIn runs ripgrep for opts in the directory at resolvedDir.
func searchIn(ctx context.Context, opts SearchOpts, verbose bool, resolvedDir string, paths, globs []string) ([]*SearchResult, error) {
	rgArgs := opts.RipgrepArgs()
	for _, glob := range globs {
		rgArgs = append(rgArgs, "--glob="+glob)
	}
	if len(paths) > 0 {
		rgArgs = append(rgArgs, "--")
		for _, p := range paths {
			resolved, err := containerdfs.RootPath(resolvedDir, p)
			if err != nil {
				return nil, err
			}
			// make it relative, now that it's safe, just for less obtuse errors
			resolved, err = filepath.Rel(resolvedDir, resolved)
			if err != nil {
				return nil, err
			}
			rgArgs = append(rgArgs, resolved)
		}
	}
	rg := exec.Command("rg", rgArgs...)
	rg.Dir = resolvedDir
	return opts.RunRipgrep(ctx, rg, verbose)
}

// cleanDotsAndSlashes is similar to path.Clean; however it does not remove any directory names, e.g. "keep/../this//.//" will return "keep/../this".
// This is needed for cases where a referenced directory is a symlink, e.g. consider keep linking to some/other/directory, then keep/../this,
// would end up being some/other/directory/../this, which would end up as some/other/this
func cleanDotsAndSlashes(path string) string {
	cleaned := []string{}
	for _, d := range filepath.SplitList(path) {
		if d == "" || d == "." || d == "/" {
			continue
		}
		cleaned = append(cleaned, d)
	}
	return filepath.Join(cleaned...)
}

// rootFSFromDirectory returns a container's own copy of src, to be its root
// filesystem. Image export and publish write a rootfs snapshot whole, whatever
// path the directory selects in it, so a directory below the snapshot's root is
// copied into a snapshot of its own.
func rootFSFromDirectory(ctx context.Context, src *Directory) (*Directory, error) {
	detached, err := cloneDetachedDirectoryForContainerResult(ctx, src)
	if err != nil {
		return nil, err
	}
	dirPath, _ := detached.Dir.Peek()
	if path.Clean("/"+dirPath) == "/" {
		return detached, nil
	}
	defer func() {
		_ = detached.OnRelease(context.WithoutCancel(ctx))
	}()
	source, _ := detached.Snapshot.Peek()

	root := &Directory{
		Platform: detached.Platform,
		Services: detached.Services,
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	if source == nil {
		scratchPath, scratch, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return nil, err
		}
		root.SetPath(scratchPath)
		root.SetSnapshot(scratch)
		return root, nil
	}
	err = root.materializeSelection(ctx, "Container.withRootfs", func(copier *layercopy.Copier) error {
		return MountRef(ctx, source, func(mounted string, mnt *mount.Mount) error {
			boundary, err := viewBase(mounted, dirPath)
			if err != nil {
				return err
			}
			// A plain copy keeps every link as it is. The exec that sees the
			// directory as its root resolves links within it, so none needs the
			// repair that materializeSubdirectory makes.
			return copier.Copy(ctx, layercopy.Mount{Root: mounted, Mount: mnt, Boundary: boundary}, boundary, "/", layercopy.CopyOptions{
				CopyDirContents:  true,
				CopyRootMetadata: true,
				ReplaceExisting:  true,
			})
		}, mountRefAsReadOnly)
	})
	if err != nil {
		return nil, err
	}
	return root, nil
}

// materializeSubdirectory resolves links while the parent is still available.
// Its new snapshot contains only the selection and the copied link targets.
func (dir *Directory) materializeSubdirectory(ctx context.Context, source bkcache.ImmutableRef, parentPath, subdir string) error {
	if source == nil {
		if cleanDotsAndSlashes(subdir) != "" {
			return fmt.Errorf("directory %q does not exist", subdir)
		}
		root, ref, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return err
		}
		dir.SetPath(root)
		dir.SetSnapshot(ref)
		return nil
	}
	return dir.materializeSelection(ctx, "Directory.directory resolveBrokenSymlinks", func(copier *layercopy.Copier) error {
		return MountRef(ctx, source, func(root string, _ *mount.Mount) error {
			// The parent's logical root is the boundary, even when its backing
			// snapshot still contains siblings from an earlier selection.
			parentRoot, err := containerdfs.RootPath(root, parentPath)
			if err != nil {
				return err
			}
			parentRel, err := filepath.Rel(root, parentRoot)
			if err != nil {
				return err
			}
			parentFile, err := os.OpenInRoot(root, parentRel)
			if err != nil {
				return err
			}
			defer parentFile.Close()
			// Pin the boundary before the copy opens it. A replaced parent
			// pathname must not redirect the copy to another filesystem.
			parentRoot = fmt.Sprintf("/proc/self/fd/%d", parentFile.Fd())
			// CopySelection resolves and checks the pinned selection itself.
			// A separate path check can clean .. before expanding symlinks.
			err = copier.CopySelection(ctx, parentRoot, subdir)
			if errors.Is(err, syscall.ENOTDIR) {
				return notADirectoryError{err}
			}
			return TrimErrPathPrefix(err, parentRoot)
		}, mountRefAsReadOnly)
	})
}

func (dir *Directory) materializeSelection(ctx context.Context, description string, copySelection func(*layercopy.Copier) error) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	ref, err := query.SnapshotManager().New(ctx, nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(description))
	if err != nil {
		return err
	}
	defer ref.Release(context.WithoutCancel(ctx))

	var usage snapshots.Usage
	err = MountRef(ctx, ref, func(destRoot string, destMount *mount.Mount) error {
		copier, err := layercopy.NewCopier(layercopy.Mount{Root: destRoot, Mount: destMount})
		if err != nil {
			return err
		}
		defer copier.Close()
		if err := copySelection(copier); err != nil {
			return err
		}
		usage, err = copier.Usage()
		return err
	})
	if err != nil {
		return err
	}
	result, err := ref.CommitWithUsage(ctx, usage)
	if err != nil {
		return err
	}
	dir.SetPath("/")
	dir.SetSnapshot(result)
	return nil
}

func (dir *Directory) Subdirectory(ctx context.Context, parent dagql.ObjectResult[*Directory], subdir string, resolveBrokenSymlinks bool) (*Directory, error) {
	_ = ctx
	return &Directory{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &DirectorySubdirectoryLazy{
			ResolveBrokenSymlinks: resolveBrokenSymlinks,
			LazyState:             NewLazyState(),
			Parent:                parent,
			Subdir:                subdir,
		},
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}, nil
}

type notADirectoryError struct {
	inner error
}

func (e notADirectoryError) Error() string {
	return e.inner.Error()
}

func (e notADirectoryError) Unwrap() error {
	return e.inner
}

func (dir *Directory) Subfile(ctx context.Context, parent dagql.ObjectResult[*Directory], file string) (*File, error) {
	_ = ctx
	subfile := &File{
		Platform: parent.Self().Platform,
		Services: slices.Clone(parent.Self().Services),
		Lazy: &FileSubfileLazy{
			LazyState: NewLazyState(),
			Parent:    parent,
			Path:      file,
		},
		File:     new(LazyAccessor[string, *File]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *File]),
	}
	if parentDir, ok := parent.Self().Dir.Peek(); ok {
		subfile.SetPath(path.Join(parentDir, path.Join("/", file)))
	}
	return subfile, nil
}

type notAFileError struct {
	inner error
}

func (e notAFileError) Error() string {
	return e.inner.Error()
}

func (e notAFileError) Unwrap() error {
	return e.inner
}

type CopyFilter struct {
	Exclude   []string `default:"[]"`
	Include   []string `default:"[]"`
	Gitignore bool     `default:"false"`
}

func (cf *CopyFilter) IsEmpty() bool {
	if cf == nil {
		return true
	}
	return len(cf.Exclude) == 0 && len(cf.Include) == 0 && !cf.Gitignore
}

func layercopyOwnership(ownership *Ownership) *layercopy.Ownership {
	if ownership == nil {
		return nil
	}
	return &layercopy.Ownership{UID: ownership.UID, GID: ownership.GID}
}

func layercopyMode(permissions *int) *os.FileMode {
	if permissions == nil {
		return nil
	}
	raw := *permissions
	mode := os.FileMode(raw) & os.ModePerm
	if raw&syscall.S_ISUID != 0 {
		mode |= os.ModeSetuid
	}
	if raw&syscall.S_ISGID != 0 {
		mode |= os.ModeSetgid
	}
	if raw&syscall.S_ISVTX != 0 {
		mode |= os.ModeSticky
	}
	return &mode
}

func (dir *Directory) WithDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destDir string,
	src dagql.ObjectResult[*Directory],
	filter CopyFilter,
	owner string,
	permissions *int,
) error {
	return dir.withDirectory(ctx, parent, destDir, src, "", filter, owner, permissions, nil)
}

// withDirectory copies src into dir at destDir, or, if srcPath is set, the
// directory at srcPath within src, resolved within src, which stays the copy's
// boundary: its gitignore rules apply from src's root.
func (dir *Directory) withDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destDir string,
	src dagql.ObjectResult[*Directory],
	srcPath string,
	filter CopyFilter,
	owner string,
	permissions *int,
	onCommit func(),
) error {
	dagqlCache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := dagqlCache.Evaluate(ctx, parent, src); err != nil {
		return err
	}

	baseDir := parent.Self()
	if baseDir == nil {
		return fmt.Errorf("directory withDirectory base: nil directory")
	}
	srcDirObj := src.Self()
	if srcDirObj == nil {
		return fmt.Errorf("directory withDirectory source: nil directory")
	}

	parentRef, ourDir, err := materializedDirectorySnapshotAndPath(baseDir)
	if err != nil {
		return err
	}
	dir.SetPath(ourDir)

	srcRef, err := srcDirObj.Snapshot.GetOrEval(ctx, src.Result)
	if err != nil {
		return fmt.Errorf("failed to get source directory ref: %w", err)
	}
	srcDir, err := srcDirObj.Dir.GetOrEval(ctx, src.Result)
	if err != nil {
		return fmt.Errorf("failed to get source directory path: %w", err)
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("failed to get current query: %w", err)
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentRef,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("Directory.withDirectory"),
	)
	if err != nil {
		return fmt.Errorf("snapshotmanager.New failed: %w", err)
	}
	defer newRef.Release(context.WithoutCancel(ctx))

	var usage snapshots.Usage
	if err := MountRef(ctx, newRef, func(destRoot string, destMnt *mount.Mount) error {
		boundary, destDir, err := viewDest(destRoot, ourDir, destDir)
		if err != nil {
			return err
		}
		var ownership *Ownership
		if owner != "" {
			var err error
			ownership, err = resolveDirectoryOwner(filepath.Join(destRoot, boundary), owner)
			if err != nil {
				return fmt.Errorf("failed to parse ownership %s: %w", owner, err)
			}
		}
		opts := layercopy.CopyOptions{
			Filter: layercopy.Filter{
				Include:   filter.Include,
				Exclude:   filter.Exclude,
				Gitignore: filter.Gitignore,
			},
			Chown:           layercopyOwnership(ownership),
			Mode:            layercopyMode(permissions),
			CopyDirContents: true,
			ReplaceExisting: true,
		}

		copier, err := layercopy.NewCopier(layercopy.Mount{Root: destRoot, Mount: destMnt, Boundary: boundary})
		if err != nil {
			return err
		}
		defer copier.Close()

		if srcRef == nil {
			if err := copier.Mkdir(ctx, destDir, opts); err != nil {
				return err
			}
		} else {
			if err := MountRef(ctx, srcRef, func(srcRoot string, srcMnt *mount.Mount) error {
				// The source is a directory of its own: its ignore rules
				// are read from it down (see layercopy.BoundedRootPath).
				srcBoundary, err := viewBase(srcRoot, srcDir)
				if err != nil {
					return err
				}
				return copier.Copy(ctx, layercopy.Mount{Root: srcRoot, Mount: srcMnt, Boundary: srcBoundary}, path.Join(srcBoundary, path.Join("/", srcPath)), destDir, opts)
			}, mountRefAsReadOnly); err != nil {
				return err
			}
		}
		usage, err = copier.Usage()
		return err
	}); err != nil {
		return err
	}

	ref, err := newRef.CommitWithUsage(ctx, usage)
	if err != nil {
		return fmt.Errorf("failed to commit copied directory: %w", err)
	}
	if onCommit != nil {
		onCommit()
	}
	dir.SetSnapshot(ref)
	return nil
}

func materializedDirectorySnapshotAndPath(dir *Directory) (bkcache.ImmutableRef, string, error) {
	if dir == nil {
		return nil, "", fmt.Errorf("materialized directory: nil directory")
	}
	// Pending computation, not the operation's evaluated flag: a value whose
	// part was acquired has a stored descriptor and an opened snapshot, and
	// its restore operation never runs.
	if dir.HasPendingLazyComputation() {
		return nil, "", fmt.Errorf("materialized directory: still lazy %T", dir.Lazy)
	}
	dirRef, ok := dir.Snapshot.Peek()
	if !ok {
		return nil, "", fmt.Errorf("materialized directory: missing snapshot")
	}
	dirPath, ok := dir.Dir.Peek()
	if !ok {
		return nil, "", fmt.Errorf("materialized directory: missing path")
	}
	return dirRef, dirPath, nil
}

// viewBase returns where the directory at dirPath is in the filesystem
// mounted at root, with its symlinks resolved: the boundary that copies into
// or out of it stay within (see layercopy.BoundedRootPath).
func viewBase(root, dirPath string) (string, error) {
	base, err := containerdfs.RootPath(root, dirPath)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, base)
	if err != nil {
		return "", err
	}
	return path.Join("/", filepath.ToSlash(rel)), nil
}

// copySourcePaths returns the paths that a copy of srcPath out of the
// directory at boundary (see viewBase) in the filesystem mounted at root
// copies: srcPath with its wildcards resolved within the directory, or the
// whole directory if srcPath is empty.
func copySourcePaths(root, boundary, srcPath string) ([]string, error) {
	if srcPath == "" {
		return []string{boundary}, nil
	}
	matches, err := layercopy.ResolveWildcards(path.Join(root, boundary), path.Join("/", srcPath), true)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(matches))
	for i, m := range matches {
		paths[i] = path.Join(boundary, path.Join("/", m))
	}
	return paths, nil
}

// viewDest returns the boundary of the directory at dirPath in the
// filesystem mounted at root (see viewBase), and dest, a destination path in
// that directory, as a path under it for the copier to resolve within it. A
// trailing slash is kept, since copies read it as "into this directory".
func viewDest(root, dirPath, dest string) (boundary, out string, _ error) {
	boundary, err := viewBase(root, dirPath)
	if err != nil {
		return "", "", err
	}
	out = path.Join(boundary, path.Join("/", dest))
	if (strings.HasSuffix(dest, "/") || strings.HasSuffix(dest, "/.")) && !strings.HasSuffix(out, "/") {
		out += "/"
	}
	return boundary, out, nil
}

// newViewCopier returns a copier into the directory at dirPath of the
// filesystem mounted at root, with the directory as its boundary, and writes
// dests, destination paths in the directory, to out as paths for it (see
// viewDest).
func newViewCopier(root string, mnt *mount.Mount, dirPath string, dests, out []string) (*layercopy.Copier, error) {
	var boundary string
	for i, dest := range dests {
		var err error
		boundary, out[i], err = viewDest(root, dirPath, dest)
		if err != nil {
			return nil, err
		}
	}
	return layercopy.NewCopier(layercopy.Mount{Root: root, Mount: mnt, Boundary: boundary})
}

//nolint:gocyclo
func (dir *Directory) WithDirectoryDockerfileCompat(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destDir string,
	srcPath string,
	src dagql.ObjectResult[*Directory],
	filter CopyFilter,
	owner string,
	permissions *int,
	_ bool,
	_ bool,
	attemptUnpackDockerCompatibility bool,
	createDestPath bool,
	_ bool,
	_ bool,
	_ bool,
) error {
	dagqlCache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := dagqlCache.Evaluate(ctx, parent, src); err != nil {
		return err
	}
	ourDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return fmt.Errorf("failed to get directory path: %w", err)
	}
	dir.SetPath(ourDir)
	dirRef, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return fmt.Errorf("failed to get directory ref: %w", err)
	}
	srcDir, err := src.Self().Dir.GetOrEval(ctx, src.Result)
	if err != nil {
		return fmt.Errorf("failed to get source directory path: %w", err)
	}
	srcRef, err := src.Self().Snapshot.GetOrEval(ctx, src.Result)
	if err != nil {
		return fmt.Errorf("failed to get source directory ref: %w", err)
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("failed to get current query: %w", err)
	}
	destDirTrailingSlash := strings.HasSuffix(destDir, "/") || strings.HasSuffix(destDir, "/.")
	destDirArg := destDir

	var parentRoot string
	var releaseParent func() error
	if dirRef != nil {
		parentRoot, _, releaseParent, err = MountRefCloser(ctx, dirRef, mountRefAsReadOnly)
		if err != nil {
			return fmt.Errorf("failed to mount parent directory: %w", err)
		}
		defer releaseParent()
	}

	newRef, err := query.SnapshotManager().New(
		ctx,
		dirRef,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("Directory.withDirectoryDockerfileCompat"),
	)
	if err != nil {
		return fmt.Errorf("snapshotmanager.New failed: %w", err)
	}
	defer newRef.Release(context.WithoutCancel(ctx))

	var usage snapshots.Usage
	if err := MountRef(ctx, newRef, func(copyDest string, destMnt *mount.Mount) error {
		boundary, destDir, err := viewDest(copyDest, ourDir, destDirArg)
		if err != nil {
			return err
		}
		var ownership *Ownership
		if owner != "" {
			ownerRoot := filepath.Join(copyDest, boundary)
			if parentRoot != "" {
				ownerRoot = parentRoot
			}
			var err error
			ownership, err = resolveDirectoryOwner(ownerRoot, owner)
			if err != nil {
				return fmt.Errorf("failed to parse ownership %s: %w", owner, err)
			}
		}

		copier, err := layercopy.NewCopier(layercopy.Mount{Root: copyDest, Mount: destMnt, Boundary: boundary})
		if err != nil {
			return err
		}
		defer copier.Close()

		opts := layercopy.CopyOptions{
			Filter: layercopy.Filter{
				Include:   filter.Include,
				Exclude:   filter.Exclude,
				Gitignore: filter.Gitignore,
				// These are a Dockerfile's patterns (.dockerignore and COPY),
				// so they select what "docker build" selects.
				DockerMatching: true,
			},
			Chown:             layercopyOwnership(ownership),
			Mode:              layercopyMode(permissions),
			CopyDirContents:   true,
			ReplaceExisting:   true,
			DestPathHintIsDir: destDirTrailingSlash,
		}

		if srcRef == nil {
			if err := copier.Mkdir(ctx, destDir, opts); err != nil {
				return err
			}
			usage, err = copier.Usage()
			return err
		}

		if err := MountRef(ctx, srcRef, func(mntedSrcPath string, srcMnt *mount.Mount) error {
			// Source paths resolve with the source directory as the root
			// (see layercopy.BoundedRootPath).
			srcBoundary, err := viewBase(mntedSrcPath, srcDir)
			if err != nil {
				return err
			}
			srcMount := layercopy.Mount{Root: mntedSrcPath, Mount: srcMnt, Boundary: srcBoundary}
			if attemptUnpackDockerCompatibility && srcPath != "" {
				didUnpack, err := attemptCopyArchiveUnpack(
					ctx,
					copier,
					srcMount,
					destDir,
					[]string{strings.TrimPrefix(path.Join("/", srcPath), "/")},
					filter.Exclude,
					filter.Gitignore,
					ownership,
					permissions,
					destDirTrailingSlash,
				)
				if err != nil {
					return fmt.Errorf("failed to unpack source archive: %w", err)
				}
				if didUnpack {
					return nil
				}
			}

			pathsToCopy, err := copySourcePaths(mntedSrcPath, srcBoundary, srcPath)
			if err != nil {
				return err
			}

			for _, srcPath := range pathsToCopy {
				copyDestPath := destDir
				if !createDestPath {
					destDirPath := filepath.Dir(copyDestPath)
					existsRoot := copyDest
					if parentRoot != "" {
						existsRoot = parentRoot
					}
					resolvedExistsPath, err := layercopy.BoundedRootPath(existsRoot, boundary, destDirPath, true)
					if err != nil {
						return err
					}
					if _, err := os.Lstat(resolvedExistsPath); err != nil {
						err = TrimErrPathPrefix(err, path.Join(mntedSrcPath, srcBoundary))
						err = TrimErrPathPrefix(err, existsRoot)
						return err
					}
				}
				if err := copier.Copy(ctx, srcMount, srcPath, copyDestPath, opts); err != nil {
					err = TrimErrPathPrefix(err, path.Join(mntedSrcPath, srcBoundary))
					err = TrimErrPathPrefix(err, copyDest)
					return fmt.Errorf("failed to copy source directory: %w", err)
				}
			}
			return nil
		}, mountRefAsReadOnly); err != nil {
			return err
		}

		usage, err = copier.Usage()
		return err
	}); err != nil {
		return err
	}

	ref, err := newRef.CommitWithUsage(ctx, usage)
	if err != nil {
		return fmt.Errorf("failed to commit copied directory: %w", err)
	}
	dir.SetSnapshot(ref)
	return nil
}

func attemptCopyArchiveUnpack(
	ctx context.Context,
	copier *layercopy.Copier,
	srcMount layercopy.Mount,
	destPath string,
	includePatterns []string,
	excludePatterns []string,
	useGitignore bool,
	ownership *Ownership,
	permissions *int,
	destPathHintIsDirectory bool,
) (bool, error) {
	// Keep default path untouched for anything non-canonical to this compatibility mode.
	if useGitignore || len(excludePatterns) > 0 || len(includePatterns) == 0 {
		return false, nil
	}

	srcBase := filepath.Join(srcMount.Root, srcMount.Boundary)
	matches, ok, err := resolveAttemptUnpackMatches(srcBase, includePatterns)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if len(matches) == 0 {
		// No matches means no copy work to do; handled here to keep fallback copy from
		// re-applying broader include semantics.
		return true, nil
	}

	opts := layercopy.CopyOptions{
		Chown:             layercopyOwnership(ownership),
		Mode:              layercopyMode(permissions),
		CopyDirContents:   true,
		ReplaceExisting:   true,
		DestPathHintIsDir: destPathHintIsDirectory,
	}

	for _, match := range matches {
		// Matches are in the source directory; the copier takes them as
		// paths under its boundary.
		src := path.Join("/", srcMount.Boundary, match)
		resolvedSrcPath, err := layercopy.BoundedRootPath(srcMount.Root, srcMount.Boundary, src, true)
		if err != nil {
			return false, err
		}

		if isArchivePath(resolvedSrcPath) {
			resolvedDestPath, err := copier.MaterializeDestDir(ctx, destPath)
			if err != nil {
				return false, err
			}
			if err := unpackArchiveFile(resolvedSrcPath, resolvedDestPath, ownership); err != nil {
				return false, err
			}
			continue
		}

		if len(matches) == 1 {
			copiedAsSingleFile, err := copyAttemptUnpackNonArchiveSingleFile(ctx, copier, srcMount, src, destPath, opts, destPathHintIsDirectory)
			if err != nil {
				return false, err
			}
			if copiedAsSingleFile {
				continue
			}
		}

		if err := copier.Copy(ctx, srcMount, src, destPath, opts); err != nil {
			return false, err
		}
	}

	return true, nil
}

func copyAttemptUnpackNonArchiveSingleFile(
	ctx context.Context,
	copier *layercopy.Copier,
	srcMount layercopy.Mount,
	srcPatternPath string,
	destPath string,
	opts layercopy.CopyOptions,
	destPathHintIsDirectory bool,
) (bool, error) {
	resolvedSrcPath, err := layercopy.BoundedRootPath(srcMount.Root, srcMount.Boundary, srcPatternPath, true)
	if err != nil {
		return false, err
	}
	srcInfo, err := os.Stat(resolvedSrcPath)
	if err != nil {
		return false, err
	}
	if !srcInfo.Mode().IsRegular() {
		return false, nil
	}

	opts.DestPathHintIsDir = destPathHintIsDirectory
	return true, copier.CopyFile(ctx, srcMount, srcPatternPath, destPath, opts)
}

func resolveAttemptUnpackMatches(srcRoot string, includePatterns []string) ([]string, bool, error) {
	seen := make(map[string]struct{}, len(includePatterns))
	out := make([]string, 0, len(includePatterns))

	for _, includePattern := range includePatterns {
		if includePattern == "" || strings.HasPrefix(includePattern, "!") {
			return nil, false, nil
		}
		matches, err := layercopy.ResolveWildcards(srcRoot, includePattern, true)
		if err != nil {
			return nil, false, err
		}
		for _, match := range matches {
			if _, ok := seen[match]; ok {
				continue
			}
			seen[match] = struct{}{}
			out = append(out, match)
		}
	}

	return out, true, nil
}

func unpackArchiveFile(srcPath string, destPath string, ownership *Ownership) error {
	if !isArchivePath(srcPath) {
		return nil
	}

	if err := os.MkdirAll(destPath, 0o755); err != nil {
		return err
	}
	if ownership != nil {
		if err := os.Chown(destPath, ownership.UID, ownership.GID); err != nil {
			return err
		}
	}

	file, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer file.Close()

	opts := &archive.TarOptions{
		BestEffortXattrs: true,
	}
	if err := chrootarchive.Untar(file, destPath, opts); err != nil {
		return err
	}
	return nil
}

func isArchivePath(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if fi.Mode()&os.ModeType != 0 {
		return false
	}

	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	rdr, err := compression.DecompressStream(file)
	if err != nil {
		return false
	}
	defer rdr.Close()

	tr := tar.NewReader(rdr)
	_, err = tr.Next()
	return err == nil
}

func ensureCopyDestParentExists(ctx context.Context, baseRef bkcache.ImmutableRef, dirPath, destPath string) error {
	parentPath := filepath.Dir(path.Join("/", destPath))
	if parentPath == "." {
		parentPath = "/"
	}

	if baseRef == nil {
		if parentPath == "/" {
			return nil
		}
		return &os.PathError{Op: "lstat", Path: parentPath, Err: syscall.ENOENT}
	}

	return MountRef(ctx, baseRef, func(root string, _ *mount.Mount) error {
		resolvedParentPath, err := ResolveInDir(root, dirPath, parentPath)
		if err != nil {
			return err
		}
		_, err = os.Lstat(resolvedParentPath)
		return TrimErrPathPrefix(err, root)
	})
}

func (dir *Directory) WithFile(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destPath string,
	src dagql.ObjectResult[*File],
	permissions *int,
	owner string,
	doNotCreateDestPath bool,
	attemptUnpackDockerCompatibility bool,
) error {
	return dir.copyFiles(ctx, parent, []string{destPath}, []dagql.ObjectResult[*File]{src}, permissions, owner, doNotCreateDestPath, attemptUnpackDockerCompatibility)
}

// WithFiles copies each source to its destination path, in order, in a single
// new layer. The result is the same as a chain of WithFile calls, one per
// source.
func (dir *Directory) WithFiles(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destPaths []string,
	srcs []dagql.ObjectResult[*File],
	permissions *int,
) error {
	return dir.copyFiles(ctx, parent, destPaths, srcs, permissions, "", false, false)
}

func (dir *Directory) copyFiles(
	ctx context.Context,
	parent dagql.ObjectResult[*Directory],
	destPaths []string,
	srcs []dagql.ObjectResult[*File],
	permissions *int,
	owner string,
	doNotCreateDestPath bool,
	attemptUnpackDockerCompatibility bool,
) error {
	if len(destPaths) != len(srcs) {
		return fmt.Errorf("with files: %d destination paths for %d sources", len(destPaths), len(srcs))
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	inputs := make([]dagql.AnyResult, 0, len(srcs)+1)
	inputs = append(inputs, parent)
	for _, src := range srcs {
		inputs = append(inputs, src)
	}
	evalCtx, step := dagql.BeginStep(ctx, "withFiles.evalInputs")
	err = cache.Evaluate(evalCtx, inputs...)
	step.End(err)
	if err != nil {
		return err
	}
	ourDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(ourDir)
	srcPaths := make([]string, len(srcs))
	srcCacheRefs := make([]bkcache.ImmutableRef, len(srcs))
	for i, src := range srcs {
		srcPaths[i], err = src.Self().File.GetOrEval(ctx, src.Result)
		if err != nil {
			return err
		}
		srcCacheRefs[i], err = src.Self().Snapshot.GetOrEval(ctx, src.Result)
		if err != nil {
			return err
		}
		if srcCacheRefs[i] == nil {
			return fmt.Errorf("with file: nil source snapshot")
		}
	}

	dirCacheRef, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}

	destPathHintIsDirectory := make([]bool, len(destPaths))
	copyDestPaths := make([]string, len(destPaths))
	for i, destPath := range destPaths {
		destPathHintIsDirectory[i] = strings.HasSuffix(destPath, "/") || strings.HasSuffix(destPath, "/.")
		copyDestPaths[i] = path.Join(ourDir, path.Join("/", destPath))
		if doNotCreateDestPath {
			if err := ensureCopyDestParentExists(ctx, dirCacheRef, ourDir, destPaths[i]); err != nil {
				return err
			}
		}
	}
	description := fmt.Sprintf("withfiles %d files", len(srcs))
	if len(srcs) == 1 {
		description = fmt.Sprintf("withfile %s %s", copyDestPaths[0], filepath.Base(srcPaths[0]))
	}
	newCtx, step := dagql.BeginStep(ctx, "withFiles.new")
	newRef, err := query.SnapshotManager().New(newCtx, dirCacheRef, bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(description))
	step.End(err)
	if err != nil {
		return err
	}
	defer func() {
		relCtx, step := dagql.BeginStep(context.WithoutCancel(ctx), "withFiles.release")
		step.End(newRef.Release(relCtx))
	}()

	var usage snapshots.Usage
	copyCtx, copyStep := dagql.BeginStep(ctx, "withFiles.mountDestAndCopy")
	err = MountRef(copyCtx, newRef, func(root string, destMnt *mount.Mount) (rerr error) {
		var ownership *Ownership
		if owner != "" {
			var err error
			ownership, err = resolveViewOwner(root, ourDir, owner)
			if err != nil {
				return fmt.Errorf("failed to parse ownership %s: %w", owner, err)
			}
		}

		copier, err := newViewCopier(root, destMnt, ourDir, destPaths, copyDestPaths)
		if err != nil {
			return err
		}
		defer copier.Close()
		for i := range srcs {
			// Copy each file as its own withFile would: a later copy may
			// replace an earlier destination, so do not link to it.
			copier.ForgetSourceLinks()
			srcPath, destPath := srcPaths[i], copyDestPaths[i]
			opts := layercopy.CopyOptions{
				Chown:             layercopyOwnership(ownership),
				Mode:              layercopyMode(permissions),
				ReplaceExisting:   true,
				DestPathHintIsDir: destPathHintIsDirectory[i],
			}

			srcCtx, srcStep := dagql.BeginStep(copyCtx, "withFiles.mountSource")
			err := MountRef(srcCtx, srcCacheRefs[i], func(srcRoot string, srcMnt *mount.Mount) error {
				if attemptUnpackDockerCompatibility {
					resolvedSrcPath, err := containerdfs.RootPath(srcRoot, srcPath)
					if err != nil {
						return err
					}
					if isArchivePath(resolvedSrcPath) {
						realUnpackDestPath, err := copier.MaterializeDestDir(ctx, destPath)
						if err != nil {
							return err
						}
						if err := unpackArchiveFile(resolvedSrcPath, realUnpackDestPath, ownership); err != nil {
							return fmt.Errorf("failed to unpack source archive: %w", err)
						}
						return nil
					}
				}
				_, step := dagql.BeginStep(srcCtx, "withFiles.copyFile")
				err := copier.CopyFile(ctx, layercopy.Mount{Root: srcRoot, Mount: srcMnt}, srcPath, destPath, opts)
				step.End(err)
				return err
			}, mountRefAsReadOnly)
			srcStep.End(err)
			if err != nil {
				return err
			}
		}

		_, step := dagql.BeginStep(copyCtx, "withFiles.usage")
		usage, err = copier.Usage()
		step.End(err)
		return err
	})
	copyStep.End(err)
	if err != nil {
		return err
	}

	commitCtx, step := dagql.BeginStep(ctx, "withFiles.commit")
	snap, err := newRef.CommitWithUsage(commitCtx, usage)
	step.End(err)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snap)
	return nil
}

func (dir *Directory) WithTimestamps(ctx context.Context, parent dagql.ObjectResult[*Directory], timestamp int) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("withTimestamps %d", timestamp)),
	)
	if err != nil {
		return err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		resolvedDir, err := containerdfs.RootPath(root, parentDir)
		if err != nil {
			return err
		}
		modTime := time.Unix(int64(timestamp), 0)
		return filepath.WalkDir(resolvedDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return setTimestampsNoFollow(path, modTime)
		})
	})
	if err != nil {
		return err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snapshot)
	return nil
}

func (dir *Directory) WithNewDirectory(ctx context.Context, parent dagql.ObjectResult[*Directory], opCall *dagql.ResultCall, dest string, permissions fs.FileMode) error {
	dest = path.Clean(dest)
	if strings.HasPrefix(dest, "../") {
		return fmt.Errorf("cannot create directory outside parent: %s", dest)
	}

	if permissions == 0 {
		permissions = 0755
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	// MkdirAll leaves existing directories (including their permissions) alone.
	// Check before allocating a mutable snapshot so repeated calls cannot grow
	// the overlay layer chain without changing any files.
	var alreadyExists bool
	err = MountRef(ctx, parentSnapshot, func(root string, _ *mount.Mount) error {
		resolvedDir, err := ResolveInDir(root, parentDir, dest)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolvedDir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return TrimErrPathPrefix(err, root)
		}
		alreadyExists = info.IsDir()
		return nil
	}, mountRefAsReadOnly)
	if err != nil {
		return err
	}
	if alreadyExists {
		if parentSnapshot == nil {
			scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
			if err != nil {
				return err
			}
			dir.SetPath(scratchDir)
			dir.SetSnapshot(scratchSnapshot)
		} else {
			// Each Directory owns its snapshot handle. Reopen it so collecting
			// this result cannot release the parent's still-cached handle.
			reopened, err := query.SnapshotManager().GetBySnapshotID(ctx, parentSnapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
			if err != nil {
				return err
			}
			dir.SetSnapshot(reopened)
		}
		if opCall != nil {
			clientMetadata, err := engine.ClientMetadataFromContext(ctx)
			if err != nil {
				return fmt.Errorf("directory no-op equivalence client metadata: %w", err)
			}
			if clientMetadata.SessionID == "" {
				return fmt.Errorf("directory no-op equivalence: empty session ID")
			}
			if err := cache.TeachCallEquivalentToResult(ctx, clientMetadata.SessionID, opCall, parent); err != nil {
				return fmt.Errorf("teach directory withNewDirectory no-op equivalence: %w", err)
			}
		}
		return nil
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("withNewDirectory %s", dest)),
	)
	if err != nil {
		return err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		resolvedDir, err := ResolveInDir(root, parentDir, dest)
		if err != nil {
			return err
		}
		return TrimErrPathPrefix(os.MkdirAll(resolvedDir, permissions), root)
	})
	if err != nil {
		return err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snapshot)
	return nil
}

func (dir *Directory) Diff(ctx context.Context, parent dagql.ObjectResult[*Directory], other dagql.ObjectResult[*Directory]) error {
	dagqlCache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := dagqlCache.Evaluate(ctx, parent, other); err != nil {
		return err
	}
	thisDirRef, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return fmt.Errorf("failed to get directory ref: %w", err)
	}

	thisDirPath, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return fmt.Errorf("failed to get directory path: %w", err)
	}
	if thisDirPath == "" {
		thisDirPath = "/"
	}
	otherDirPath, err := other.Self().Dir.GetOrEval(ctx, other.Result)
	if err != nil {
		return fmt.Errorf("failed to get other directory path: %w", err)
	}
	if otherDirPath == "" {
		otherDirPath = "/"
	}
	if thisDirPath != "/" || otherDirPath != "/" {
		return fmt.Errorf("internal error: Directory.diff expects rebased root dirs, got %q and %q", thisDirPath, otherDirPath)
	}

	query, err := CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("failed to get current query: %w", err)
	}
	otherDirRef, err := other.Self().Snapshot.GetOrEval(ctx, other.Result)
	if err != nil {
		return fmt.Errorf("failed to get other directory ref: %w", err)
	}

	var ref bkcache.ImmutableRef
	if thisDirRef == nil {
		if otherDirRef == nil {
			ref = nil
		} else {
			ref, err = query.SnapshotManager().GetBySnapshotID(
				ctx,
				otherDirRef.SnapshotID(),
				bkcache.NoUpdateLastUsed,
			)
		}
	} else {
		ref, err = query.SnapshotManager().ApplySnapshotDiff(
			ctx,
			thisDirRef,
			otherDirRef,
			bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
			bkcache.WithDescription("directory diff"),
		)
		if err != nil {
			return fmt.Errorf("failed to diff directories: %w", err)
		}
	}
	if err != nil {
		return fmt.Errorf("failed to diff directories: %w", err)
	}
	if ref == nil {
		scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return err
		}
		dir.SetPath(scratchDir)
		dir.SetSnapshot(scratchSnapshot)
		return nil
	}
	dir.SetPath("/")
	dir.SetSnapshot(ref)
	return nil
}

func (dir *Directory) WithChanges(ctx context.Context, parent dagql.ObjectResult[*Directory], changes dagql.ObjectResult[*Changeset]) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent, changes); err != nil {
		return err
	}
	ourDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(ourDir)

	currentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}

	paths, err := changes.Self().ComputePaths(ctx)
	if err != nil {
		return fmt.Errorf("compute paths: %w", err)
	}
	if changesetPathsEmpty(paths) {
		if currentSnapshot == nil {
			scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
			if err != nil {
				return err
			}
			dir.SetPath(scratchDir)
			dir.SetSnapshot(scratchSnapshot)
			return nil
		}
		// Reopen rather than sharing the parent's ref instance: each cached
		// Directory value owns its snapshot handle and releases it when its
		// cache entry is collected, so sharing one instance would let this
		// result's collection invalidate the parent's still-cached snapshot.
		query, err := CurrentQuery(ctx)
		if err != nil {
			return err
		}
		reopened, err := query.SnapshotManager().GetBySnapshotID(ctx, currentSnapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
		if err != nil {
			return err
		}
		dir.SetSnapshot(reopened)
		return nil
	}

	// Copy the changed paths straight out of After rather than out of a
	// structural Before.diff(After): the copy is filtered to the changeset's
	// declared paths either way, and only descends into their parents, so it
	// costs the size of the change. A structural diff instead walks both
	// whole trees, and forces Before to be built just for that. A changeset
	// that only removes paths copies nothing, so After isn't needed either.
	var afterSnapshot bkcache.ImmutableRef
	afterPath := "/"
	if len(paths.Added) > 0 || len(paths.Modified) > 0 {
		after := changes.Self().After
		if err := cache.Evaluate(ctx, after); err != nil {
			return fmt.Errorf("evaluate after: %w", err)
		}
		afterSnapshot, err = after.Self().Snapshot.GetOrEval(ctx, after.Result)
		if err != nil {
			return fmt.Errorf("after snapshot: %w", err)
		}
		afterPath, err = after.Self().Dir.GetOrEval(ctx, after.Result)
		if err != nil {
			return fmt.Errorf("after path: %w", err)
		}
		if afterPath == "" {
			afterPath = "/"
		}
	}

	currentSnapshot, err = dir.applyChangesToSnapshot(ctx, currentSnapshot, ourDir, afterSnapshot, afterPath, paths)
	if err != nil {
		return fmt.Errorf("apply changes to target: %w", err)
	}

	if currentSnapshot == nil {
		scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return err
		}
		dir.SetPath(scratchDir)
		dir.SetSnapshot(scratchSnapshot)
		return nil
	}
	dir.SetSnapshot(currentSnapshot)
	return nil
}

func (dir *Directory) applyChangesToSnapshot(
	ctx context.Context,
	parentSnapshot bkcache.ImmutableRef,
	targetDir string,
	srcSnapshot bkcache.ImmutableRef,
	srcPath string,
	paths *ChangesetPaths,
) (bkcache.ImmutableRef, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("Directory.withChanges"),
	)
	if err != nil {
		return nil, err
	}
	defer newRef.Release(context.WithoutCancel(ctx))

	// The source holds more than the changeset declares: all of After, which
	// can also carry metadata-only changes the changeset excludes. Copy only
	// its declared paths so nothing else can overwrite independent edits in
	// the target.
	changedPaths := make(map[string]struct{})
	for _, p := range slices.Concat(paths.Added, paths.Modified) {
		changedPaths[p] = struct{}{}
	}

	var usage snapshots.Usage
	err = MountRef(ctx, newRef, func(root string, destMnt *mount.Mount) error {
		// Changes apply within the target directory (see
		// layercopy.BoundedRootPath).
		boundary, err := viewBase(root, targetDir)
		if err != nil {
			return err
		}
		copier, err := layercopy.NewCopier(layercopy.Mount{Root: root, Mount: destMnt, Boundary: boundary})
		if err != nil {
			return err
		}
		defer copier.Close()

		if err := removeChangesetPaths(root, targetDir, paths.Removed); err != nil {
			return err
		}
		targetDir := boundary

		if srcSnapshot != nil {
			err = MountRef(ctx, srcSnapshot, func(srcRoot string, srcMnt *mount.Mount) error {
				return copier.Copy(ctx,
					layercopy.Mount{Root: srcRoot, Mount: srcMnt},
					srcPath,
					targetDir,
					layercopy.CopyOptions{
						CopyDirContents: true,
						ReplaceExisting: true,
						Filter: layercopy.Filter{
							Only: changedPaths,
						},
					},
				)
			}, mountRefAsReadOnly)
			if err != nil {
				return fmt.Errorf("copy changed paths: %w", err)
			}
		}

		if err := mkdirChangesetAddedDirs(ctx, copier, targetDir, paths); err != nil {
			return err
		}

		usage, err = copier.Usage()
		return err
	})
	if err != nil {
		return nil, err
	}

	ref, err := newRef.CommitWithUsage(ctx, usage)
	if err != nil {
		return nil, fmt.Errorf("commit changed directory: %w", err)
	}
	return ref, nil
}

func changesetPathsEmpty(paths *ChangesetPaths) bool {
	return paths == nil || (len(paths.Added) == 0 && len(paths.Modified) == 0 && len(paths.Removed) == 0)
}

func removeChangesetPaths(root, targetDir string, removed []string) error {
	for _, p := range removed {
		fullPath, err := ResolveInDirWithoutFinalSymlink(root, targetDir, p)
		if err != nil {
			return err
		}
		_, statErr := os.Lstat(fullPath)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return TrimErrPathPrefix(statErr, root)
		}
		if err := os.RemoveAll(fullPath); err != nil {
			return TrimErrPathPrefix(err, root)
		}
	}
	return nil
}

func mkdirChangesetAddedDirs(ctx context.Context, copier *layercopy.Copier, targetDir string, paths *ChangesetPaths) error {
	for _, p := range changesetEmptyAddedDirs(paths) {
		if err := copier.Mkdir(ctx, path.Join(targetDir, p), layercopy.CopyOptions{
			ReplaceExisting: true,
		}); err != nil {
			return err
		}
	}
	return nil
}

func changesetEmptyAddedDirs(paths *ChangesetPaths) []string {
	var contentPaths []string
	for _, p := range paths.Added {
		if !strings.HasSuffix(p, "/") {
			contentPaths = append(contentPaths, p)
		}
	}
	contentPaths = append(contentPaths, paths.Modified...)

	var addedDirs []string
	for _, p := range paths.Added {
		if !strings.HasSuffix(p, "/") {
			continue
		}
		dir := strings.TrimSuffix(p, "/")
		prefix := dir + "/"
		empty := true
		for _, contentPath := range contentPaths {
			if strings.HasPrefix(contentPath, prefix) {
				empty = false
				break
			}
		}
		if empty {
			addedDirs = append(addedDirs, dir)
		}
	}
	return addedDirs
}

func (dir *Directory) Without(ctx context.Context, parent dagql.ObjectResult[*Directory], opCall *dagql.ResultCall, teachNoopEquivalence bool, paths ...string) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	snapshot, anyPathsRemoved, err := dir.withoutPathsFromSnapshot(ctx, parentSnapshot, parentDir, paths...)
	if err != nil {
		return err
	}
	if snapshot == nil {
		scratchDir, scratchSnapshot, err := loadCanonicalScratchDirectory(ctx)
		if err != nil {
			return err
		}
		dir.SetPath(scratchDir)
		dir.SetSnapshot(scratchSnapshot)
	} else {
		dir.SetSnapshot(snapshot)
	}

	if teachNoopEquivalence && !anyPathsRemoved && opCall != nil && parent.Self() != nil {
		clientMetadata, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return fmt.Errorf("directory no-op equivalence client metadata: %w", err)
		}
		if clientMetadata.SessionID == "" {
			return fmt.Errorf("directory no-op equivalence: empty session ID")
		}
		if err := cache.TeachCallEquivalentToResult(ctx, clientMetadata.SessionID, opCall, parent); err != nil {
			return fmt.Errorf("teach directory without no-op equivalence: %w", err)
		}
	}

	return nil
}

func (dir *Directory) Exists(ctx context.Context, self dagql.ObjectResult[*Directory], srv *dagql.Server, targetPath string, targetType ExistsType, doNotFollowSymlinks bool) (bool, error) {
	stat, err := dir.Stat(ctx, self, srv, targetPath, doNotFollowSymlinks || targetType == ExistsTypeSymlink)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}

	switch targetType {
	case ExistsTypeDirectory:
		return stat.FileType == FileTypeDirectory, nil
	case ExistsTypeRegular:
		return stat.FileType == FileTypeRegular, nil
	case ExistsTypeSymlink:
		return stat.FileType == FileTypeSymlink, nil
	case "":
		return true, nil
	default:
		return false, fmt.Errorf("invalid path type %s", targetType)
	}
}

type Stat struct {
	Size        int      `field:"true" doc:"file size"`
	Name        string   `field:"true" doc:"file name"`
	FileType    FileType `field:"true" doc:"file type"`
	Permissions int      `field:"true" doc:"permission bits"`
}

var _ dagql.PersistedObject = (*Stat)(nil)
var _ dagql.PersistedObjectDecoder = (*Stat)(nil)

func (*Stat) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Stat",
		NonNull:   false,
	}
}

func (*Stat) TypeDescription() string {
	return "A file or directory status object."
}

func (s *Stat) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if s == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted stat: nil stat")
	}
	return encodePersistedObjectPayload(s)
}

func (*Stat) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	_ = ctx
	_ = dec
	var s Stat
	if err := json.Unmarshal(payload, &s); err != nil {
		return nil, fmt.Errorf("decode persisted stat payload: %w", err)
	}
	return &s, nil
}

func (s *Stat) IsDir() bool {
	return s != nil && s.FileType == FileTypeDirectory
}

func (s Stat) Clone() *Stat {
	cp := s
	return &cp
}

func (dir *Directory) Stat(ctx context.Context, self dagql.ObjectResult[*Directory], srv *dagql.Server, targetPath string, doNotFollowSymlinks bool) (*Stat, error) {
	if targetPath == "" {
		return nil, &os.PathError{Op: "stat", Path: targetPath, Err: syscall.ENOENT}
	}

	immutableRef, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}
	if immutableRef == nil {
		return nil, &os.PathError{Op: "stat", Path: targetPath, Err: syscall.ENOENT}
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return nil, err
	}

	osStatFunc := os.Stat
	rootPathFunc := ResolveInDir
	if doNotFollowSymlinks {
		// symlink testing requires the Lstat call, which does NOT follow symlinks
		osStatFunc = os.Lstat
		// similarly, the final symlink must not be resolved
		rootPathFunc = ResolveInDirWithoutFinalSymlink
	}

	var fileInfo os.FileInfo
	var isDir bool
	err = MountRef(ctx, immutableRef, func(root string, _ *mount.Mount) error {
		resolvedPath, err := rootPathFunc(root, dirPath, targetPath)
		if err != nil {
			return err
		}
		base, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		isDir = resolvedPath == base
		fileInfo, err = osStatFunc(resolvedPath)
		return TrimErrPathPrefix(err, root)
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &os.PathError{Op: "stat", Path: targetPath, Err: syscall.ENOENT}
		}
		return nil, err
	}

	m := fileInfo.Mode()

	stat := &Stat{
		Size:        int(fileInfo.Size()),
		Name:        fileInfo.Name(),
		Permissions: int(fileInfo.Mode().Perm()),
	}
	if isDir && path.Clean(dirPath) != "/" {
		// The directory itself, however the path led back to it, goes by its
		// own name, as Directory.name reports it, even if it was selected
		// through a symlink.
		stat.Name = path.Base(dirPath)
	}

	if m.IsDir() {
		stat.FileType = FileTypeDirectory
	} else if m.IsRegular() {
		stat.FileType = FileTypeRegular
	} else if m&fs.ModeSymlink != 0 {
		stat.FileType = FileTypeSymlink
	} else {
		stat.FileType = FileTypeUnknown
	}

	return stat, nil
}

func (dir *Directory) Export(ctx context.Context, self dagql.ObjectResult[*Directory], destPath string, merge bool) (rerr error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("failed to get engine client: %w", err)
	}

	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return err
	}
	ctx, span := Tracer(ctx).Start(ctx, fmt.Sprintf("export directory %s to host %s", dirPath, destPath))
	defer telemetry.EndWithCause(span, &rerr)

	immutableRef, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return fmt.Errorf("failed to evaluate directory: %w", err)
	}
	if immutableRef == nil {
		return errEmptyResultRef
	}

	return MountRef(ctx, immutableRef, func(root string, _ *mount.Mount) error {
		root, err = containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		return bk.LocalDirExport(ctx, root, destPath, merge, nil)
	})
}

func (dir *Directory) Mount(ctx context.Context, self dagql.ObjectResult[*Directory], f func(string) error) error {
	snapshot, err := dir.Snapshot.GetOrEval(ctx, self.Result)
	if err != nil {
		return err
	}
	if snapshot == nil {
		return errEmptyResultRef
	}
	dirPath, err := dir.Dir.GetOrEval(ctx, self.Result)
	if err != nil {
		return err
	}

	return MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
		src, err := containerdfs.RootPath(root, dirPath)
		if err != nil {
			return err
		}
		return f(src)
	}, mountRefAsReadOnly)
}

func (dir *Directory) WithSymlink(ctx context.Context, parent dagql.ObjectResult[*Directory], target, linkName string) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("symlink %s -> %s", linkName, target)),
	)
	if err != nil {
		return err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		linkDir, linkBasename := filepath.Split(path.Join("/", linkName))
		resolvedLinkDir, err := ResolveInDir(root, parentDir, linkDir)
		if err != nil {
			return err
		}
		err = os.MkdirAll(resolvedLinkDir, 0755)
		if err != nil {
			return err
		}
		resolvedLinkName := path.Join(resolvedLinkDir, linkBasename)
		return os.Symlink(target, resolvedLinkName)
	})
	if err != nil {
		return err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snapshot)
	return nil
}

func ParseDirectoryOwner(owner string) (*Ownership, error) {
	uidStr, gidStr, hasGroup := strings.Cut(owner, ":")
	var uid, gid int
	uid, err := parseUID(uidStr)
	if err != nil {
		return nil, fmt.Errorf("invalid uid %q: %w", uidStr, err)
	}
	if hasGroup {
		gid, err = parseUID(gidStr)
		if err != nil {
			return nil, fmt.Errorf("invalid gid %q: %w", gidStr, err)
		}
	}
	if !hasGroup {
		gid = uid
	}

	return &Ownership{
		UID: uid,
		GID: gid,
	}, nil
}

// resolveViewOwner resolves owner, a user and group by name or id, for the
// directory at dirPath of the filesystem mounted at root, in that directory's
// own account databases, as if it were the whole filesystem.
func resolveViewOwner(root, dirPath, owner string) (*Ownership, error) {
	boundary, err := viewBase(root, dirPath)
	if err != nil {
		return nil, err
	}
	return resolveDirectoryOwner(filepath.Join(root, boundary), owner)
}

func resolveDirectoryOwner(root, owner string) (*Ownership, error) {
	uidOrName, gidOrName, hasGroup := strings.Cut(owner, ":")

	uid, err := parseUID(uidOrName)
	if err != nil {
		passwdPath, err := containerdfs.RootPath(root, "/etc/passwd")
		if err != nil {
			return nil, err
		}
		passwdFile, err := os.Open(passwdPath)
		if err != nil {
			return nil, TrimErrPathPrefix(err, root)
		}
		defer passwdFile.Close()

		uid, err = findUID(passwdFile, uidOrName)
		if err != nil {
			return nil, fmt.Errorf("find uid: %w", err)
		}
	}

	var gid int
	if hasGroup {
		gid, err = parseUID(gidOrName)
		if err != nil {
			groupPath, err := containerdfs.RootPath(root, "/etc/group")
			if err != nil {
				return nil, err
			}
			groupFile, err := os.Open(groupPath)
			if err != nil {
				return nil, TrimErrPathPrefix(err, root)
			}
			defer groupFile.Close()

			gid, err = findGID(groupFile, gidOrName)
			if err != nil {
				return nil, fmt.Errorf("find gid: %w", err)
			}
		}
	} else {
		gid = uid
	}

	return &Ownership{
		UID: uid,
		GID: gid,
	}, nil
}

func (dir *Directory) Chown(ctx context.Context, parent dagql.ObjectResult[*Directory], chownPath string, owner string) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	if err := cache.Evaluate(ctx, parent); err != nil {
		return err
	}
	parentDir, err := parent.Self().Dir.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	dir.SetPath(parentDir)
	parentSnapshot, err := parent.Self().Snapshot.GetOrEval(ctx, parent.Result)
	if err != nil {
		return err
	}
	newRef, err := query.SnapshotManager().New(
		ctx,
		parentSnapshot,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("chown %s %s", chownPath, owner)),
	)
	if err != nil {
		return err
	}
	err = MountRef(ctx, newRef, func(root string, _ *mount.Mount) error {
		ownership, err := resolveViewOwner(root, parentDir, owner)
		if err != nil {
			return fmt.Errorf("failed to parse ownership %s: %w", owner, err)
		}

		chownPath, err := ResolveInDir(root, parentDir, chownPath)
		if err != nil {
			return err
		}

		err = filepath.WalkDir(chownPath, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := os.Lchown(path, ownership.UID, ownership.GID); err != nil {
				return fmt.Errorf("failed to set chown %s: %w", path, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to walk %s: %w", chownPath, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	snapshot, err := newRef.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetSnapshot(snapshot)
	return nil
}

func ValidateFileName(file string) error {
	baseFileName := filepath.Base(file)
	if len(baseFileName) > 255 {
		return errors.New("File name length exceeds the maximum supported 255 characters")
	}
	return nil
}

func validateFileName(file string) error {
	return ValidateFileName(file)
}

func SupportsDirSlash(ctx context.Context) bool {
	return Supports(ctx, "v0.17.0")
}

// TODO deprecate ExistsType in favor of FileType

type ExistsType string

var ExistsTypes = dagql.NewEnum[ExistsType]()

var (

	// NOTE calling ExistsTypes.Register("DIRECTORY", ...) will generate:
	// const (
	//     ExistsTypeDirectory ExistsType = "DIRECTORY"
	//     Directory ExistsType = ExistsTypeDirectory
	// )
	// which will conflict with "type Directory struct { ... }",
	// therefore everything will have a _TYPE suffix to avoid naming conflicts

	ExistsTypeRegular = ExistsTypes.Register("REGULAR_TYPE",
		"Tests path is a regular file")
	ExistsTypeDirectory = ExistsTypes.Register("DIRECTORY_TYPE",
		"Tests path is a directory")
	ExistsTypeSymlink = ExistsTypes.Register("SYMLINK_TYPE",
		"Tests path is a symlink")
)

func (et ExistsType) Type() *ast.Type {
	return &ast.Type{
		NamedType: "ExistsType",
		NonNull:   false,
	}
}

func (et ExistsType) TypeDescription() string {
	return "File type."
}

func (et ExistsType) Decoder() dagql.InputDecoder {
	return ExistsTypes
}

func (et ExistsType) ToLiteral() call.Literal {
	return ExistsTypes.Literal(et)
}

func (et ExistsType) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(et))
}

func (et *ExistsType) UnmarshalJSON(payload []byte) error {
	var str string
	if err := json.Unmarshal(payload, &str); err != nil {
		return err
	}
	*et = ExistsType(str)
	return nil
}

type FileType string

var FileTypes = dagql.NewEnum[FileType]()

var (
	FileTypeRegular   = FileTypes.RegisterView("REGULAR", enumView, "regular file type")
	FileTypeDirectory = FileTypes.RegisterView("DIRECTORY", enumView, "directory file type")
	FileTypeSymlink   = FileTypes.RegisterView("SYMLINK", enumView, "symlink file type")
	FileTypeUnknown   = FileTypes.Register("UNKNOWN", "unknown file type")

	_ = FileTypes.AliasView("REGULAR_TYPE", "REGULAR", enumView)
	_ = FileTypes.AliasView("DIRECTORY_TYPE", "DIRECTORY", enumView)
	_ = FileTypes.AliasView("SYMLINK_TYPE", "SYMLINK", enumView)
)

func (ft FileType) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FileType",
		NonNull:   false,
	}
}

func (ft FileType) TypeDescription() string {
	return "File type."
}

func (ft FileType) Decoder() dagql.InputDecoder {
	return FileTypes
}

func (ft FileType) ToLiteral() call.Literal {
	return FileTypes.Literal(ft)
}

func (ft FileType) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(ft))
}

func (ft *FileType) UnmarshalJSON(payload []byte) error {
	var str string
	if err := json.Unmarshal(payload, &str); err != nil {
		return err
	}
	*ft = FileType(str)
	return nil
}

func FileModeToFileType(m fs.FileMode) FileType {
	if m.IsDir() {
		return FileTypeDirectory
	} else if m.IsRegular() {
		return FileTypeRegular
	} else if m&fs.ModeSymlink != 0 {
		return FileTypeSymlink
	} else {
		return FileTypeUnknown
	}
}
