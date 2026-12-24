package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"

	"github.com/dagger/dagger/dagql"
)

const persistedDirectoryLazyKindGitSparseFiles = "gitSparseFiles"

// DirectoryGitSparseFilesLazy writes the files of GitRepository.__sparseFiles
// when something first reads them, so a read that nothing reads whole, because
// each part of it is selected on its own (GitSparseRead), fetches none of them.
type DirectoryGitSparseFilesLazy struct {
	LazyState
	Repo dagql.ObjectResult[*GitRepository]
	// Files and Dirs are the call's own arguments, so a record holds them once.
	Files []string
	Dirs  []string
}

// gitSparsePartRead is the read an evaluation of one of its parts belongs to
// (WithGitSparsePartRead).
type gitSparsePartRead struct {
	// part is the operation that writes the part's files.
	part *DirectoryGitSparseFilesLazy
	// files are the read's.
	files []string
	// parts is what the read's tree keeps of the fetches of its parts.
	parts *gitSparseParts
}

// gitSparseParts is what a read's own tree keeps of the fetches of its parts
// (WithGitSparsePartRead), in memory only.
type gitSparseParts struct {
	// asked is set once a part has had to ask the remote for files.
	asked atomic.Bool
	// rest is the last request for a part's files that also brought files of
	// the rest of the read.
	rest atomic.Pointer[gitSparseRest]
}

// gitSparseRest is a request that asked for the files of a read beside those of
// the part that made it.
type gitSparseRest struct {
	start, end time.Time
	// brought are the object IDs of the read's files that it brought.
	brought map[string]bool
}

// fetched records what fetching the files of one part, own, asked the remote
// for. read are the files of its read, when the request asked for them too. It
// returns an earlier request for the rest of the read that brought some of own,
// and nil when none did or this part had to ask for files itself.
func (parts *gitSparseParts) fetched(own, read []string, counts gitBlobFetch) *gitSparseRest {
	if counts.missing == 0 {
		earlier := parts.rest.Load()
		if earlier != nil && slices.ContainsFunc(own, func(oid string) bool { return earlier.brought[oid] }) {
			return earlier
		}
		return nil
	}
	parts.asked.Store(true)
	if counts.first == nil || len(read) == 0 {
		return nil
	}
	ofRead := make(map[string]bool, len(read))
	for _, oid := range read {
		ofRead[oid] = true
	}
	// own's are among them: another part can have a file with the same
	// content as one of own, and it is written from what this one brought.
	brought := make(map[string]bool, len(counts.first.blobs))
	for _, oid := range counts.first.blobs {
		if ofRead[oid] {
			brought[oid] = true
		}
	}
	parts.rest.Store(&gitSparseRest{start: counts.first.start, end: counts.first.end, brought: brought})
	return nil
}

// attribute is what a span reports of the request whose files its evaluation
// used (CacheSharedIntervalAttr).
func (rest *gitSparseRest) attribute() attribute.KeyValue {
	return attribute.StringSlice(telemetryattrs.CacheSharedIntervalAttr, []string{
		strconv.FormatInt(rest.start.UnixNano(), 10),
		strconv.FormatInt(rest.end.UnixNano(), 10),
	})
}

type gitSparsePartReadKey struct{}

// WithGitSparsePartRead returns a context in which evaluating part, a
// GitRepository.__sparseFiles tree of some of files, which whole, a read's own
// tree, holds, is taking that part of the read. Once a part of whole has had to
// ask the remote for files, the next part that has to asks for the rest of
// files in the same request, so that taking parts of a read one after another
// doesn't ask for each one's files. Parts evaluated together ask for their own,
// and none of the rest. The request is made by one part's own evaluation, so
// its time is that part's, and a later part whose files it brought reports when
// it was made (CacheSharedIntervalAttr).
func WithGitSparsePartRead(ctx context.Context, whole *Directory, files []string, part *Directory) context.Context {
	part.outputMu.RLock()
	lazy, ok := part.Lazy.(*DirectoryGitSparseFilesLazy)
	part.outputMu.RUnlock()
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, gitSparsePartReadKey{}, &gitSparsePartRead{part: lazy, files: files, parts: &whole.sparseParts})
}

