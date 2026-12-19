package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/core/mount"
	containerdfs "github.com/containerd/continuity/fs"
	bkcontenthash "github.com/dagger/dagger/engine/contenthash"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/opencontainers/go-digest"
	"resenje.org/singleflight"

	"github.com/dagger/dagger/dagql"
	telemetry "github.com/dagger/otel-go"
)

var checksumG singleflight.Group[string, digest.Digest]

// ExtraDigestLabelTree labels, on the call of a directory rooted at /, the
// digest of the tree it holds: the digest Directory.digest returns, which is
// also the content digest of a directory rooted at / that is keyed by its
// files (GetContentHashFromDirectory). Directory.digest reads it
// (TreeDigest), so it gives that digest without evaluating the directory. A
// directory without the label has it worked out from its snapshot.
//
// The label is only set where the digest is that of the tree, so a content
// digest that is not (a directory rooted below /, or one keyed by the copy
// that made it) never has it, and the label stays right when a later content
// digest replaces the one it was set with.
const ExtraDigestLabelTree = "tree"

// TreeLabels is the labels (ExtraDigestLabelTree) that go with the content
// digest GetContentHashFromDirectory gives a directory rooted at dirPath: the
// tree label for a directory rooted at /, whose content digest is the digest
// of its tree, and none for one rooted below it, whose content digest also
// holds where it is rooted and the .gitignore files above it.
func TreeLabels(dirPath string) []string {
	if path.Join("/", dirPath) != "/" {
		return nil
	}
	return []string{ExtraDigestLabelTree}
}

// TreeDigest returns the digest of the tree of dir (ExtraDigestLabelTree),
// when its call records it. It reads the call, so it doesn't evaluate dir.
func TreeDigest(dir dagql.ObjectResult[*Directory]) (digest.Digest, bool) {
	frame, err := dir.ResultCall()
	if err != nil || frame == nil {
		return "", false
	}
	return treeDigestOf(frame)
}

func treeDigestOf(frame *dagql.ResultCall) (digest.Digest, bool) {
	for i := len(frame.ExtraDigests) - 1; i >= 0; i-- {
		if extra := frame.ExtraDigests[i]; extra.Label == ExtraDigestLabelTree && extra.Digest != "" {
			return extra.Digest, true
		}
	}
	return "", false
}

// GetContentHashFromDirectory returns the content digest of the directory
// rooted at dirPath in snapshot. A Directory is rooted at its path within its
// snapshot, and that path is part of what it is: Directory.name reads it, and
// Directory.diff takes only directories rooted at /. So the content digest of
// a directory rooted anywhere but / says where its files are rooted as well as
// what they are, as a file's says its path, and filesDigest is the hash of its
// files alone. A copy that applies .gitignore rules reads those of the
// directories above its source's root, and matches each entry by its path from
// the file that has the rule, which a link on the way to the directory decides.
// So when there are .gitignore files above a directory rooted below /, its
// content digest also holds them and where the directory really is.
// A directory rooted at / is keyed by its files alone, and filesDigest is "".
func GetContentHashFromDirectory(
	ctx context.Context,
	snapshot bkcache.ImmutableRef,
	dirPath string,
) (contentDigest digest.Digest, filesDigest digest.Digest, _ error) {
	if snapshot == nil {
		return "", "", fmt.Errorf("failed to get directory snapshot: nil")
	}

	hashPath := dirPath
	if !strings.HasSuffix(hashPath, "/") {
		// omit directory name from the hash
		hashPath += "/"
	}
	filesDigest, err := getContentHashFromRef(ctx, snapshot, hashPath)
	if err != nil {
		return "", "", fmt.Errorf("failed to get content hash: %w", err)
	}
	contentDigest = filesDigest
	if root := path.Join("/", dirPath); root != "/" {
		at, rules, err := gitignoreFilesAbove(ctx, snapshot, dirPath)
		if err != nil {
			return "", "", err
		}
		keyed := []string{root, string(filesDigest)}
		if len(rules) > 0 {
			keyed = append(keyed, at)
			keyed = append(keyed, rules...)
		}
		contentDigest = hashutil.HashStrings(keyed...)
	} else {
		filesDigest = ""
	}
	dagql.TraceEGraphDebug(ctx, "directory_content_hash_from_ref", "phase", "runtime", "path", hashPath, "snapshot_ref_id", snapshot.SnapshotID(), "content_digest", contentDigest, "files_digest", filesDigest)

	return contentDigest, filesDigest, nil
}

