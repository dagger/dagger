package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1" //nolint:gosec // Git object format, not a security primitive
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ctdleases "github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/mount"
	workspacepkg "github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/wcprof"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// A sparse tree's snapshot holds its files under gitSparseTreeDir. The lists of
// everything in the commit's tree are the snapshot of another directory, small
// compared with the files, so that reading them takes none of the files'
// content.
const (
	gitSparseTreeDir      = "tree"
	gitSparseManifestFile = "manifest"
	// gitSparseObjectsFile lists each path's mode and object ID, so a read can
	// be identified by the objects it selects without asking Git.
	gitSparseObjectsFile = "objects"
)

// How the manifest marks each path of the commit's tree that isn't a directory.
const (
	gitSparseEntryFile    = 'f' // a file in the sparse tree
	gitSparseEntrySymlink = 'l' // a symlink in the sparse tree
	gitSparseEntryAbsent  = 'a' // a file or symlink only the full tree has
	gitSparseEntryGitlink = 'g' // a submodule: the full tree serves every read
)

const (
	gitModeFile       = "100644"
	gitModeExecutable = "100755"
	gitModeSymlink    = "120000"
	gitModeGitlink    = "160000"
	// gitModeDir is a directory in a tree object. It is what the object
	// holds, without the leading zero git ls-tree shows.
	gitModeDir = "40000"
)

const gitignoreFile = ".gitignore"

// GitFilesLoader reads files of a repository by object ID, each as "mode oid
// path", and gives the reader of what it read. The files come from the
// repository's cached reads of those objects, not from the mirror, so the
// same objects are read once by every engine that holds the record, and the
// loader doesn't hold the mirror.
type GitFilesLoader func(ctx context.Context, files []string) (GitFileReader, error)

// GitFileReader returns the contents of one of the files a GitFilesLoader
// loaded, by its path.
type GitFileReader func(ctx context.Context, path string) ([]byte, error)

// ErrGitTreeEntryHasNoContents is the error of reading a symlink or a submodule
// of a GitTreeFiles: a file's contents are what a loaded file gives, which a
// symlink's target and a submodule's commit are not.
var ErrGitTreeEntryHasNoContents = errors.New("has no contents to read")

// GitTreeFiles is a commit's tree: every path and object ID is known from its
// listing, and file contents are loaded by object ID when asked for (Fetch),
// from the repository's cached reads of those objects (GitFilesLoader), so a
// tree holds no mirror and reads nothing from one.
type GitTreeFiles struct {
	// Tree is the commit's paths.
	Tree *layercopy.PathTree

	entries map[string]gitTreeEntry

	load    GitFilesLoader
	readers map[string]GitFileReader
}

type gitTreeEntry struct {
	mode string
	oid  string
}

// LoadGitTreeFiles lists the tree of a commit in the repository git reads, and
// nothing of its files: they are loaded by load, when asked for (Fetch), and
// never from that repository, so the list is the only read it makes of it.
func LoadGitTreeFiles(ctx context.Context, git *gitutil.GitCLI, sha string, load GitFilesLoader) (*GitTreeFiles, error) {
	listing, err := ProfStepValue(ctx, "git.sparse.lstree", "", func(ctx context.Context, op *wcprof.Op) ([]byte, error) {
		listing, err := listTreeFiles(ctx, git, sha)
		op.SetBytes(int64(len(listing)))
		return listing, err
	})
	if err != nil {
		return nil, fmt.Errorf("list tree: %w", err)
	}
	return ProfStepValue(ctx, "git.sparse.lstree.parse", "", func(ctx context.Context, op *wcprof.Op) (*GitTreeFiles, error) {
		files := &GitTreeFiles{entries: map[string]gitTreeEntry{}, load: load}
		var paths []string
		for line := range bytes.SplitSeq(listing, []byte{0}) {
			if len(line) == 0 {
				continue
			}
			meta, name, ok := bytes.Cut(line, []byte{'\t'})
			fields := bytes.Fields(meta)
			if !ok || len(fields) != 3 {
				return nil, fmt.Errorf("list tree: unexpected entry %q", line)
			}
			p := string(name)
			files.entries[p] = gitTreeEntry{mode: string(fields[0]), oid: string(fields[2])}
			paths = append(paths, p)
		}
		files.Tree = layercopy.NewPathTree(paths)
		SetProfIdentf(op, "entries=%d", len(paths))
		return files, nil
	})
}

// listTreeFiles returns the listing of every file of the commit sha, as `git
// ls-tree -r -z --full-tree` prints it. For a large tree that is megabytes, so
// git writes it to a file in the engine's temp dir, which is removed when the
// listing is read, rather than into a pipe that Go empties 64 KB at a time.
func listTreeFiles(ctx context.Context, git *gitutil.GitCLI, sha string) (_ []byte, rerr error) {
	out, err := os.CreateTemp("", "dagger-ls-tree-")
	if err != nil {
		return nil, err
	}
	defer func() {
		rerr = errors.Join(rerr, out.Close(), os.Remove(out.Name()))
	}()
	if err := git.RunToFile(ctx, out, "ls-tree", "-r", "-z", "--full-tree", sha); err != nil {
		return nil, err
	}
	return os.ReadFile(out.Name())
}

// submodulesManifest is the manifest of a commit that has submodules: it marks
// only them, and the sparse tree holds nothing. A filter can select files
// inside a submodule, which the tree's paths don't list, so no read can tell
// what it selects, and the full checkout, which fills them, serves them all.
func (files *GitTreeFiles) submodulesManifest() []byte {
	var manifest bytes.Buffer
	for _, p := range slices.Sorted(maps.Keys(files.entries)) {
		if files.entries[p].mode == gitModeGitlink {
			manifest.WriteByte(gitSparseEntryGitlink)
			manifest.WriteString(p)
			manifest.WriteByte(0)
		}
	}
	return manifest.Bytes()
}

func (files *GitTreeFiles) hasSubmodules() bool {
	for _, entry := range files.entries {
		if entry.mode == gitModeGitlink {
			return true
		}
	}
	return false
}

// objectList returns "mode oid path\0" for every path of the tree that isn't
// a directory, in path order, as the manifest is written: two runs of one
// commit write the same list.
func (files *GitTreeFiles) objectList() []byte {
	var list bytes.Buffer
	for _, p := range slices.Sorted(maps.Keys(files.entries)) {
		entry := files.entries[p]
		list.WriteString(entry.mode + " " + entry.oid + " " + p)
		list.WriteByte(0)
	}
	return list.Bytes()
}

// checkoutObjects names each file and symlink of the tree by its path in a
// sparse snapshot, below gitSparseTreeDir, with its object ID, for the times of
// what is written (normalizeGitCheckoutTimes). It lists the whole tree: a path
// that was not written is not there to stamp.
func (files *GitTreeFiles) checkoutObjects() gitCheckoutObjects {
	objects := make(gitCheckoutObjects, len(files.entries))
	for p, entry := range files.entries {
		if entry.mode != gitModeGitlink {
			objects[path.Join(gitSparseTreeDir, p)] = entry.oid
		}
	}
	return objects
}

// Has reports whether p is in the tree and isn't a directory.
func (files *GitTreeFiles) Has(p string) bool {
	_, ok := files.entries[p]
	return ok
}

