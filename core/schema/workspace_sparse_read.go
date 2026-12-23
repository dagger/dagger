package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// A Git workspace's filtered read whose files a tree of the read's own holds
// (core.GitSparseRead) is made without them, so that something that takes one
// directory of it fetches that directory alone, and is the same work on a commit
// that didn't change it. A directory is selected from a read of only what's
// there. Everything else reads the whole read and identifies it by its files.

// sparseReadOf returns the read dir is, or nil if it isn't a read of a tree of
// its own. A call that can't be followed is logged and taken for none: the
// read is then read whole.
func sparseReadOf(ctx context.Context, dir dagql.ObjectResult[*core.Directory]) *core.GitSparseRead {
	call, err := dir.ResultCall()
	var read *core.GitSparseRead
	if err == nil {
		read, err = core.GitSparseReadOfCall(ctx, call)
	}
	if err != nil {
		slog.Warn("reading a directory's call for a sparse read failed", "error", err)
		return nil
	}
	return read
}

// keyedSparseRead identifies dir by its files if it is a read of a tree of its
// own, which reads it (keyByFiles). A copy of it, or into it, is then keyed as
// one of a read made eagerly is.
func keyedSparseRead(ctx context.Context, dir dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
	if dir.Self() == nil || sparseReadOf(ctx, dir) == nil {
		return dir, nil
	}
	return keyByFiles(ctx, dir)
}

// keyByFiles is contentKeyedFilteredRead for a read of a tree of its own, which
// fails if reading it does: its tree has every directory it is of, so what
// fails is fetching or writing its files.
func keyByFiles(ctx context.Context, dir dagql.ObjectResult[*core.Directory]) (dagql.ObjectResult[*core.Directory], error) {
	call, err := dir.ResultCall()
	if err != nil || call.ContentDigest() != "" {
		return dir, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return dir, err
	}
	if err := cache.Evaluate(ctx, dir); err != nil {
		return dir, err
	}
	return contentKeyedFilteredRead(ctx, ".", dir)
}

// narrowedSparseRead makes the read of only what of read holds p, keyed by its
// files, if there is one smaller than read (core.GitSparseRead.Narrow). Parts
// of read taken one after another don't each ask the remote for their own
// files (core.FetchGitSparsePart).
func narrowedSparseRead(
	ctx context.Context,
	read *core.GitSparseRead,
	p string,
) (narrowed dagql.ObjectResult[*core.Directory], ok bool, _ error) {
	files, ok := read.Narrow(p)
	if !ok || read.Repo.ResultID == 0 {
		return narrowed, false, nil
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return narrowed, false, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return narrowed, false, err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return narrowed, false, err
	}
	loaded, err := cache.LoadResultByResultID(ctx, md.SessionID, srv, read.Repo.ResultID)
	if err != nil {
		return narrowed, false, fmt.Errorf("sparse read: load repository: %w", err)
	}
	repo, isRepo := loaded.(dagql.ObjectResult[*core.GitRepository])
	if !isRepo {
		return narrowed, false, fmt.Errorf("sparse read: repository is a %T", loaded)
	}
	part, err := core.LoadGitSparseFiles(ctx, srv, repo, files)
	if err != nil {
		return narrowed, false, err
	}
	root := part
	if read.Dir != "" {
		if err := srv.Select(ctx, root, &root, dagql.Selector{
			Field: "directory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(read.Dir)}},
		}); err != nil {
			return narrowed, false, err
		}
	}
	rootID, err := root.ID()
	if err != nil {
		return narrowed, false, err
	}
	filter := core.CopyFilter{Include: read.Include, Exclude: read.Exclude}
	if err := srv.Select(ctx, srv.Root(), &narrowed,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withDirectory", Args: workspaceFilterWithDirectoryArgs(rootID, filter, false)},
	); err != nil {
		return narrowed, false, err
	}
	narrowedCall, err := narrowed.ResultCall()
	if err != nil {
		return narrowed, false, err
	}
	// With no digest yet, the part is about to be read.
	if narrowedCall.ContentDigest() == "" && read.Tree.ResultID != 0 {
		whole, err := cache.LoadResultByResultID(ctx, md.SessionID, srv, read.Tree.ResultID)
		if err == nil {
			err = fetchSparsePart(ctx, srv, whole, read.Files, part, narrowed)
		}
		if err != nil {
			// Reading the part fetches its files itself, and reports what fails.
			slog.Warn("sparse read: fetching a part ahead of reading it failed", "error", err)
		}
	}
	narrowed, err = keyByFiles(ctx, narrowed)
	if err != nil {
		return narrowed, false, err
	}
	return narrowed, true, nil
}

// fetchSparsePart is core.FetchGitSparsePart of whole, a read's own tree.
func fetchSparsePart(
	ctx context.Context,
	srv *dagql.Server,
	whole dagql.AnyResult,
	files []string,
	part, narrowed dagql.ObjectResult[*core.Directory],
) error {
	dir, ok := whole.(dagql.ObjectResult[*core.Directory])
	if !ok {
		return fmt.Errorf("the read's tree is a %T", whole)
	}
	return core.FetchGitSparsePart(ctx, srv, dir.Self(), files, part, narrowed)
}

// selectDirectory is Directory.directory. Of a read of a tree of its own whose
// files aren't here, it selects from a read of only what's there, so that
// nothing else is fetched. A read whose files are here is selected from itself:
// a read of only what's there would write it all over again, for each directory
// taken. Either way what is selected is keyed by what it holds, so it is the
// same work to whatever uses it.
func (s *directorySchema) selectDirectory(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args subdirectoryArgs,
) (res dagql.ObjectResult[*core.Directory], _ error) {
	if read := sparseReadOf(ctx, parent); read != nil {
		// Repairing broken symlinks copies their targets from parent, so it
		// takes the whole read.
		_, here := parent.Self().Snapshot.Peek()
		if !here && !args.ResolveBrokenSymlinks && !core.SubdirectoryIsSelf(args.Path) {
			narrowed, ok, err := narrowedSparseRead(ctx, read, args.Path)
			if err != nil {
				return res, err
			}
			if ok {
				srv, err := core.CurrentDagqlServer(ctx)
				if err != nil {
					return res, err
				}
				return res, srv.Select(ctx, narrowed, &res, dagql.Selector{
					Field: "directory",
					Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(args.Path)}},
				})
			}
		}
		keyed, err := keyByFiles(ctx, parent)
		if err != nil {
			return res, err
		}
		parent = keyed
	}
	return maintainContentHashing(s.subdirectory)(ctx, parent, args)
}

// selectFile is Directory.file. A file of a read of a tree of its own is taken
// from the whole read, which is fetched once however many of its files are
// taken, one after another.
func (s *directorySchema) selectFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Directory],
	args dirFileArgs,
) (res dagql.ObjectResult[*core.File], _ error) {
	parent, err := keyedSparseRead(ctx, parent)
	if err != nil {
		return res, err
	}
	return s.file(ctx, parent, args)
}