// GetContentHashFromFilter returns the content digest of the directory that
// filtering the directory rooted at dirPath in snapshot makes, which is the
// digest GetContentHashFromDirectory gives that directory, without making it.
// It is the digest of the files filter selects, as the copy that makes them
// selects them (bkcontenthash.ChecksumFiltered). A filter that applies
// .gitignore rules reads files, and is an error.
func GetContentHashFromFilter(
	ctx context.Context,
	snapshot bkcache.ImmutableRef,
	dirPath string,
	filter CopyFilter,
) (digest.Digest, error) {
	if snapshot == nil {
		return "", fmt.Errorf("failed to get directory snapshot: nil")
	}
	if filter.Gitignore {
		return "", fmt.Errorf("failed to get the content hash of a .gitignore filter")
	}
	header, err := emptyRootHeader(ctx)
	if err != nil {
		return "", err
	}
	dgst, err := bkcontenthash.ChecksumFiltered(ctx, snapshot, dirPath, layercopy.Filter{
		Include: filter.Include,
		Exclude: filter.Exclude,
	}, header)
	if err != nil {
		return "", fmt.Errorf("failed to get content hash of a filtered directory: %w", err)
	}
	return dgst, nil
}

// emptyRoot is the digest of the header of the root of an empty directory, as
// the snapshot manager makes one, which the root of a copy into a new directory
// keeps (Directory.withDirectory). It is the same for every one.
var emptyRoot struct {
	mu   sync.Mutex
	dgst digest.Digest
}

func emptyRootHeader(ctx context.Context) (digest.Digest, error) {
	emptyRoot.mu.Lock()
	defer emptyRoot.mu.Unlock()
	if emptyRoot.dgst != "" {
		return emptyRoot.dgst, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get current query: %w", err)
	}
	ref, err := query.SnapshotManager().New(
		ctx,
		nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription("Directory.filter: an empty directory"),
	)
	if err != nil {
		return "", fmt.Errorf("snapshotmanager.New failed: %w", err)
	}
	defer ref.Release(context.WithoutCancel(ctx))
	committed, err := ref.Commit(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to commit an empty directory: %w", err)
	}
	defer committed.Release(context.WithoutCancel(ctx))
	dgst, err := bkcontenthash.RootHeaderDigest(ctx, committed)
	if err != nil {
		return "", fmt.Errorf("failed to hash the root of an empty directory: %w", err)
	}
	emptyRoot.dgst = dgst
	return dgst, nil
}

func GetContentHashFromFile(
	ctx context.Context,
	snapshot bkcache.ImmutableRef,
	filePath string,
) (digest.Digest, error) {
	if snapshot == nil {
		return "", fmt.Errorf("failed to get file snapshot: nil")
	}
	dgst, err := getContentHashFromRef(ctx, snapshot, filePath)
	if err != nil {
		return "", fmt.Errorf("failed to get content hash: %w", err)
	}

	return dgst, nil
}

// FileContentDigest is the content key of an evaluated file: its path and its
// content's hash.
func FileContentDigest(ctx context.Context, file *File) (digest.Digest, error) {
	snapshot, ok := file.Snapshot.Peek()
	if !ok {
		return "", fmt.Errorf("file snapshot not set after evaluation")
	}
	filePath, ok := file.File.Peek()
	if !ok {
		return "", fmt.Errorf("file path not set after evaluation")
	}
	dgst, err := GetContentHashFromFile(ctx, snapshot, filePath)
	if err != nil {
		return "", err
	}
	return hashutil.HashStrings(filePath, string(dgst)), nil
}

