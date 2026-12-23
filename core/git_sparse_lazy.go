package core

import (
	"context"
	"encoding/json"
	"fmt"

	bkcache "github.com/dagger/dagger/engine/snapshots"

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

// FetchGitSparsePart fetches, before part is written, what of it the Git mirror
// lacks. part is a GitRepository.__sparseFiles tree of some of files, which
// whole, a read's own tree, holds, and narrowed is the read of part that is
// about to be made. Once this has had to fetch for a part of whole, the next
// part it has to fetch for brings the rest of files with it, so that taking
// parts of a read one after another doesn't ask the remote for each one's
// files. Parts taken together ask for their own together, and none of the rest.
// It does nothing unless making narrowed would write part from Git here.
func FetchGitSparsePart(
	ctx context.Context,
	dag *dagql.Server,
	whole *Directory,
	files []string,
	part, narrowed dagql.ObjectResult[*Directory],
) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	// Files that are here, or that can be downloaded, aren't written from Git.
	// Another engine having written them isn't enough: without an address to
	// download them from, they are written again here.
	for _, dir := range []dagql.ObjectResult[*Directory]{narrowed, part} {
		if _, here := dir.Self().Snapshot.Peek(); here || cache.HasPartOffer(dir, "snapshot") {
			return nil
		}
	}
	part.Self().outputMu.RLock()
	lazy, ok := part.Self().Lazy.(*DirectoryGitSparseFilesLazy)
	part.Self().outputMu.RUnlock()
	if !ok {
		return nil
	}
	repo, ok := lazy.Repo.Self().Backend.(*RemoteGitRepository)
	if !ok {
		return nil
	}
	poolKey, err := lazy.Repo.RecipeDigest(ctx)
	if err != nil {
		return err
	}
	return repo.fetchSparsePart(ctx, dag, poolKey.String(), lazy.Files, files, &whole.sparsePartAsked)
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
		src, err := backend.SparseFiles(ctx, srv, poolKey.String(), lazy.Files, lazy.Dirs)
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