// Named returns every path of the tree with one of these base names.
func (files *GitTreeFiles) Named(names ...string) []string {
	var paths []string
	for p := range files.entries {
		if slices.Contains(names, path.Base(p)) {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths
}

// Fetch loads the contents of paths, the ones not loaded before, in one read
// by object ID. The list it sends depends only on the objects and their paths,
// in the order of a read of the same files (GitSparseReadFiles), so a commit
// that changes none of them sends the same list as the commit before it. A path
// the tree doesn't have needs nothing. A symlink's contents are its target,
// which a loaded file can't give, so it has none to load.
//
// It holds only the files asked for, never an attribute file, so none is
// converted as a checkout converts it: Read gives the bytes of the object.
func (files *GitTreeFiles) Fetch(ctx context.Context, paths []string) error {
	var list, loading []string
	for _, p := range paths {
		entry, ok := files.entries[p]
		if !ok || entry.mode == gitModeGitlink || entry.mode == gitModeSymlink {
			continue
		}
		if _, loaded := files.readers[p]; loaded {
			continue
		}
		list = append(list, entry.mode+" "+entry.oid+" "+p)
		loading = append(loading, p)
	}
	if len(list) == 0 {
		return nil
	}
	slices.Sort(list)
	list = slices.Compact(list)
	read, err := ProfStepValue(ctx, "git.sparse.plan.load", "", func(ctx context.Context, op *wcprof.Op) (GitFileReader, error) {
		SetProfIdentf(op, "files=%d", len(list))
		return files.load(ctx, list)
	})
	if err != nil {
		return fmt.Errorf("load file contents: %w", err)
	}
	if files.readers == nil {
		files.readers = map[string]GitFileReader{}
	}
	for _, p := range loading {
		files.readers[p] = read
	}
	return nil
}

// Read returns a file's contents as Git stores them, after Fetch. It fails with
// os.ErrNotExist for a path the tree doesn't have, and with
// ErrGitTreeEntryHasNoContents for a symlink or a submodule, which Fetch skips.
// Any other error is a failure to load or read the file.
func (files *GitTreeFiles) Read(ctx context.Context, p string) ([]byte, error) {
	entry, ok := files.entries[p]
	if !ok {
		return nil, fmt.Errorf("read %q: %w", p, os.ErrNotExist)
	}
	if entry.mode == gitModeGitlink || entry.mode == gitModeSymlink {
		return nil, fmt.Errorf("read %q: %w", p, ErrGitTreeEntryHasNoContents)
	}
	read, ok := files.readers[p]
	if !ok {
		return nil, fmt.Errorf("read %q: its contents weren't loaded", p)
	}
	return ProfStepValue(ctx, "git.sparse.plan.read", p, func(ctx context.Context, op *wcprof.Op) ([]byte, error) {
		data, err := read(ctx, p)
		op.SetBytes(int64(len(data)))
		return data, err
	})
}

// sparseManifest marks each path of the commit's tree that isn't a directory:
// as one the sparse tree holds when the plan picks it, or it is a symlink, or an
// attribute or ignore file (Git reads attributes from the index, so they apply
// as in a checkout, and a copy with a gitignore filter reads ignore files from
// the tree), and as one only the full tree has otherwise. Two runs of one commit
// write the same manifest.
func (files *GitTreeFiles) sparseManifest(paths []string) []byte {
	wanted := map[string]struct{}{}
	for _, p := range paths {
		wanted[p] = struct{}{}
	}
	for p, entry := range files.entries {
		if entry.mode == gitModeSymlink || path.Base(p) == ".gitattributes" || path.Base(p) == gitignoreFile {
			wanted[p] = struct{}{}
		}
	}
	var manifest bytes.Buffer
	for _, p := range slices.Sorted(maps.Keys(files.entries)) {
		_, isWanted := wanted[p]
		var mark byte
		switch {
		case !isWanted:
			mark = gitSparseEntryAbsent
		case files.entries[p].mode == gitModeSymlink:
			mark = gitSparseEntrySymlink
		default:
			mark = gitSparseEntryFile
		}
		manifest.WriteByte(mark)
		manifest.WriteString(p)
		manifest.WriteByte(0)
	}
	return manifest.Bytes()
}

// heldEntries lists the files and symlinks a manifest marks as held, each
// "mode oid path" and in the order of a read of the same files
// (GitSparseReadFiles), so the commits that change none of them list the same.
func (files *GitTreeFiles) heldEntries(marks map[string]byte) []string {
	held := make([]string, 0, len(marks))
	for p, mark := range marks {
		if (mark == gitSparseEntryFile || mark == gitSparseEntrySymlink) && files.Has(p) {
			entry := files.entries[p]
			held = append(held, entry.mode+" "+entry.oid+" "+p)
		}
	}
	slices.Sort(held)
	return held
}

// GitSparseFilesMount loads the files, each "mode oid path", from the cached
// read of those objects (__sparseFiles) and calls use with the directory that
// holds them, which is valid until use returns. An engine that holds the
// record of the read has the files without the mirror.
type GitSparseFilesMount func(ctx context.Context, files []string, use func(dir string) error) error

// writeSparseTree writes the held files, each "mode oid path", under the tree
// directory of the snapshot at dest, as a checkout of the commit writes them,
// with Git applying the tree's attributes, along with the tree's symlinks. It
// copies them from the files the read of the same list holds (loadFiles), as the
// read wrote them from the objects, and takes nothing from the mirror, so a
// commit that changes none of them has the same read as the commit before it.
// With the directories writeSparseDirs adds, a path's parents and any symlink
// resolve as they do in a full checkout, and the only difference is which files
// are there.
//
// The list is the one the read would write, so the attributes of the files it
// holds apply as a checkout of them applies, whichever way the tree comes by
// them: the read's index is made of exactly these entries.
func (files *GitTreeFiles) writeSparseTree(ctx context.Context, dest layercopy.Mount, held []string, loadFiles GitSparseFilesMount) error {
	treeDir := filepath.Join(dest.Root, gitSparseTreeDir)
	rootInfo, err := os.Stat(dest.Root)
	if err != nil {
		return err
	}
	if err := os.Mkdir(treeDir, rootInfo.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chmod(treeDir, rootInfo.Mode().Perm()); err != nil {
		return err
	}
	if len(held) == 0 {
		return nil
	}
	return loadFiles(ctx, held, func(dir string) error {
		return ProfStep(ctx, "git.sparse.tree.copy", "", func(ctx context.Context, op *wcprof.Op) error {
			SetProfIdentf(op, "held=%d", len(held))
			copier, err := layercopy.NewCopier(dest)
			if err != nil {
				return err
			}
			err = copier.Copy(ctx, layercopy.Mount{Root: dir}, "/", "/"+gitSparseTreeDir, layercopy.CopyOptions{
				CopyDirContents: true,
				ReplaceExisting: true,
			})
			if err := errors.Join(err, copier.Close()); err != nil {
				return fmt.Errorf("copy files: %w", err)
			}
			return nil
		})
	})
}

// gitSparseDirs returns every directory of a tree with these paths (slash
// separated, relative to its root), each once and every directory after its
// parent, so making them in order needs no directory made twice and none made
// with its parents.
func gitSparseDirs(paths []string) []string {
	dirs := map[string]struct{}{}
	for _, p := range paths {
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			if _, seen := dirs[d]; seen {
				break
			}
			dirs[d] = struct{}{}
		}
	}
	// A directory sorts after its parent, which is a prefix of it.
	return slices.Sorted(maps.Keys(dirs))
}

// writeSparseDirs makes every directory of the commit's tree in a sparse tree
// writeSparseTree wrote: the copy has made those of the files it wrote, and
// this makes the rest. It reads nothing of the mirror, only the commit's
// listing.
func (files *GitTreeFiles) writeSparseDirs(snapshotRoot string) error {
	dest := filepath.Join(snapshotRoot, gitSparseTreeDir)
	for _, d := range gitSparseDirs(slices.Collect(maps.Keys(files.entries))) {
		if err := os.Mkdir(filepath.Join(dest, filepath.FromSlash(d)), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// SparseWorkspaceLists gives the caller a snapshot holding the lists of this
// commit's tree: the manifest, which marks every path of the tree that isn't a
// directory as one the sparse tree holds or one only the full tree has, with the
// files plan picks among the held ones, and the objects, each path's mode and
// object ID. It holds the blobless mirror only to list the tree. plan reads
// files by load, which fetches only what it reads, and takes the mirror itself
// when it has to. The lists are small, and are all a read needs to be identified
// by the files it selects.
//
// Sessions that ask for the same lists at the same moment share one build, as
// they do for the tree (SparseTree): key identifies it, and must differ from the
// key of the tree's build.
//
// The lists have no content digest. A commit with submodules has a manifest
// that marks only them and no objects, and its sparse tree holds nothing.
func (ref *RemoteGitRef) SparseWorkspaceLists(
	ctx context.Context,
	dag *dagql.Server,
	key string,
	load GitFilesLoader,
	plan func(context.Context, *GitTreeFiles) ([]string, error),
) (*Directory, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	// Selected by every caller, not only the one that builds, so that each
	// session holds the mirror its joined build reads from.
	repo, err := ref.repo.withBloblessMirror(ctx, dag)
	if err != nil {
		return nil, err
	}
	services, err := repo.servicesKey(ctx)
	if err != nil {
		return nil, err
	}
	return shareGitSparseBuild(ctx, query, "lists", key+services, "/", func(ctx context.Context) (bkcache.ImmutableRef, error) {
		return ref.buildSparseWorkspaceLists(ctx, repo, load, plan)
	})
}

// buildSparseWorkspaceLists writes the lists of this commit's tree into a new
// snapshot (SparseWorkspaceLists).
//
// Only the listing of the tree is read under the mirror's lock, from the commit
// fetched there. plan then reads the files the listing names by their object
// IDs, which no later change to the mirror can alter, and the loads that do it
// take the lock themselves, so the lists describe the commit's tree as the
// listing read it, and plan never holds the lock while it asks for them.
func (ref *RemoteGitRef) buildSparseWorkspaceLists(
	ctx context.Context,
	repo *RemoteGitRepository,
	load GitFilesLoader,
	plan func(context.Context, *GitTreeFiles) ([]string, error),
) (_ bkcache.ImmutableRef, rerr error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	listsRef, err := ProfStepValue(ctx, "git.sparse.snapshot.new", "", func(ctx context.Context, _ *wcprof.Op) (bkcache.MutableRef, error) {
		return query.SnapshotManager().New(ctx, nil,
			bkcache.WithRecordType(bkclient.UsageRecordTypeGitCheckout),
			bkcache.WithDescription(fmt.Sprintf("git sparse workspace lists for %s (%s %s)", repo.URL.Remote(), ref.Name, ref.SHA)))
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil && listsRef != nil {
			listsRef.Release(context.WithoutCancel(ctx))
		}
	}()
	err = ProfStep(ctx, "git.sparse.snapshot.mount", "", func(ctx context.Context, _ *wcprof.Op) error {
		return MountRef(ctx, listsRef, func(root string, _ *mount.Mount) error {
			var files *GitTreeFiles
			err := repo.mount(ctx, 1, false, []GitRefBackend{ref}, func(ctx context.Context, git *gitutil.GitCLI) error {
				var err error
				files, err = LoadGitTreeFiles(ctx, git, ref.SHA, load)
				return err
			})
			if err != nil {
				return err
			}
			// The mirror is released: the files are loaded from here on.
			var manifest, objects []byte
			listsObjects := !files.hasSubmodules()
			if listsObjects {
				paths, err := ProfStepValue(ctx, "git.sparse.plan", "", func(ctx context.Context, _ *wcprof.Op) ([]string, error) {
					return plan(ctx, files)
				})
				if err != nil {
					return err
				}
				manifest, objects = files.sparseManifest(paths), files.objectList()
			} else {
				manifest = files.submodulesManifest()
			}
			err = ProfStep(ctx, "git.sparse.lists.write", "", func(ctx context.Context, op *wcprof.Op) error {
				op.SetBytes(int64(len(manifest) + len(objects)))
				if listsObjects {
					if err := os.WriteFile(filepath.Join(root, gitSparseObjectsFile), objects, 0o600); err != nil {
						return err
					}
				}
				return os.WriteFile(filepath.Join(root, gitSparseManifestFile), manifest, 0o600)
			})
			if err != nil {
				return err
			}
			// The lists are files of no checkout: they have the fixed time.
			return ProfStep(ctx, "git.sparse.lists.times", "", func(ctx context.Context, _ *wcprof.Op) error {
				return normalizeGitCheckoutTimes(ctx, root, "", nil)
			})
		})
	})
	if err != nil {
		return nil, fmt.Errorf("sparse workspace lists of %s in %s: %w", ref.Name, repo.URL.Remote(), err)
	}
	snap, err := ProfStepValue(ctx, "git.sparse.snapshot.commit", "", func(ctx context.Context, _ *wcprof.Op) (bkcache.ImmutableRef, error) {
		return listsRef.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	listsRef = nil
	return snap, nil
}

// SparseTree gives the caller a snapshot holding the files that the lists mark as
// held from this commit's tree. The lists say which they are, and the objects
// list gives each one's object ID, so the tree is the read of those objects
// (loadFiles), which any commit that changes none of them makes as well, and reads
// nothing of the commit's tree from the mirror.
//
// Sessions that ask for the same tree at the same moment share one build, which
// key identifies. Each build copies the files out of the read's snapshot, so
// builds made one after another by every session would copy them once for each.
//
// The key holds no session, unlike the cached listing of a remote
// (remoteCacheKey), whose answer moves with the remote's refs and the caller's
// credentials, so each session asks again. A commit fixes what its sparse tree
// holds, and the dagql cache already gives a later session the finished call of
// the same digest. This extends that sharing to a build still running.
//
// key must name everything the tree depends on. The ref's content digest does
// (gitRefResult), except for the services the repository is reached through,
// which SparseTree adds itself: the digest holds the repository, the handles of
// its credentials and the commit. The workspace directory comes with it, and
// the lists are a function of both. A session with that key has the ref the call
// is on, which it can't make without holding the credentials' session resources,
// so it gets nothing the cache's finished result would not give it
// (sessionSatisfiesResourceRequirementsLocked).
//
// The result has no content digest, since it holds only part of the commit's
// files: what a view into it holds, and what a symlink in it leads to, isn't
// what the same view into the full tree does. Only what's copied out of it,
// which holds its whole selection, is identified by content.
func (ref *RemoteGitRef) SparseTree(
	ctx context.Context,
	key string,
	lists dagql.ObjectResult[*Directory],
	loadFiles GitSparseFilesMount,
) (*Directory, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	// Every session reads and parses the lists itself, whether or not it then
	// builds the tree.
	var manifest *gitSparseManifest
	var objects *gitSparseObjects
	err = ProfStep(ctx, "git.sparse.tree.parse", "", func(ctx context.Context, op *wcprof.Op) error {
		manifestData, err := readGitSparseList(ctx, lists, gitSparseListManifest)
		if err != nil {
			return err
		}
		manifest = parseGitSparseManifest(manifestData)
		SetProfIdentf(op, "entries=%d", len(manifest.entries))
		if !manifest.submodules {
			objectsData, err := readGitSparseList(ctx, lists, gitSparseListObjects)
			if err != nil {
				return err
			}
			if objectsData == nil {
				return errors.New("sparse tree: the lists hold no objects")
			}
			objects = parseGitSparseObjects(objectsData)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	services, err := ref.repo.servicesKey(ctx)
	if err != nil {
		return nil, err
	}
	return shareGitSparseTree(ctx, query, key+services, func(ctx context.Context) (bkcache.ImmutableRef, error) {
		return ref.buildSparseTree(ctx, manifest, objects, loadFiles)
	})
}

// servicesKey identifies the services the repository's remote is reached
// through, which its ref's content digest leaves out: the same URL and commit
// reached through two services are two remotes. It is empty for a repository
// reached directly.
//
// A service is identified by its recipe, not its content digest. Two services
// built from the same content can depend on different session resources, such
// as the credentials of the directory they mount, and a finished result of the
// ref checks those on every session that reads it. The recipe keeps what the
// service depends on, as gitRepositoryWithoutHead does for the repository's
// service. The cost is that a service whose recipe differs in every session,
// such as one holding a secret, shares no build.
func (repo *RemoteGitRepository) servicesKey(ctx context.Context) (string, error) {
	if len(repo.Services) == 0 {
		return "", nil
	}
	inputs := []string{"services"}
	for _, binding := range repo.Services {
		dgst, err := binding.Service.RecipeDigest(ctx)
		if err != nil {
			return "", fmt.Errorf("service %q recipe: %w", binding.Hostname, err)
		}
		inputs = append(inputs, binding.Hostname, dgst.String())
	}
	return " " + hashutil.HashStrings(inputs...).String(), nil
}

// maxGitSparseTreeTakeovers bounds how many times one call takes a build over
// from a removed session's.
const maxGitSparseTreeTakeovers = 3

// shareGitSparseTree gives the caller a directory of its own over the snapshot
// that build makes for key, which every session asking for key at the same
// moment shares: one session builds, with the others waiting on it.
//
// The build runs detached from the session that started it, with that
// session's Query and credentials, so its spans appear in that session's trace
// only. It goes on while any session waits for it, whichever sessions leave,
// and a failure reaches every session that waited for it. Each session that
// takes part owns the build until it is released, and the build's snapshot is
// released with the last of them, so a session ending releases nothing another
// still reads. The directory each caller gets holds a reference of its own,
// since releasing a result's directory releases its snapshot.
func shareGitSparseTree(
	ctx context.Context,
	query *Query,
	key string,
	build func(context.Context) (bkcache.ImmutableRef, error),
) (*Directory, error) {
	return shareGitSparseBuild(ctx, query, "tree", key, "/"+gitSparseTreeDir, build)
}

// shareGitSparseBuild is shareGitSparseTree for a snapshot whose directory is
// at dirPath of it: the tree's is under tree/, and the lists' is its root. kind
// names what it builds in the profile, "tree" or "lists".
func shareGitSparseBuild(
	ctx context.Context,
	query *Query,
	kind string,
	key string,
	dirPath string,
	build func(context.Context) (bkcache.ImmutableRef, error),
) (*Directory, error) {
	shared, err := joinGitSparseTreeBuild(ctx, query, kind, key, build)
	if err != nil {
		return nil, err
	}
	snap, err := query.SnapshotManager().GetBySnapshotID(ctx, shared.snapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
	if err != nil {
		return nil, fmt.Errorf("open sparse tree snapshot: %w", err)
	}
	dir := &Directory{
		Platform: query.Platform(),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath(dirPath)
	dir.SetSnapshot(snap)
	return dir, nil
}

// joinGitSparseTreeBuild returns the build for key that the caller's session
// owns from now on, starting it with build if no session is running it.
//
// A build whose session was removed fails when it next reaches for what the
// session held, such as its credentials. A caller still waiting then runs the
// build again with its own session: the first to do so starts it, and the
// others join. The cache keeps a failed build for the sessions waiting on it,
// so each run is a build of its own, under a key of its own, which only the
// sessions taking over share.
//
// The profile records each caller's part as a git.sparse.build.<kind> op: it
// ended executed when this caller's session ran the build, joined when it
// waited for a build another session was running, and hit when the build had
// finished. The caller whose session runs a build again after taking it over
// records a "takeover" fact on its op, and no other does. The wait the caller's
// op records targets the build's own op (git.sparse.run.<kind>), which is where
// the build's time is.
func joinGitSparseTreeBuild(
	ctx context.Context,
	query *Query,
	kind string,
	key string,
	build func(context.Context) (bkcache.ImmutableRef, error),
) (_ *gitSparseTreeBuild, rerr error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	// The build runs under the context of the call that starts it, so the
	// build's ops are children of the op that started it.
	ctx, buildOp := wcprof.BeginOp(ctx, wcprof.OpKindIO, "git.sparse.build."+kind, wcprof.OpOpts{
		Ident:    profSparseBuildIdent(ctx, key),
		WorkType: wcprof.WorkTypeEngine,
	})
	outcome := wcprof.OutcomeNone
	defer func() {
		if rerr != nil {
			outcome = ProfStepOutcome(rerr)
		}
		buildOp.End(outcome)
	}()
	for takeovers := 0; ; takeovers++ {
		callKey := "git sparse tree build " + key
		if takeovers > 0 {
			callKey += " takeover " + strconv.Itoa(takeovers)
		}
		// A wait ends once the caller knows whether it ran the build or joined it
		// (the reason differs), and only then which build it waited for.
		ranWait := wcprof.BeginWait(ctx, 0, wcprof.WaitReasonCallExec)
		joinedWait := wcprof.BeginWait(ctx, 0, wcprof.WaitReasonSingleflight)
		var ran atomic.Bool
		res, err := cache.GetOrInitArbitrary(ctx, metadata.SessionID, callKey, func(ctx context.Context) (any, error) {
			ran.Store(true)
			if takeovers > 0 {
				// Of the waiters that take a build over, only the one that
				// runs it again is recorded as having done so: the others
				// join its run.
				wcprof.Fact(ctx, buildOp.ID(), "takeover", 0)
			}
			return startGitSparseTreeBuild(ctx, query, kind, build)
		})
		wait := joinedWait
		outcome = wcprof.OutcomeJoined
		switch {
		case ran.Load():
			wait, outcome = ranWait, wcprof.OutcomeExecuted
		case err == nil && res.HitCache():
			outcome = wcprof.OutcomeHit
		}
		var removed *gitSparseProducerRemovedError
		if errors.As(err, &removed) && ctx.Err() == nil {
			wait.End()
			if takeovers == maxGitSparseTreeTakeovers {
				return nil, fmt.Errorf("sparse tree build takeover budget exhausted after %d takeovers from removed sessions: %w", maxGitSparseTreeTakeovers, removed.err)
			}
			continue
		}
		if err != nil {
			wait.End()
			return nil, err
		}
		shared, ok := res.Value().(*gitSparseTreeBuild)
		if !ok {
			wait.End()
			return nil, fmt.Errorf("sparse tree build: unexpected %T", res.Value())
		}
		wait.SetTarget(shared.profOpID)
		wait.End()
		return shared, nil
	}
}

// gitSparseTreeBuild is the snapshot of a sparse tree that the sessions asking
// for it share, held by the dagql cache's entry for the build.
type gitSparseTreeBuild struct {
	snapshot bkcache.ImmutableRef
	// releaseLease ends the snapshot lease the build ran under, which holds
	// the snapshot until its last owner releases it.
	releaseLease func(context.Context) error
	// profOpID is the build's wcprof op, which the sessions that waited for the
	// build name as what they waited for; 0 when it wasn't recorded.
	profOpID uint64
}

var _ dagql.OnReleaser = (*gitSparseTreeBuild)(nil)

func (build *gitSparseTreeBuild) OnRelease(ctx context.Context) error {
	err := build.snapshot.Release(ctx)
	return errors.Join(err, build.releaseLease(ctx))
}

// gitSparseProducerRemovedError marks a build that failed after the session
// running it was removed, which its waiters take over.
type gitSparseProducerRemovedError struct {
	err error
}

func (e *gitSparseProducerRemovedError) Error() string { return e.err.Error() }
func (e *gitSparseProducerRemovedError) Unwrap() error { return e.err }

// startGitSparseTreeBuild runs build under a snapshot lease of its own, which
// the result holds until it's released.
//
// The context it's given carries the operation lease of the call that started
// the build: the shared work is detached from that call's cancellation, but not
// from its lease. That lease ends with the call, whichever of the waiting
// sessions' calls is still running, so a snapshot made under it would be
// deleted from under them, or could no longer be committed.
func startGitSparseTreeBuild(
	ctx context.Context,
	query *Query,
	kind string,
	build func(context.Context) (bkcache.ImmutableRef, error),
) (_ *gitSparseTreeBuild, rerr error) {
	// The one run of the build, whichever sessions wait for it (git.sparse.run.<kind>).
	ctx, runOp := wcprof.BeginOp(ctx, wcprof.OpKindIO, "git.sparse.run."+kind, wcprof.OpOpts{WorkType: wcprof.WorkTypeEngine})
	defer func() { runOp.End(ProfStepOutcome(rerr)) }()
	defer func() {
		if rerr == nil {
			return
		}
		// Session removal closes its scope before it tears down anything the
		// work reads, so a failure after that may be any error the teardown
		// causes. A failure before it is the build's own, which every waiter
		// shares.
		if scope, ok := engine.ClientScopeFromContext(ctx); ok && scope.Lease().SessionClosed() {
			rerr = &gitSparseProducerRemovedError{err: rerr}
		}
	}()
	withoutLease := ctx
	if leaseID, ok := ctdleases.FromContext(ctx); ok && leaseID != "" {
		withoutLease = ctdleases.WithLease(ctx, "")
	}
	leaseCtx, releaseLease, err := bkcache.WithLazyLease(bkcache.WithoutLazyLease(withoutLease), query.LeaseManager(), bkcache.MakeTemporary)
	if err != nil {
		return nil, fmt.Errorf("sparse tree snapshot lease: %w", err)
	}
	snapshot, err := build(leaseCtx)
	if err != nil {
		if releaseErr := releaseLease(context.WithoutCancel(ctx)); releaseErr != nil {
			slog.WarnContext(ctx, "release the snapshot lease of a failed sparse tree build", "error", releaseErr)
		}
		return nil, err
	}
	return &gitSparseTreeBuild{snapshot: snapshot, releaseLease: releaseLease, profOpID: runOp.ID()}, nil
}

// buildSparseTree writes the files the manifest marks as held from this
// commit's tree into a new snapshot, from the read of those objects (loadFiles),
// which fetches only them, and holds the mirror for the time of that read
// alone. objects is nil for a commit with submodules.
func (ref *RemoteGitRef) buildSparseTree(
	ctx context.Context,
	manifest *gitSparseManifest,
	objects *gitSparseObjects,
	loadFiles GitSparseFilesMount,
) (_ bkcache.ImmutableRef, rerr error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	checkoutRef, err := ProfStepValue(ctx, "git.sparse.snapshot.new", "", func(ctx context.Context, _ *wcprof.Op) (bkcache.MutableRef, error) {
		return query.SnapshotManager().New(ctx, nil,
			bkcache.WithRecordType(bkclient.UsageRecordTypeGitCheckout),
			bkcache.WithDescription(fmt.Sprintf("git sparse checkout for %s (%s %s)", ref.repo.URL.Remote(), ref.Name, ref.SHA)))
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil && checkoutRef != nil {
			checkoutRef.Release(context.WithoutCancel(ctx))
		}
	}()
	err = ProfStep(ctx, "git.sparse.snapshot.mount", "", func(ctx context.Context, _ *wcprof.Op) error {
		return MountRef(ctx, checkoutRef, func(root string, mnt *mount.Mount) error {
			// What a path of the snapshot is timed by is decided once, whichever
			// way the tree is written (core/git_checkout_times.go): by its object
			// ID, or the fixed time where it has none.
			var timed gitCheckoutObjects
			if manifest.submodules {
				// The tree of a commit with submodules holds nothing.
				if err := os.Mkdir(filepath.Join(root, gitSparseTreeDir), 0o755); err != nil {
					return err
				}
			} else {
				files := &GitTreeFiles{entries: objects.byPath}
				held := files.heldEntries(manifest.entries)
				err := files.writeSparseTree(ctx, layercopy.Mount{Root: root, Mount: mnt}, held, loadFiles)
				if err != nil {
					return err
				}
				// The rest of the snapshot, its directories, needs only the
				// listing.
				err = ProfStep(ctx, "git.sparse.tree.dirs", "", func(context.Context, *wcprof.Op) error {
					return files.writeSparseDirs(root)
				})
				if err != nil {
					return err
				}
				timed = files.checkoutObjects()
			}
			return ProfStep(ctx, "git.sparse.tree.times", "", func(ctx context.Context, _ *wcprof.Op) error {
				return normalizeGitCheckoutTimes(ctx, root, "", timed)
			})
		})
	})
	if err != nil {
		return nil, fmt.Errorf("sparse checkout of %s in %s: %w", ref.Name, ref.repo.URL.Remote(), err)
	}
	snap, err := ProfStepValue(ctx, "git.sparse.snapshot.commit", "", func(ctx context.Context, _ *wcprof.Op) (bkcache.ImmutableRef, error) {
		return checkoutRef.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	checkoutRef = nil
	return snap, nil
}

// GitSparseTree is the part of a Git workspace's tree that module loading
// reads, written so that any read it can serve gets exactly what the full
// checkout would give. Whether a read can come from it is decided from the
// commit's whole list of paths, so a file it doesn't hold can never go missing:
// a read selecting one, or a path it can't answer for, goes to the full tree.
//
// The lists are a directory of their own (ListsDir), small compared with the
// files in Root, so an engine that holds the tree only as another engine's
// record fetches them without the files. Whether a lookup of a path answers as the
// full tree does is a call on the lists (core/schema's __gitSparseCovers), since
// workspace detection and the config readers ask it in every session, under no
// cached call: a hit answers it from the call's record, without the lists, and a
// miss reads the manifest from the lists' snapshot (GitSparseTreeCovers). A
// read's route and files are worked out from the lists themselves (ReadSource,
// ReadFiles): they're asked only by a workspace read that runs, which copies out
// of Root or a tree of its own anyway.
type GitSparseTree struct {
	// Root holds the files the lists mark as held, under tree/.
	Root dagql.ObjectResult[*Directory]
	// ListsDir holds the manifest and the objects list, which name every path
	// of the commit's tree.
	ListsDir dagql.ObjectResult[*Directory]

	// demanded is whether the lists were asked for in the background
	// (DemandLists).
	demanded atomic.Bool
}

type gitSparseManifest struct {
	tree       *layercopy.PathTree
	entries    map[string]byte
	submodules bool
	// objects holds each path's mode and object ID, for readFiles; nil for a
	// tree written before sparse trees listed them.
	objects *gitSparseObjects
}

// gitSparseObjects is a sparse tree's list of each path's mode and object ID.
// It also names the attribute and ignore files, found as the list is parsed:
// identifying a read asks for them each time, and finding them in the list
// would walk every path of the commit for it.
type gitSparseObjects struct {
	byPath         map[string]gitTreeEntry
	attributeFiles []string
	ignoreFiles    []string
}

// gitSparseListKind is one of the two lists a sparse tree's lists snapshot holds.
type gitSparseListKind string

const (
	gitSparseListManifest gitSparseListKind = gitSparseManifestFile
	gitSparseListObjects  gitSparseListKind = gitSparseObjectsFile
)

// loadGitSparseList reads one of a sparse tree's lists, parsed, once per
// session: a session's questions that miss share it. The list is a function of
// the tree alone, so sharing it changes no answer.
func loadGitSparseList[T any](ctx context.Context, root dagql.ObjectResult[*Directory], kind gitSparseListKind, parse func([]byte) T) (T, error) {
	read := func(ctx context.Context) (T, error) {
		// What a session spends reading and parsing a list it asks for the first
		// time.
		return ProfStepValue(ctx, "git.sparse.list.load", string(kind), func(ctx context.Context, _ *wcprof.Op) (T, error) {
			var zero T
			data, err := readGitSparseList(ctx, root, kind)
			if err != nil {
				return zero, err
			}
			return parse(data), nil
		})
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return read(ctx)
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || metadata.SessionID == "" {
		return read(ctx)
	}
	recipe, err := root.RecipeDigest(ctx)
	if err != nil {
		return read(ctx)
	}
	res, err := cache.GetOrInitArbitrary(ctx, metadata.SessionID, "git sparse tree "+string(kind)+" "+recipe.String(), func(ctx context.Context) (any, error) {
		return read(ctx)
	})
	if err != nil {
		var zero T
		return zero, err
	}
	list, ok := res.Value().(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("sparse tree %s: unexpected %T", kind, res.Value())
	}
	return list, nil
}

func loadGitSparseManifest(ctx context.Context, root dagql.ObjectResult[*Directory]) (*gitSparseManifest, error) {
	return loadGitSparseList(ctx, root, gitSparseListManifest, parseGitSparseManifest)
}

// loadGitSparseManifestWithObjects is the manifest with each path's object,
// whose objects are nil for a tree written before sparse trees listed them.
func loadGitSparseManifestWithObjects(ctx context.Context, root dagql.ObjectResult[*Directory]) (*gitSparseManifest, error) {
	m, err := loadGitSparseManifest(ctx, root)
	if err != nil {
		return nil, err
	}
	objects, err := loadGitSparseList(ctx, root, gitSparseListObjects, func(data []byte) *gitSparseObjects {
		if data == nil {
			return nil
		}
		return parseGitSparseObjects(data)
	})
	if err != nil {
		return nil, err
	}
	withObjects := *m
	withObjects.objects = objects
	return &withObjects, nil
}

// readGitSparseList reads one of the lists in the snapshot of a sparse tree's
// lists. It's nil for an objects list that lists written before sparse trees
// listed their objects don't have.
func readGitSparseList(ctx context.Context, root dagql.ObjectResult[*Directory], kind gitSparseListKind) ([]byte, error) {
	return ProfStepValue(ctx, "git.sparse.list.read", string(kind), func(ctx context.Context, op *wcprof.Op) ([]byte, error) {
		data, err := readGitSparseListData(ctx, root, kind)
		op.SetBytes(int64(len(data)))
		return data, err
	})
}

// readGitSparseListData is readGitSparseList without its profile op.
func readGitSparseListData(ctx context.Context, root dagql.ObjectResult[*Directory], kind gitSparseListKind) ([]byte, error) {
	// A tree held only as another engine's record decodes its snapshot from the
	// server in the context, and loading a workspace has none attached.
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	ctx = dagql.ContextWithServer(ctx, dag)
	snapshot, err := root.Self().Snapshot.GetOrEval(ctx, root.Result)
	if err != nil {
		return nil, fmt.Errorf("sparse tree snapshot: %w", err)
	}
	var data []byte
	if err := MountRef(ctx, snapshot, func(dir string, _ *mount.Mount) error {
		read, err := os.ReadFile(filepath.Join(dir, string(kind)))
		if kind == gitSparseListObjects && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		data = read
		return err
	}, mountRefAsReadOnly); err != nil {
		return nil, fmt.Errorf("read sparse tree %s: %w", kind, err)
	}
	return data, nil
}

func parseGitSparseObjects(data []byte) *gitSparseObjects {
	objects := &gitSparseObjects{byPath: map[string]gitTreeEntry{}}
	for rec := range bytes.SplitSeq(data, []byte{0}) {
		mode, rest, ok := bytes.Cut(rec, []byte{' '})
		if !ok {
			continue
		}
		oid, p, ok := bytes.Cut(rest, []byte{' '})
		if !ok {
			continue
		}
		objects.byPath[string(p)] = gitTreeEntry{mode: string(mode), oid: string(oid)}
		switch path.Base(string(p)) {
		case ".gitattributes":
			objects.attributeFiles = append(objects.attributeFiles, string(p))
		case gitignoreFile:
			objects.ignoreFiles = append(objects.ignoreFiles, string(p))
		}
	}
	return objects
}

func parseGitSparseManifest(data []byte) *gitSparseManifest {
	m := &gitSparseManifest{entries: map[string]byte{}}
	var paths []string
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		if len(entry) < 2 {
			continue
		}
		p := string(entry[1:])
		m.entries[p] = entry[0]
		m.submodules = m.submodules || entry[0] == gitSparseEntryGitlink
		paths = append(paths, p)
	}
	m.tree = layercopy.NewPathTree(paths)
	return m
}

// GitSparseReadSource is where a filtered read of a Git workspace's tree comes
// from.
type GitSparseReadSource int

const (
	// GitSparseReadFull reads the full checkout.
	GitSparseReadFull GitSparseReadSource = iota
	// GitSparseReadPlanned reads the sparse tree, which holds what it selects.
	GitSparseReadPlanned
	// GitSparseReadOwn reads a sparse tree of its own, written with only the
	// files it selects, identified by their object IDs (see ReadFiles).
	GitSparseReadOwn
)

// ReadSource picks where a copy of the directory dir with this filter gets
// exactly what it gets from the full tree. A sparse tree serves it when dir is
// a real directory of the tree, reached through no symlink: this one if it
// holds every selected file and every .gitignore a gitignore filter reads, and
// otherwise one of the read's own. A filter that selects every file in dir is
// no different. The copy is rooted at /, so a symlink in dir that leads out of
// it is a link there from either tree. Its content digest is the hash of its
// files. That of a view of a subdirectory in the full tree also holds where it
// is rooted, so for a dir that isn't the repository's root the two are never
// one result. A copy of the root and the full tree can be one, which is sound,
// since both hold every file. A dir the commit doesn't have, which fails the
// same way in both, is read from this one as well.
//
// It reads the tree's lists, once a session. An engine that holds the tree
// only as another engine's record fetches the lists, which are small, and not
// the tree's files: a read routed to a tree of its own needs none of them.
func (t *GitSparseTree) ReadSource(ctx context.Context, dir string, filter CopyFilter) (GitSparseReadSource, error) {
	m, err := loadGitSparseManifest(ctx, t.ListsDir)
	if err != nil {
		return GitSparseReadFull, err
	}
	return m.readSource(dir, filter)
}

func (m *gitSparseManifest) readSource(dir string, filter CopyFilter) (GitSparseReadSource, error) {
	if m.submodules {
		return GitSparseReadFull, nil
	}
	if !m.tree.IsDir(dir) {
		if !m.coversPath(dir) {
			return GitSparseReadFull, nil
		}
		return GitSparseReadPlanned, nil
	}
	// A gitignore filter only drops what the others select, reading the
	// .gitignore files at and below dir and above it, all of which every
	// sparse tree writes. So both trees select the same files with it.
	selected, err := m.tree.SelectedFiles(dir, layercopy.Filter{Include: filter.Include, Exclude: filter.Exclude})
	if err != nil {
		return GitSparseReadFull, err
	}
	if filter.Gitignore {
		ignoresHeld, ok := m.gitignoresHeld(dir)
		if !ok {
			return GitSparseReadFull, nil
		}
		if !ignoresHeld {
			return GitSparseReadOwn, nil
		}
	}
	for _, p := range selected {
		if mark := m.entries[p]; mark != gitSparseEntryFile && mark != gitSparseEntrySymlink {
			return GitSparseReadOwn, nil
		}
	}
	return GitSparseReadPlanned, nil
}

// GitSparseReadFiles identifies a read by what it selects: each file's mode,
// object ID and path ("mode oid path"), with the attribute and ignore files
// that apply to them, and the directories it holds. Two commits that give a
// read the same list give it the same files.
type GitSparseReadFiles struct {
	Files []string
	Dirs  []string
}

// ReadFiles returns the list identifying a read that ReadSource sends to a
// tree of its own. It's nil for a tree written before sparse trees listed
// their objects.
func (t *GitSparseTree) ReadFiles(ctx context.Context, dir string, filter CopyFilter) (*GitSparseReadFiles, error) {
	m, err := loadGitSparseManifestWithObjects(ctx, t.ListsDir)
	if err != nil || m.objects == nil {
		return nil, err
	}
	return m.readFiles(dir, filter)
}

func (m *gitSparseManifest) readFiles(dir string, filter CopyFilter) (*GitSparseReadFiles, error) {
	if m.objects == nil {
		return nil, errors.New("sparse read files: the tree lists no objects")
	}
	dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
	selected, selectedDirs, err := m.tree.SelectedPaths(dir, layercopy.Filter{Include: filter.Include, Exclude: filter.Exclude})
	if err != nil {
		return nil, err
	}
	paths := map[string]struct{}{}
	dirs := map[string]struct{}{}
	addParents := func(p string) {
		for parent := path.Dir(p); parent != "." && parent != "/"; parent = path.Dir(parent) {
			dirs[parent] = struct{}{}
		}
	}
	for _, p := range selected {
		paths[p] = struct{}{}
		addParents(p)
	}
	for _, d := range selectedDirs {
		dirs[d] = struct{}{}
		addParents(d)
	}
	if dir != "" {
		dirs[dir] = struct{}{}
		addParents(dir)
	}
	// Attributes apply to a file from its own directory and every directory
	// above it; a gitignore filter reads ignore files at, below and above dir.
	under := func(p, d string) bool { return d == "" || p == d || strings.HasPrefix(p, d+"/") }
	for _, p := range m.objects.attributeFiles {
		parent := path.Dir(p)
		if parent == "." {
			parent = ""
		}
		if under(dir, parent) {
			paths[p] = struct{}{}
			continue
		}
		for d := range dirs {
			if under(d, parent) {
				paths[p] = struct{}{}
				break
			}
		}
	}
	if filter.Gitignore {
		for _, p := range m.objects.ignoreFiles {
			parent := path.Dir(p)
			if parent == "." {
				parent = ""
			}
			if under(dir, parent) || under(p, dir) {
				paths[p] = struct{}{}
			}
		}
	}
	files := make([]string, 0, len(paths))
	for p := range paths {
		obj, ok := m.objects.byPath[p]
		if !ok {
			return nil, fmt.Errorf("sparse read files: no object for %q", p)
		}
		files = append(files, obj.mode+" "+obj.oid+" "+p)
	}
	slices.Sort(files)
	dirList := make([]string, 0, len(dirs))
	for d := range dirs {
		dirList = append(dirList, d)
	}
	slices.Sort(dirList)
	return &GitSparseReadFiles{Files: files, Dirs: dirList}, nil
}

// The domains of the digests that identify a read of a Git workspace by the
// files it selects. Each is a function of those files and of where the read is
// rooted, and of no commit, so a read whose files no commit changed has one
// digest on every commit.
const (
	gitSparseDigestFile = "ws-git-file"
	gitSparseDigestCopy = "ws-git-dir-copy"
	gitSparseDigestView = "ws-git-dir-view"
)

// FileDigest identifies a read of the file at p, as Workspace.file makes it, by
// its mode and object ID and the attribute files that apply to it. It is false
// where the read has no such identity: p isn't a regular file reached through
// directories only, or the tree's lists aren't held (see heldManifest).
func (t *GitSparseTree) FileDigest(ctx context.Context, p string) (digest.Digest, bool) {
	m, ok := t.heldManifest(ctx)
	if !ok {
		return "", false
	}
	return m.fileDigest(p)
}

// CopyDigest identifies a filtered read of the directory dir, a copy of the
// files it selects rooted at /, by those files and the attribute and ignore
// files that apply to them. It is false where the read has no such identity:
// dir isn't a directory of the tree, a gitignore filter would read an ignore
// file that is a symlink, or the tree's lists aren't held.
func (t *GitSparseTree) CopyDigest(ctx context.Context, dir string, filter CopyFilter, gitignore bool) (digest.Digest, bool) {
	m, ok := t.heldManifest(ctx)
	if !ok {
		return "", false
	}
	return m.copyDigest(dir, filter, gitignore)
}

// ViewDigest identifies an unfiltered read of the directory dir by the files
// under dir and the attribute files that apply to them. It is false where a
// symlink or submodule is at, above or under dir: a submodule's files are not
// in the lists, and while a subdirectory view stays confined to its own root,
// ViewDigest still leaves directories with symlinks to the full read. It is
// also false for the root, which is the tree itself, and where the tree's
// lists aren't held.
func (t *GitSparseTree) ViewDigest(ctx context.Context, dir string) (digest.Digest, bool) {
	m, ok := t.heldManifest(ctx)
	if !ok {
		return "", false
	}
	return m.viewDigest(dir)
}

// workspaceLockNone is the identity of a workspace that has no lock to read. An
// identity is a digest, as the answer of any read is.
var workspaceLockNone = hashutil.HashStrings("workspace-lock", "none").String()

// LockIdentity identifies the lock file the tree holds for a workspace whose
// canonical lock path is lockPath, as the engine looks for it
// (readWorkspaceLockFromTree): the canonical path, then its legacy path, and
// none if neither holds a file. A lock that is a file is identified as any
// read of it is (FileDigest): by its path, its mode, its object ID and the
// attribute files that apply to it, so the same lock at two commits has one
// identity and an edited lock has another. It is false where the lists can't
// tell: a lock at a path that is a symlink or a directory, whose content or
// absence only the full tree gives, or where the tree's lists aren't held (see
// heldManifest).
func (t *GitSparseTree) LockIdentity(ctx context.Context, lockPath string) (string, bool) {
	m, ok := t.heldManifest(ctx)
	if !ok {
		return "", false
	}
	return m.lockIdentity(lockPath)
}

func (m *gitSparseManifest) lockIdentity(lockPath string) (string, bool) {
	if !m.identifiable() {
		return "", false
	}
	canonical := filepath.ToSlash(lockPath)
	for _, candidate := range []string{canonical, filepath.ToSlash(workspacepkg.LegacyLockFilePathForCanonical(canonical))} {
		p := strings.TrimPrefix(path.Clean("/"+candidate), "/")
		if dgst, ok := m.fileDigest(p); ok {
			return dgst.String(), true
		}
		// Not a regular file the lists can read: the lock is absent only where
		// nothing is at the path. Anything else, as a symlink or a directory,
		// is the full tree's to say.
		if !m.nothingAt(p) {
			return "", false
		}
	}
	return workspaceLockNone, true
}

// nothingAt is whether the full checkout holds nothing at p, which the lists
// say where p is not listed, is no directory of the tree, and none of its
// parents that the tree has no directory for is listed. A parent that is
// listed is a file or a symlink, whose target the lists do not hold; a parent
// that is not listed does not exist, because the lists hold every path that
// no symlink leads through.
func (m *gitSparseManifest) nothingAt(p string) bool {
	if _, listed := m.objects.byPath[p]; listed || m.tree.IsDir(p) {
		return false
	}
	for dir := path.Dir(p); !m.tree.IsDir(dir); dir = path.Dir(dir) {
		if _, listed := m.objects.byPath[dir]; listed {
			return false
		}
	}
	return true
}

// heldManifest is the tree's manifest and objects list, where this engine
// holds the lists' snapshot, so that reading them waits on nothing. Lists that
// are only another engine's record, or a record restored and not yet evaluated,
// are fetched or made first, which DemandLists starts when the tree is loaded:
// the identity of a read is not worth waiting for that, so such a read has no
// digest and runs as it does without one. It takes no lock and logs nothing
// while the lists are not held, since every read of the workspace asks.
func (t *GitSparseTree) heldManifest(ctx context.Context) (*gitSparseManifest, bool) {
	if t == nil || t.ListsDir.Self() == nil {
		return nil, false
	}
	if _, held := t.ListsDir.Self().Snapshot.Peek(); !held {
		return nil, false
	}
	m, err := loadGitSparseManifestWithObjects(ctx, t.ListsDir)
	if err != nil {
		slog.Debug("reading the sparse tree's lists failed; the read has no manifest digest", "error", err)
		return nil, false
	}
	return m, true
}

// demandListsTimeout bounds what DemandLists starts: a fetch of the lists that
// takes longer than this has failed for the reads that would have used them.
const demandListsTimeout = 2 * time.Minute

// DemandLists asks for the lists in the background, once, on the server dag,
// so that a tree held only as another engine's record, or restored and not
// evaluated, has them when a read asks for its identity (heldManifest) and
// doesn't wait for them. A tree whose lists this engine holds needs nothing. It
// is best effort: where the lists can't be had, the reads that ask have no
// digest, as they do without it.
//
// The fetch outlives the request that loads the workspace, but not its
// session. It holds a lease of its own on the client's scope, taken here while
// the request's is held, since one that the evaluation took later would fail
// once the request had returned. The release of a session waits for every
// operation of the session, so the fetch is canceled when the release starts:
// a slow fetch doesn't hold the session's teardown, or the engine from exiting.
// A context with no session is bounded by demandListsTimeout alone.
//
// The gate is spent by the first call that evaluates. A tree decoded from a
// record is decoded once in an engine process, and one whose first session ends
// before the lists arrive isn't asked for them again by a later session that is
// handed the same tree. The load of a workspace (LoadGitWorkspaceSparseTree)
// makes a tree of its own in each session, so it isn't affected. This has not
// been seen to happen.
func (t *GitSparseTree) DemandLists(ctx context.Context, dag *dagql.Server) {
	if t == nil || t.ListsDir.Self() == nil || dag == nil {
		return
	}
	if _, held := t.ListsDir.Self().Snapshot.Peek(); held {
		return
	}
	// Nothing is asked for where the scope can't be cloned, and a later load
	// asks.
	detached, lease, err := engine.DetachClientScope(ctx, engine.ClientLeaseSharedWork, "sparse-workspace-lists")
	if err != nil {
		slog.Debug("the sparse tree's lists are not asked for: no client scope", "error", err)
		return
	}
	if !t.demanded.CompareAndSwap(false, true) {
		lease.Release()
		return
	}
	ctx, cancel := context.WithTimeout(dagql.ContextWithServer(dagql.WithoutReadState(detached), dag), demandListsTimeout)
	stop := dagql.CancelOnSessionRelease(ctx, cancel)
	lists := t.ListsDir
	go func() {
		defer lease.Release()
		defer cancel()
		defer stop()
		if _, err := lists.Self().Snapshot.GetOrEval(ctx, lists.Result); err != nil {
			slog.Debug("the sparse tree's lists could not be had", "error", err)
		}
	}()
}

// identifiable is whether a read's files can be told from the lists: a tree
// with submodules holds none of the files inside them, and one written before
// sparse trees listed their objects holds no object IDs.
func (m *gitSparseManifest) identifiable() bool {
	return !m.submodules && m.objects != nil
}

func (m *gitSparseManifest) fileDigest(p string) (digest.Digest, bool) {
	if !m.identifiable() {
		return "", false
	}
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	obj, ok := m.objects.byPath[p]
	if !ok || (obj.mode != gitModeFile && obj.mode != gitModeExecutable) {
		return "", false
	}
	parent := path.Dir(p)
	if parent == "." {
		parent = ""
	}
	// The list holds only paths that no symlink leads through. A name with
	// glob characters selects other files than its own, and then the read is
	// not the file's.
	files, err := m.readFiles(parent, CopyFilter{Include: []string{path.Base(p)}})
	if err != nil || !slices.Contains(files.Files, obj.mode+" "+obj.oid+" "+p) {
		return "", false
	}
	return hashGitSparseRead(gitSparseDigestFile, []string{p}, files), true
}

func (m *gitSparseManifest) copyDigest(dir string, filter CopyFilter, gitignore bool) (digest.Digest, bool) {
	dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
	// A read that filters nothing isn't a copy, but a view into the tree.
	if !m.identifiable() || !m.tree.IsDir(dir) || (filter.IsEmpty() && !gitignore) {
		return "", false
	}
	read := filter
	read.Gitignore = gitignore
	files, err := m.readFiles(dir, read)
	if err != nil {
		return "", false
	}
	if gitignore {
		// A gitignore filter follows no ignore file that is a symlink, which
		// no list of ours tells the target of (see gitignoresHeld).
		for _, entry := range files.Files {
			mode, _, p := splitGitSparseReadFile(entry)
			if mode == gitModeSymlink && path.Base(p) == gitignoreFile {
				return "", false
			}
		}
	}
	head := []string{dir, strconv.Itoa(len(filter.Include))}
	head = append(head, filter.Include...)
	head = append(head, strconv.Itoa(len(filter.Exclude)))
	head = append(head, filter.Exclude...)
	head = append(head, strconv.FormatBool(gitignore))
	return hashGitSparseRead(gitSparseDigestCopy, head, files), true
}

func (m *gitSparseManifest) viewDigest(dir string) (digest.Digest, bool) {
	dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
	if !m.identifiable() || dir == "" || !m.tree.IsDir(dir) {
		return "", false
	}
	files, err := m.readFiles(dir, CopyFilter{})
	if err != nil {
		return "", false
	}
	for _, entry := range files.Files {
		if mode, _, _ := splitGitSparseReadFile(entry); mode == gitModeSymlink || mode == gitModeGitlink {
			return "", false
		}
	}
	return hashGitSparseRead(gitSparseDigestView, []string{dir}, files), true
}

// splitGitSparseReadFile splits an entry of GitSparseReadFiles.Files, "mode oid
// path", into its parts.
func splitGitSparseReadFile(entry string) (mode, oid, p string) {
	mode, rest, _ := strings.Cut(entry, " ")
	oid, p, _ = strings.Cut(rest, " ")
	return mode, oid, p
}

// hashGitSparseRead hashes what identifies a read: its domain, what roots it
// (head), and the files and directories it holds. The count of files says
// where they end and the directories begin.
func hashGitSparseRead(domain string, head []string, files *GitSparseReadFiles) digest.Digest {
	parts := make([]string, 0, 2+len(head)+len(files.Files)+len(files.Dirs))
	parts = append(parts, domain)
	parts = append(parts, head...)
	parts = append(parts, strconv.Itoa(len(files.Files)))
	parts = append(parts, files.Files...)
	parts = append(parts, files.Dirs...)
	return hashutil.HashStrings(parts...)
}

// GitSparseLists answers questions of a Git workspace's full checkout from the
// lists of paths and objects its sparse tree holds, without making the
// checkout. Each answer is what the same question of the full tree gives, and a
// question the lists can't answer for certain is reported as not decided, to be
// asked of the full tree.
type GitSparseLists struct {
	m *gitSparseManifest
}

// Lists reads the tree's lists, which an engine that holds the tree only as
// another engine's record fetches first. It is for a question that would
// otherwise make the full checkout, which costs more than the lists. It is
// false where the lists can't answer: a tree with submodules, one written
// before sparse trees listed their objects, or lists that can't be read.
func (t *GitSparseTree) Lists(ctx context.Context) (*GitSparseLists, bool) {
	if t == nil || t.ListsDir.Self() == nil {
		return nil, false
	}
	m, err := loadGitSparseManifestWithObjects(ctx, t.ListsDir)
	if err != nil {
		slog.Warn("reading the sparse tree's lists failed; reading the full tree", "error", err)
		return nil, false
	}
	if !m.identifiable() {
		return nil, false
	}
	return &GitSparseLists{m: m}, true
}

// PathExists is whether p exists in the full checkout, as Directory.exists says
// it of a path that no symlink is followed to. It isn't decided for a path that
// is a symlink, whose target the lists don't hold, and for one under a file or a
// symlink. A path under a directory the tree lacks has nothing there
// (nothingAt): a search upward from a directory the commit doesn't have asks
// for such paths, and the full checkout isn't made for them.
func (l *GitSparseLists) PathExists(p string) (exists, decided bool) {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if obj, ok := l.m.objects.byPath[p]; ok {
		switch obj.mode {
		case gitModeFile, gitModeExecutable:
			return true, true
		default:
			return false, false
		}
	}
	if l.m.tree.IsDir(p) {
		return true, true
	}
	return false, l.m.nothingAt(p)
}

// Glob is what Directory.glob returns for the full checkout, in the same order.
// It isn't decided where the pattern can't be matched, which the glob of the
// full tree reports as its own error.
func (l *GitSparseLists) Glob(ctx context.Context, pattern string) ([]string, bool) {
	matcher, err := newGlobMatcher(ctx, pattern)
	if err != nil {
		return nil, false
	}
	return walkGitSparseGlob(ctx, l.m.tree, matcher)
}

// GlobCopy is what Directory.glob returns for a copy of the directory dir with
// filter, which is rooted at /, as a read of a workspace's directory with a
// filter makes it. It isn't decided where dir isn't a directory of the tree,
// where the filter reads ignore files, and where the pattern can't be matched.
func (l *GitSparseLists) GlobCopy(ctx context.Context, dir string, filter CopyFilter, pattern string) ([]string, bool) {
	matcher, err := newGlobMatcher(ctx, pattern)
	if err != nil {
		return nil, false
	}
	return l.globCopyWith(ctx, dir, filter, matcher)
}

func (l *GitSparseLists) globCopyWith(ctx context.Context, dir string, filter CopyFilter, matcher *globMatcher) ([]string, bool) {
	dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
	if filter.Gitignore || !l.m.tree.IsDir(dir) {
		return nil, false
	}
	files, dirs, err := l.m.tree.SelectedPaths(dir, layercopy.Filter{Include: filter.Include, Exclude: filter.Exclude})
	if err != nil {
		return nil, false
	}
	// What the copy holds, as paths from its root: the files it selects and
	// the directories it selects itself, which it writes even when it selects
	// nothing in them.
	relative := func(p string) string { return strings.TrimPrefix(strings.TrimPrefix(p, dir), "/") }
	held := make([]string, 0, len(files)+len(dirs))
	for _, p := range files {
		held = append(held, relative(p))
	}
	for _, p := range dirs {
		held = append(held, relative(p)+"/")
	}
	return walkGitSparseGlob(ctx, layercopy.NewPathTree(held), matcher)
}

// walkGitSparseGlob walks tree as a walk of the directory on disk that holds
// its paths does, in the order of its entries' names, and selects by the rule
// Directory.glob does. A symlink is an entry that is no directory, which the
// walk doesn't enter.
func walkGitSparseGlob(ctx context.Context, tree *layercopy.PathTree, matcher *globMatcher) ([]string, bool) {
	paths := []string{}
	var walk func(dir string) error
	walk = func(dir string) error {
		for _, entry := range tree.Children(dir) {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := path.Join(dir, entry.Name)
			reported, matched, skipDir, err := matcher.visit(p, entry.IsDir)
			if err != nil {
				return err
			}
			if matched {
				paths = append(paths, reported)
			}
			if entry.IsDir && !skipDir {
				if err := walk(p); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, false
	}
	return paths, true
}

// gitignoresHeld reports whether the sparse tree holds every .gitignore a
// gitignore filter on dir can read: those in dir and below it, and those in the
// directories above it. A tree written before sparse trees held them doesn't.
// It's not ok when one is a symlink, whose target no sparse tree needs to hold.
func (m *gitSparseManifest) gitignoresHeld(dir string) (held, ok bool) {
	dir = strings.TrimPrefix(path.Clean("/"+dir), "/")
	held = true
	for p, mark := range m.entries {
		if path.Base(p) != gitignoreFile {
			continue
		}
		parent := path.Dir(p)
		if parent == "." {
			parent = ""
		}
		reads := parent == "" || dir == parent || strings.HasPrefix(dir, parent+"/") ||
			dir == "" || strings.HasPrefix(p, dir+"/")
		if !reads {
			continue
		}
		switch mark {
		case gitSparseEntryFile:
		case gitSparseEntrySymlink:
			return false, false
		default:
			held = false
		}
	}
	return held, true
}

// coversPath reports whether looking p up in the sparse tree answers as the
// full tree does. A symlink on the way, or at p, could lead to a file the
// sparse tree doesn't have.
func (t *GitSparseTree) coversPath(ctx context.Context, p string) (bool, error) {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}
	var covered dagql.Boolean
	if err := dag.Select(ctx, t.ListsDir, &covered, dagql.Selector{
		Field: "__gitSparseCovers",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(p)}},
	}); err != nil {
		return false, err
	}
	return covered.Bool(), nil
}

// GitSparseTreeCovers is coversPath's answer for the sparse tree's lists, read
// from its manifest: what __gitSparseCovers computes.
func GitSparseTreeCovers(ctx context.Context, lists dagql.ObjectResult[*Directory], p string) (bool, error) {
	m, err := loadGitSparseManifest(ctx, lists)
	if err != nil {
		return false, err
	}
	return m.coversPath(p), nil
}

func (m *gitSparseManifest) coversPath(p string) bool {
	if m.submodules {
		return false
	}
	p = strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(p)), "/")
	if p == "" {
		return true
	}
	mark, inTree := m.entries[p]
	if inTree && mark != gitSparseEntryFile {
		return false
	}
	for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
		if _, notDir := m.entries[parent]; notDir {
			return false
		}
	}
	return true
}

// GitSparseTreeFS answers stats and file reads on a Git workspace's tree from
// its sparse tree where that gives the full tree's answer, and otherwise from
// the full tree, without making that checkout until a read needs it.
type GitSparseTreeFS struct {
	Sparse *GitSparseTree
	Full   dagql.ObjectResult[*Directory]
}

var (
	_ StatFS   = (*GitSparseTreeFS)(nil)
	_ ExistsFS = (*GitSparseTreeFS)(nil)
)

// dirFor picks the directory to look p up in, and says whether it's the
// sparse tree.
func (fs *GitSparseTreeFS) dirFor(ctx context.Context, p string) (dagql.ObjectResult[*Directory], bool) {
	covered, err := fs.Sparse.coversPath(ctx, p)
	if err != nil {
		slog.Warn("reading the sparse tree's paths failed; reading the full tree", "error", err)
		return fs.Full, false
	}
	if covered {
		return fs.Sparse.Root, true
	}
	return fs.Full, false
}

// readGitSparseTreeFS reads p with read from the directory dirFor picks. An
// answer from the cache can pick the sparse tree on an engine that can't get
// the tree's files, as one served another engine's records can, where
// reading the list from the files would have failed and picked the full
// tree. So a read of the sparse tree that fails for any reason but p's
// absence reads the full tree, which answers the same.
func readGitSparseTreeFS[T any](ctx context.Context, fs *GitSparseTreeFS, p string, read func(dagql.ObjectResult[*Directory]) (T, error)) (T, error) {
	dir, sparse := fs.dirFor(ctx, p)
	out, err := read(dir)
	if err == nil || !sparse || errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	slog.Warn("reading the sparse tree failed; reading the full tree", "path", p, "error", err)
	return read(fs.Full)
}

func (fs *GitSparseTreeFS) Stat(ctx context.Context, p string) (string, *Stat, error) {
	type stat struct {
		dir  string
		stat *Stat
	}
	got, err := readGitSparseTreeFS(ctx, fs, p, func(dir dagql.ObjectResult[*Directory]) (stat, error) {
		parent, st, err := CallDirStat(ctx, dir, p)
		return stat{parent, st}, err
	})
	return got.dir, got.stat, err
}

func (fs *GitSparseTreeFS) Exists(ctx context.Context, p string) (string, bool, error) {
	type exists struct {
		dir    string
		exists bool
	}
	got, err := readGitSparseTreeFS(ctx, fs, p, func(dir dagql.ObjectResult[*Directory]) (exists, error) {
		parent, ok, err := CallDirExists(ctx, dir, p)
		return exists{parent, ok}, err
	})
	return got.dir, got.exists, err
}

func (fs *GitSparseTreeFS) ReadFile(ctx context.Context, p string) ([]byte, error) {
	return readGitSparseTreeFS(ctx, fs, p, func(dir dagql.ObjectResult[*Directory]) ([]byte, error) {
		return DirectoryReadFile(ctx, dir, p)
	})
}

// gitReadTrees returns the directories of a read of files, each "mode oid
// path": each one's tree ID, with the objects of the files under it. An ID is
// computed from the read's files alone, so it is that of the commit's tree only
// where the read selects the whole directory, and elsewhere names a tree that
// the repository isn't expected to have.
func gitReadTrees(files []string) map[string][]string {
	dirs := map[string]map[string]gitTreeEntry{"": {}} // directory -> name -> entry
	newHash := sha1.New
	for _, f := range files {
		mode, rest, _ := strings.Cut(f, " ")
		oid, p, _ := strings.Cut(rest, " ")
		if len(oid) == hex.EncodedLen(sha256.Size) {
			newHash = sha256.New
		}
		// The file, and each directory above it that has no entry yet.
		entry := gitTreeEntry{mode: mode, oid: oid}
		for {
			parent, name := path.Split(p)
			parent = strings.TrimSuffix(parent, "/")
			entries, seen := dirs[parent]
			if !seen {
				entries = map[string]gitTreeEntry{}
				dirs[parent] = entries
			}
			entries[name] = entry
			if seen {
				break
			}
			p, entry = parent, gitTreeEntry{mode: gitModeDir}
		}
	}

	// A tree object lists its entries in the order of their names, a
	// directory's followed by a slash.
	sortName := func(name string, entry gitTreeEntry) string {
		if entry.mode == gitModeDir {
			return name + "/"
		}
		return name
	}
	ids := map[string]string{}
	under := map[string][]string{}
	trees := map[string][]string{}
	// A directory sorts after its parent, so backwards is children first.
	for _, dir := range slices.Backward(slices.Sorted(maps.Keys(dirs))) {
		entries := dirs[dir]
		names := slices.SortedFunc(maps.Keys(entries), func(a, b string) int {
			return strings.Compare(sortName(a, entries[a]), sortName(b, entries[b]))
		})
		var tree bytes.Buffer
		var oids []string
		for _, name := range names {
			entry := entries[name]
			switch entry.mode {
			case gitModeDir:
				sub := path.Join(dir, name)
				entry.oid = ids[sub]
				oids = append(oids, under[sub]...)
			case gitModeGitlink:
				// A submodule's commit is named by the tree and isn't
				// fetched with it.
			default:
				oids = append(oids, entry.oid)
			}
			raw, err := hex.DecodeString(entry.oid)
			if err != nil {
				// Not an object ID: the read asks by ID, and fails there.
				return nil
			}
			fmt.Fprintf(&tree, "%s %s\x00", entry.mode, name)
			tree.Write(raw)
		}
		slices.Sort(oids)
		under[dir] = slices.Compact(oids)

		hash := newHash()
		fmt.Fprintf(hash, "tree %d\x00", tree.Len())
		hash.Write(tree.Bytes())
		ids[dir] = hex.EncodeToString(hash.Sum(nil))
		if len(under[dir]) > 0 {
			trees[ids[dir]] = under[dir]
		}
	}
	return trees
}

// gitTreeFetchFloor is the fewest objects a request lacks for it to ask for any
// tree. Below it, asking by ID costs about the same, and a tree sends again
// whatever of it the mirror holds.
const gitTreeFetchFloor = 100

// chooseGitTrees picks the trees to ask for in place of their files: the
// largest first, each tree that the mirror has (held) and more than half of
// whose files are lacking and aren't brought by a tree picked before it. It
// returns them, and the lacking objects they don't bring.
func chooseGitTrees(lacking []string, trees map[string][]string, held func(id string) bool) (picked, rest []string) {
	if len(lacking) < gitTreeFetchFloor {
		return nil, lacking
	}
	wanted := make(map[string]bool, len(lacking))
	for _, oid := range lacking {
		wanted[oid] = true
	}
	largestFirst := slices.SortedFunc(maps.Keys(trees), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(trees[b]), len(trees[a])), strings.Compare(a, b))
	})
	for _, id := range largestFirst {
		if !held(id) {
			continue
		}
		brings := 0
		for _, oid := range trees[id] {
			if wanted[oid] {
				brings++
			}
		}
		if 2*brings <= len(trees[id]) {
			continue
		}
		picked = append(picked, id)
		for _, oid := range trees[id] {
			delete(wanted, oid)
		}
	}
	for _, oid := range lacking {
		if wanted[oid] {
			rest = append(rest, oid)
		}
	}
	return picked, rest
}

// gitBlobPools holds, per repository result, the objects readers are waiting
// to have fetched. Whoever of them holds the mirror next fetches all of them
// in one request, so reads that arrive together make one request between
// them. A repository result carries its credentials, so readers only pool
// with readers that could fetch the same objects.
var gitBlobPools sync.Map // pool key -> *gitBlobPool

type gitBlobPool struct {
	mu      sync.Mutex
	pending map[string]struct{}
	// trees are the waiting readers' directories (gitReadTrees). A small
	// reader that takes the mirror while a wide one waits needs them: with
	// only the wide reader's file IDs, it would ask for all of those files one
	// by one.
	trees map[string][]string
}

func newGitBlobPool() *gitBlobPool {
	return &gitBlobPool{pending: map[string]struct{}{}, trees: map[string][]string{}}
}

func (pool *gitBlobPool) add(oids []string, trees map[string][]string) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, oid := range oids {
		pool.pending[oid] = struct{}{}
	}
	maps.Copy(pool.trees, trees)
}

func (pool *gitBlobPool) drain() (oids []string, trees map[string][]string) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	oids = make([]string, 0, len(pool.pending))
	for oid := range pool.pending {
		oids = append(oids, oid)
	}
	trees = pool.trees
	pool.pending = map[string]struct{}{}
	pool.trees = map[string][]string{}
	return oids, trees
}

// gitFileObjects returns the objects of files, each "mode oid path": every
// file's but a submodule's, whose commit isn't fetched with it.
func gitFileObjects(files []string) []string {
	oids := make([]string, 0, len(files))
	for _, f := range files {
		mode, rest, _ := strings.Cut(f, " ")
		oid, _, _ := strings.Cut(rest, " ")
		if mode != gitModeGitlink {
			oids = append(oids, oid)
		}
	}
	return oids
}

// SparseFiles writes files, each "mode oid path", and the directories dirs
// into a new snapshot under gitSparseTreeDir, fetching into the blobless
// mirror whichever of the objects it doesn't hold, along with those other
// readers of the same repository result, poolKey, are waiting for, and asking
// for a directory by its tree where that costs less (chooseGitTrees). The span
// of the mirror's hold records how many that was (gitBlobFetch).
func (repo *RemoteGitRepository) SparseFiles(ctx context.Context, dag *dagql.Server, poolKey string, files, dirs []string) (_ *Directory, rerr error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	// Every caller of this URL shares the mirror, so objects another caller
	// fetched are there without asking the remote. Listing the remote with
	// this caller's credentials, as resolving a ref does, establishes that it
	// may read the repository before anything is served from the mirror.
	if _, err := repo.Remote(ctx); err != nil {
		return nil, fmt.Errorf("sparse files: %w", err)
	}
	blobless, err := repo.withBloblessMirror(ctx, dag)
	if err != nil {
		return nil, err
	}
	oids := make([]string, 0, len(files))
	// The files are timed by their object IDs, as a full checkout times them.
	objects := make(gitCheckoutObjects, len(files))
	for _, f := range files {
		mode, rest, ok1 := strings.Cut(f, " ")
		oid, p, ok2 := strings.Cut(rest, " ")
		if !ok1 || !ok2 || !filepath.IsLocal(p) {
			return nil, fmt.Errorf("sparse files: bad entry %q", f)
		}
		if mode != gitModeGitlink {
			oids = append(oids, oid)
			objects[path.Join(gitSparseTreeDir, filepath.ToSlash(p))] = oid
		}
	}
	trees := gitReadTrees(files)
	poolAny, _ := gitBlobPools.LoadOrStore(poolKey, newGitBlobPool())
	pool := poolAny.(*gitBlobPool)
	pool.add(oids, trees)

	checkoutRef, err := query.SnapshotManager().New(ctx, nil,
		bkcache.WithRecordType(bkclient.UsageRecordTypeGitCheckout),
		bkcache.WithDescription(fmt.Sprintf("git sparse files from %s", repo.URL.Remote())))
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil && checkoutRef != nil {
			checkoutRef.Release(context.WithoutCancel(ctx))
		}
	}()
	err = MountRef(ctx, checkoutRef, func(root string, _ *mount.Mount) error {
		err := blobless.mount(ctx, 1, false, nil, func(ctx context.Context, git *gitutil.GitCLI) error {
			pooled, allTrees := pool.drain()
			// Another reader may have drained this one's.
			maps.Copy(allTrees, trees)
			if err := blobless.fetchMirrorObjects(ctx, git, oids, pooled, allTrees); err != nil {
				return err
			}
			return writeSparseFiles(ctx, git, root, files, dirs)
		})
		if err != nil {
			return err
		}
		return normalizeGitCheckoutTimes(ctx, root, "", objects)
	})
	if err != nil {
		return nil, fmt.Errorf("sparse files from %s: %w", repo.URL.Remote(), err)
	}
	snap, err := checkoutRef.Commit(ctx)
	if err != nil {
		return nil, err
	}
	checkoutRef = nil
	dir := &Directory{
		Platform: query.Platform(),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath("/" + gitSparseTreeDir)
	dir.SetSnapshot(snap)
	return dir, nil
}

// gitBlobFetch counts the objects of one reader's request for file contents,
// each object once.
type gitBlobFetch struct {
	// selected are the reader's own objects.
	selected int
	// missing are those of selected that the mirror didn't hold.
	missing int
	// pooled are the objects not its own that the same request fetched: those
	// other readers were waiting for, and the rest of its read's.
	pooled int
	// requests are how many objects each request to the remote asked for, in
	// order: a second follows one that failed.
	requests []int
	// trees are how many of the first request's objects were trees.
	trees int
}

// writeSparseFiles writes files, each "mode oid path", and the directories
// dirs under gitSparseTreeDir of snapshotRoot, from a mirror that holds their
// objects, as a checkout writes them. The files alone make the index, so no
// attribute file applies to a file unless it is one of them: a file is written
// as the object has it unless the files hold the attributes that convert it.
func writeSparseFiles(ctx context.Context, git *gitutil.GitCLI, snapshotRoot string, files, dirs []string) error {
	dest := filepath.Join(snapshotRoot, gitSparseTreeDir)
	if err := os.Mkdir(dest, 0o755); err != nil {
		return err
	}
	for _, d := range dirs {
		if !filepath.IsLocal(d) {
			return fmt.Errorf("sparse files: bad directory %q", d)
		}
		if err := os.MkdirAll(filepath.Join(dest, d), 0o755); err != nil {
			return err
		}
	}
	var index bytes.Buffer
	for _, f := range files {
		mode, rest, _ := strings.Cut(f, " ")
		oid, p, _ := strings.Cut(rest, " ")
		if err := os.MkdirAll(filepath.Join(dest, filepath.Dir(p)), 0o755); err != nil {
			return err
		}
		fmt.Fprintf(&index, "%s %s\t%s\x00", mode, oid, p)
	}
	indexFile := filepath.Join(snapshotRoot, "index")
	git = git.New(gitutil.WithWorkTree(dest), gitutil.WithIndexFile(indexFile))
	if _, err := git.RunWithStdin(ctx, &index, "update-index", "-z", "--add", "--index-info"); err != nil {
		return fmt.Errorf("build index: %w", err)
	}
	if _, err := git.Run(ctx, "checkout-index", "--all", "--force"); err != nil {
		return fmt.Errorf("write files: %w", err)
	}
	return os.Remove(indexFile)
}

// fetchSparsePart fetches into the blobless mirror what it lacks of files, a
// part of a read, along with what other readers of the same repository result,
// poolKey, are waiting for. It asks for nothing if the mirror holds all of
// files. asked says that a request for an earlier part of the same read was
// needed: this one then asks for what the mirror lacks of rest, the read's
// files, as well. It sets asked once its own request succeeds.
func (repo *RemoteGitRepository) fetchSparsePart(
	ctx context.Context,
	dag *dagql.Server,
	poolKey string,
	files, rest []string,
	asked *atomic.Bool,
) error {
	// Read before the wait for the mirror, so parts taken together each find
	// it unset, whichever of them fetches first.
	withRest := asked.Load()
	// As SparseFiles does, establish that this caller may read the repository
	// before its mirror is used.
	if _, err := repo.Remote(ctx); err != nil {
		return err
	}
	blobless, err := repo.withBloblessMirror(ctx, dag)
	if err != nil {
		return err
	}
	oids := gitFileObjects(files)
	trees := gitReadTrees(files)
	poolAny, _ := gitBlobPools.LoadOrStore(poolKey, newGitBlobPool())
	pool := poolAny.(*gitBlobPool)
	pool.add(oids, trees)
	return blobless.mount(ctx, 1, false, nil, func(ctx context.Context, git *gitutil.GitCLI) error {
		lacking, err := gitMissingObjects(ctx, git, oids)
		if err != nil || len(lacking) == 0 {
			return err
		}
		pooled, allTrees := pool.drain()
		// Another reader may have drained this one's.
		maps.Copy(allTrees, trees)
		if withRest {
			pooled = append(pooled, gitFileObjects(rest)...)
			maps.Copy(allTrees, gitReadTrees(rest))
		}
		if err := blobless.fetchMirrorObjects(ctx, git, oids, pooled, allTrees); err != nil {
			return err
		}
		asked.Store(true)
		return nil
	})
}

// fetchMirrorObjects is fetchPooled into the blobless mirror git is of. The
// span of the mirror's hold records what it asked for (gitBlobFetch).
func (repo *RemoteGitRepository) fetchMirrorObjects(
	ctx context.Context,
	git *gitutil.GitCLI,
	own, pooled []string,
	trees map[string][]string,
) error {
	counts, err := fetchPooled(ctx, own, pooled, trees,
		func(oids []string) ([]string, error) { return gitMissingObjects(ctx, git, oids) },
		func(ids []string, withTrees bool) error {
			return repo.fetchBlobs(ctx, git, strings.NewReader(strings.Join(ids, "\n")+"\n"), withTrees)
		})
	// The IDs go to git on its stdin, so no command's span shows how many
	// were asked for.
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("dagger.git.sparse.selected_objects", counts.selected),
		attribute.Int("dagger.git.sparse.missing_objects", counts.missing),
		attribute.Int("dagger.git.sparse.pooled_objects", counts.pooled),
		attribute.IntSlice("dagger.git.sparse.requested_objects", counts.requests),
		attribute.Int("dagger.git.sparse.requested_trees", counts.trees),
	)
	if err != nil {
		return fmt.Errorf("fetch file contents: %w", err)
	}
	return nil
}

// fetchPooled fetches whatever own and pooled, the objects other readers are
// waiting for, lack, in one request, which asks for one of trees in place of its
// files where that costs less (chooseGitTrees). If that fails, it fetches own's
// alone, by their IDs, so that neither another reader's objects, which may be
// gone from the remote, nor a remote that gives no tree can fail this read;
// another reader asks for its own again when it holds the mirror.
func fetchPooled(
	ctx context.Context,
	own, pooled []string,
	trees map[string][]string,
	missing func([]string) ([]string, error),
	fetch func(ids []string, withTrees bool) error,
) (counts gitBlobFetch, _ error) {
	isOwn := make(map[string]bool, len(own))
	for _, oid := range own {
		isOwn[oid] = true
	}
	counts.selected = len(isOwn)
	absent, err := missing(slices.Concat(pooled, own, slices.Collect(maps.Keys(trees))))
	if err != nil {
		return counts, err
	}
	var lacking []string
	noTree := map[string]bool{}
	for _, id := range absent {
		if _, isTree := trees[id]; isTree {
			noTree[id] = true
		} else {
			lacking = append(lacking, id)
		}
	}
	if len(lacking) == 0 {
		return counts, nil
	}
	for _, oid := range lacking {
		if isOwn[oid] {
			counts.missing++
		}
	}
	others := len(lacking) - counts.missing
	picked, rest := chooseGitTrees(lacking, trees, func(id string) bool { return !noTree[id] })
	request := slices.Concat(picked, rest)
	counts.requests = []int{len(request)}
	counts.trees = len(picked)
	err = fetch(request, len(picked) > 0)
	if err == nil {
		counts.pooled = others
		return counts, nil
	}
	slog.WarnContext(ctx, "fetching file contents failed; fetching this read's own by their IDs",
		"objects", len(request), "trees", len(picked), "error", err)
	lacking, err = missing(own)
	if err != nil || len(lacking) == 0 {
		return counts, err
	}
	counts.requests = append(counts.requests, len(lacking))
	return counts, fetch(lacking, false)
}

// gitMissingObjects returns which of oids the mirror doesn't hold, without
// fetching any of them.
func gitMissingObjects(ctx context.Context, git *gitutil.GitCLI, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	oids = slices.Clone(oids)
	slices.Sort(oids)
	oids = slices.Compact(oids)
	out, err := git.New(gitutil.WithEnv("GIT_NO_LAZY_FETCH=1")).RunWithStdin(ctx, strings.NewReader(strings.Join(oids, "\n")+"\n"), "cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, fmt.Errorf("check objects: %w", err)
	}
	var missing []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if oid, ok := strings.CutSuffix(line, " missing"); ok {
			missing = append(missing, oid)
		}
	}
	return missing, nil
}