// KeyFileByContent keys file on its content, evaluating it, unless it already
// has a content key.
func KeyFileByContent(ctx context.Context, file dagql.ObjectResult[*File]) (dagql.ObjectResult[*File], error) {
	frame, err := file.ResultCall()
	if err != nil {
		return file, err
	}
	if frame.ContentDigest() != "" {
		return file, nil
	}
	// A sync can leave a result completed on another engine to its reader, so
	// bring the content here to hash it.
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return file, err
	}
	if err := cache.Evaluate(ctx, file); err != nil {
		return file, err
	}
	dgst, err := FileContentDigest(ctx, file.Self())
	if err != nil {
		return file, err
	}
	return file.WithContentDigest(ctx, dgst)
}

// KeyDirectoryByContent keys dir on its content, evaluating it. A directory
// keyed some other way, as by the arguments of the copy that made it, gets this
// key too, so equal directories are one however they were made.
func KeyDirectoryByContent(ctx context.Context, dir dagql.ObjectResult[*Directory]) (dagql.ObjectResult[*Directory], error) {
	frame, err := dir.ResultCall()
	if err != nil {
		return dir, err
	}
	// A sync can leave a result completed on another engine to its reader, so
	// bring the content here to hash it.
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return dir, err
	}
	if err := cache.Evaluate(ctx, dir); err != nil {
		return dir, err
	}
	snapshot, ok := dir.Self().Snapshot.Peek()
	if !ok {
		return dir, fmt.Errorf("directory snapshot not set after evaluation")
	}
	dirPath, ok := dir.Self().Dir.Peek()
	if !ok {
		return dir, fmt.Errorf("directory path not set after evaluation")
	}
	// The directory is a published result, which others read, so its hash of
	// its files alone is left unset.
	dgst, _, err := GetContentHashFromDirectory(ctx, snapshot, dirPath)
	if err != nil {
		return dir, err
	}
	labels := TreeLabels(dirPath)
	if frame.ContentDigest() == dgst {
		if _, ok := treeDigestOf(frame); ok || len(labels) == 0 {
			return dir, nil
		}
	}
	return dir.WithContentDigest(ctx, dgst, labels...)
}

// gitignoreFilesAbove returns where the directory at dirPath really is in
// snapshot, and the .gitignore files above it there, as each one's directory
// followed by the digest of its content. A copy that applies .gitignore rules
// reads those files as well as the ones under the directory it copies. It walks
// up from where the directory really is, so a link on the way to it can lead
// past directories that dirPath doesn't name. A file that can't be read, such
// as a directory, makes that copy fail. It is returned as unreadable, so that
// copy reports its own error and nothing else done with the directory depends
// on the file.
func gitignoreFilesAbove(ctx context.Context, snapshot bkcache.ImmutableRef, dirPath string) (at string, files []string, _ error) {
	err := MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
		resolved, err := containerdfs.RootPath(root, path.Join("/", dirPath))
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, resolved)
		if err != nil {
			return err
		}
		at = path.Join("/", filepath.ToSlash(rel))
		for dir := at; dir != "/"; {
			dir = path.Dir(dir)
			content, err := readGitignore(root, dir)
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				files = append(files, dir, "unreadable")
			default:
				// Each file is hashed alone, so that where one ends and the next
				// begins can't be told otherwise by what the files hold.
				files = append(files, dir, digest.FromBytes(content).String())
			}
		}
		return nil
	}, mountRefAsReadOnly)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read the .gitignore files above %q: %w", dirPath, err)
	}
	return at, files, nil
}

// readGitignore reads the .gitignore file of dir in the snapshot mounted at
// root, following links within it. Only a regular file is read: a directory
// fails to read, and a FIFO blocks the read for good.
func readGitignore(root, dir string) ([]byte, error) {
	resolved, err := containerdfs.RootPath(root, path.Join(dir, ".gitignore"))
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path.Join(dir, ".gitignore"))
	}
	return os.ReadFile(resolved)
}