// NewGitSparseFilesDirectory is the directory GitRepository.__sparseFiles
// returns: exactly files and dirs, written when first read (SparseFiles).
func NewGitSparseFilesDirectory(platform Platform, repo dagql.ObjectResult[*GitRepository], files, dirs []string) *Directory {
	dir := &Directory{
		Platform: platform,
		Lazy: &DirectoryGitSparseFilesLazy{
			LazyState: NewLazyState(),
			Repo:      repo,
			Files:     files,
			Dirs:      dirs,
		},
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath("/" + gitSparseTreeDir)
	return dir
}

type persistedDirectoryGitSparseFilesLazy struct {
	RepoResultID uint64 `json:"repoResultID"`
}

func (p *persistedDirectoryGitSparseFilesLazy) validate() error {
	if p.RepoResultID == 0 {
		return fmt.Errorf("DirectoryGitSparseFilesLazy: missing repoResultID")
	}
	return nil
}

// Evaluate fetches and writes the files. SparseFiles first lists the
// repository with the reading session's credentials, so it is that session,
// wherever and whenever it reads the files, that must be allowed to.
func (lazy *DirectoryGitSparseFilesLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return evaluateGitTreeInto(ctx, &lazy.LazyState, "GitRepository.__sparseFiles", dir, func(ctx context.Context, srv *dagql.Server) (*Directory, error) {
		backend, ok := lazy.Repo.Self().Backend.(*RemoteGitRepository)
		if !ok {
			return nil, fmt.Errorf("sparse files: %T is not a remote repository", lazy.Repo.Self().Backend)
		}
		// Readers of one repository recipe share its credentials, so they may
		// share fetches.
		poolKey, err := lazy.Repo.RecipeDigest(ctx)
		if err != nil {
			return nil, err
		}
		// Only this operation's own files are a part of the read, not those
		// of another one evaluated on the way.
		read, _ := ctx.Value(gitSparsePartReadKey{}).(*gitSparsePartRead)
		if read != nil && read.part != lazy {
			read = nil
		}
		src, err := backend.SparseFiles(ctx, srv, poolKey.String(), lazy.Files, lazy.Dirs, read)
		if err != nil {
			return nil, err
		}
		if err := moveDirectoryOutput(dir, src); err != nil {
			return src, err
		}
		return nil, nil
	})
}

func (lazy *DirectoryGitSparseFilesLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	repo, err := attachLazyInput(attach, lazy.Repo, "DirectoryGitSparseFilesLazy.Repo")
	if err != nil {
		return nil, err
	}
	lazy.Repo = repo
	return []dagql.AnyResult{repo}, nil
}

func (lazy *DirectoryGitSparseFilesLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	repoID, err := encodePersistedObjectRef(enc, lazy.Repo, "DirectoryGitSparseFilesLazy.Repo")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryGitSparseFilesLazy{RepoResultID: repoID})
}

func decodeDirectoryGitSparseFilesLazy(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (Lazy[*Directory], error) {
	var p persistedDirectoryGitSparseFilesLazy
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, fmt.Errorf("decode DirectoryGitSparseFilesLazy: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	call := dec.Call()
	if call == nil || call.Field != gitSparseFilesField {
		return nil, fmt.Errorf("decode DirectoryGitSparseFilesLazy: the record's call is not %s", gitSparseFilesField)
	}
	files, dirs, err := gitSparseFilesCallArgs(call)
	if err != nil {
		return nil, fmt.Errorf("decode DirectoryGitSparseFilesLazy: %w", err)
	}
	repo, err := loadPersistedObjectResultByResultID[*GitRepository](ctx, dec, p.RepoResultID, "DirectoryGitSparseFilesLazy.Repo")
	if err != nil {
		return nil, err
	}
	return &DirectoryGitSparseFilesLazy{LazyState: NewLazyState(), Repo: repo, Files: files, Dirs: dirs}, nil
}