// GetContentHashFromCopySources returns the content hash of what an unfiltered
// Dockerfile COPY of srcPath out of srcDir in snapshot copies: each path that
// srcPath resolves to, resolving wildcards as the copy does, hashed whole
// together with that path. A path that doesn't exist is hashed as missing,
// for the copy to report when it runs.
func GetContentHashFromCopySources(
	ctx context.Context,
	snapshot bkcache.ImmutableRef,
	srcDir string,
	srcPath string,
) (digest.Digest, error) {
	if snapshot == nil {
		return "", fmt.Errorf("failed to get copy source snapshot: nil")
	}
	paths := []string{srcDir}
	missing := map[string]bool{}
	err := MountRef(ctx, snapshot, func(root string, _ *mount.Mount) error {
		if srcPath != "" {
			srcPathWithDir := srcPath
			if srcDir != "" && srcDir != "/" {
				srcPathWithDir = srcDir + "/" + srcPathWithDir
			}
			var err error
			paths, err = layercopy.ResolveWildcards(root, srcPathWithDir, true)
			if err != nil {
				return err
			}
		}
		for _, p := range paths {
			resolved, err := containerdfs.RootPath(root, p)
			if err != nil {
				return err
			}
			if _, err := os.Stat(resolved); errors.Is(err, os.ErrNotExist) {
				missing[p] = true
			}
		}
		return nil
	}, mountRefAsReadOnly)
	if err != nil {
		return "", fmt.Errorf("failed to resolve copy source paths: %w", err)
	}
	parts := make([]string, 0, 2*len(paths))
	for _, p := range paths {
		if missing[p] {
			parts = append(parts, p, "missing")
			continue
		}
		dgst, err := getContentHashFromRef(ctx, snapshot, path.Join("/", p))
		if err != nil {
			return "", fmt.Errorf("failed to get content hash of %q: %w", p, err)
		}
		parts = append(parts, p, string(dgst))
	}
	return hashutil.HashStrings(parts...), nil
}

func getContentHashFromRef(ctx context.Context, ref bkcache.ImmutableRef, subdir string) (digest.Digest, error) {
	if ref == nil {
		return "", fmt.Errorf("cannot get content hash from nil ref")
	}
	if subdir == "" {
		subdir = "/"
	}
	key := ref.SnapshotID() + "/" + strings.TrimPrefix(subdir, "/")
	dgst, _, err := checksumG.Do(ctx, key, func(ctx context.Context) (_ digest.Digest, rerr error) {
		mdRef, ok := any(ref).(bkcache.RefMetadata)
		if !ok {
			return "", fmt.Errorf("content hash metadata: unexpected ref type %T", ref)
		}
		md := bkcontenthash.CacheRefMetadata{RefMetadata: mdRef}

		if subdir == "/" {
			// content hashes for the root of dirs are saved in the metadata of the ref (both below
			// and in the local source implementation); check if we have it already
			dgst, ok := md.GetContentHashKey()
			if ok {
				bklog.G(ctx).Debugf("GetContentHashKey reusing snapshot %s with digest %s", ref.SnapshotID(), dgst)
				return dgst, nil
			}
		}

		ctx, span := Tracer(ctx).Start(ctx,
			fmt.Sprintf("checksum def: %s", key),
			telemetry.Internal(),
		)
		defer telemetry.EndWithCause(span, &rerr)

		dgst, err := bkcontenthash.Checksum(ctx, ref, subdir, bkcontenthash.ChecksumOpts{
			FollowLinks: true,
		})
		if err != nil {
			return "", fmt.Errorf("failed to checksum ref at subdir %s: %w", subdir, err)
		}

		if subdir == "/" {
			// Save the content hash in the metadata of the ref if it's for the root of the dir
			// We could probably save it for other subdirs with some shenanigans on the stored metadata,
			// but bkcontenthash.Checksum does caching of already calculated path hashes, so we can avoid
			// that for now without sacrificing much performance.
			if err := md.SetContentHashKey(dgst); err != nil {
				return "", fmt.Errorf("failed to set content hash key: %w", err)
			}
		}

		bklog.G(ctx).Debugf("GetContentHashKey setting snapshot %s with digest %s", ref.SnapshotID(), dgst)

		return dgst, nil
	})

	return dgst, err
}
