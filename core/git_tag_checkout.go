package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/util/gitutil"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
)

// A checkout is made without tags, so that what depends on a commit alone stays
// as it is when a tag is made. A tree that is to have them is a copy-on-write
// child of that checkout with the tags of one listing (GitTags) added: the ones
// that point into the history the checkout has.

// taggedGitRefTree is the tree of ref with .git, and with the tags of a listing
// that apply to it.
func taggedGitRefTree(ctx context.Context, srv *dagql.Server, ref dagql.ObjectResult[*GitRef], depth int, listed *JSONValue) (*Directory, error) {
	tags, err := GitTagsFromJSONValue(listed)
	if err != nil {
		return nil, err
	}
	if ref, err = sessionGitRef(ctx, srv, ref, GitTreeShape{Depth: depth, Tags: tags}); err != nil {
		return nil, err
	}
	if depth <= 0 {
		return fullGitTree(ctx, srv, ref, tags)
	}
	repo := ref.Self().Repo.Self()
	checkout, err := ref.Self().Backend.Tree(ctx, srv, false, depth, false, repo.Remotes, repo.UpstreamRemote)
	if err != nil {
		return nil, err
	}
	return withGitTags(ctx, checkout, repo, ref.Self().Ref, tags)
}

// sessionGitRef is ref in the repository that its tree is read from
// (sessionGitRepository).
func sessionGitRef(ctx context.Context, srv *dagql.Server, ref dagql.ObjectResult[*GitRef], shape GitTreeShape) (dagql.ObjectResult[*GitRef], error) {
	repo, err := sessionGitRepository(ctx, ref.Self().Repo, ref.Self().Ref, shape)
	if err != nil || repo.Self() == ref.Self().Repo.Self() {
		return ref, err
	}
	err = srv.Select(ctx, repo, &ref, dagql.Selector{Field: "__resolvedRef", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.String(ref.Self().Ref.Name)},
		{Name: "commit", Value: dagql.String(ref.Self().Ref.SHA)},
	}})
	return ref, err
}

// fullGitTree is the tree of ref with its full history, and with those of tags
// that apply to it. The history is large, so the ref's one checkout of it serves
// all such trees.
func fullGitTree(ctx context.Context, srv *dagql.Server, ref dagql.ObjectResult[*GitRef], tags GitTags) (*Directory, error) {
	var full dagql.ObjectResult[*Directory]
	if err := srv.Select(ctx, ref, &full, dagql.Selector{Field: "__fullCheckout"}); err != nil {
		return nil, err
	}
	snapshot, err := full.Self().Snapshot.GetOrEval(ctx, full.Result)
	if err != nil {
		return nil, err
	}
	tagged, err := addGitTags(ctx, snapshot, ref.Self().Repo.Self(), ref.Self().Ref, tags)
	if err != nil || tagged != nil {
		return tagged, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	same, err := query.SnapshotManager().GetBySnapshotID(ctx, snapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
	if err != nil {
		return nil, err
	}
	return newGitCheckoutDirectory(query, same), nil
}

// taggedGitCommitTree is the tree of commit with .git, and with the tags of a
// listing that apply to it.
func taggedGitCommitTree(ctx context.Context, srv *dagql.Server, commit dagql.ObjectResult[*GitCommit], depth int, listed *JSONValue) (*Directory, error) {
	tags, err := GitTagsFromJSONValue(listed)
	if err != nil {
		return nil, err
	}
	repo, err := sessionGitRepository(ctx, commit.Self().Repo, commit.Self().Ref, GitTreeShape{Depth: depth, Tags: tags})
	if err != nil {
		return nil, err
	}
	if repo.Self() != commit.Self().Repo.Self() {
		if err := srv.Select(ctx, repo, &commit, dagql.Selector{Field: "commit", Args: []dagql.NamedInput{
			{Name: "id", Value: dagql.String(commit.Self().Ref.SHA)},
		}}); err != nil {
			return nil, err
		}
	}
	if depth <= 0 {
		return fullGitCommitTree(ctx, srv, commit, tags)
	}
	checkout, err := commit.Self().Tree(ctx, srv, false, depth)
	if err != nil {
		return nil, err
	}
	return withGitTags(ctx, checkout, repo.Self(), commit.Self().Ref, tags)
}

// fullGitCommitTree is fullGitTree of a commit, which is a ref without a name.
func fullGitCommitTree(ctx context.Context, srv *dagql.Server, commit dagql.ObjectResult[*GitCommit], tags GitTags) (*Directory, error) {
	// The commit may be one that its remote gives only by the name of a ref.
	if err := commit.Self().prefetch(ctx, 0); err != nil {
		return nil, err
	}
	var ref dagql.ObjectResult[*GitRef]
	if err := srv.Select(ctx, commit.Self().Repo, &ref, dagql.Selector{Field: "__resolvedRef", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.String("")},
		{Name: "commit", Value: dagql.String(commit.Self().Ref.SHA)},
	}}); err != nil {
		return nil, err
	}
	return fullGitTree(ctx, srv, ref, tags)
}

// GitStorageCheckout is the full checkout of ref to make a repository's storage
// of: a pull's, a reset's or a commit's. A checkout has no tags, and a tag that
// only ref's own storage has would be lost with it, so those are added. A
// remote's aren't. They are found in the remote, which storage derived from it
// keeps (LocalGitRepository.Upstream), and don't change what is stored.
func GitStorageCheckout(ctx context.Context, srv *dagql.Server, ref dagql.ObjectResult[*GitRef]) (checkout dagql.ObjectResult[*Directory], _ error) {
	if _, ok := ref.Self().Repo.Self().Backend.(*LocalGitRepository); !ok {
		err := srv.Select(ctx, ref, &checkout, dagql.Selector{Field: "__fullCheckout"})
		return checkout, err
	}
	var tags dagql.ObjectResult[*JSONValue]
	if err := srv.Select(ctx, ref.Self().Repo, &tags, dagql.Selector{Field: "__tagSnapshot", Args: []dagql.NamedInput{
		{Name: "upstream", Value: dagql.NewBoolean(false)},
	}}); err != nil {
		return checkout, err
	}
	id, err := tags.ID()
	if err != nil {
		return checkout, err
	}
	err = srv.Select(ctx, ref, &checkout, dagql.Selector{Field: "__taggedCheckout", Args: []dagql.NamedInput{
		{Name: "tags", Value: dagql.NewID[*JSONValue](id)},
	}})
	return checkout, err
}

// withGitTags replaces checkout by one that has the tags which apply to it. It
// takes over checkout.
func withGitTags(ctx context.Context, checkout *Directory, repo *GitRepository, ref *gitutil.Ref, tags GitTags) (*Directory, error) {
	_, snapshot, err := directoryOutput(checkout)
	if err != nil {
		return nil, errors.Join(err, checkout.OnRelease(context.WithoutCancel(ctx)))
	}
	tagged, err := addGitTags(ctx, snapshot, repo, ref, tags)
	if err == nil && tagged == nil {
		return checkout, nil
	}
	if releaseErr := checkout.OnRelease(context.WithoutCancel(ctx)); releaseErr != nil {
		err = errors.Join(err, releaseErr)
		if tagged != nil {
			err = errors.Join(err, tagged.OnRelease(context.WithoutCancel(ctx)))
		}
	}
	if err != nil {
		return nil, err
	}
	return tagged, nil
}

func newGitCheckoutDirectory(query *Query, snapshot bkcache.ImmutableRef) *Directory {
	dir := &Directory{
		Platform: query.Platform(),
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
	}
	dir.SetPath("/")
	dir.SetSnapshot(snapshot)
	return dir
}

// addGitTags returns a child of checkout, the snapshot of a checkout of ref at
// its root, that has the tags which apply to it, or nil when none does. The tag
// that ref itself names is no exception: the ref can be pinned at a commit that
// its name has left, and the listing then has the name elsewhere, or not at all.
func addGitTags(ctx context.Context, checkout bkcache.ImmutableRef, repo *GitRepository, ref *gitutil.Ref, tags GitTags) (_ *Directory, rerr error) {
	if len(tags) == 0 {
		return nil, nil
	}
	ctx, span := Tracer(ctx).Start(ctx, "add tags to git checkout", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	child, err := query.SnapshotManager().New(ctx, checkout,
		bkcache.WithRecordType(bkclient.UsageRecordTypeRegular),
		bkcache.WithDescription(fmt.Sprintf("git tags for checkout (%s %s)", ref.Name, ref.SHA)))
	if err != nil {
		return nil, err
	}
	defer func() {
		if child != nil {
			rerr = errors.Join(rerr, child.Release(context.WithoutCancel(ctx)))
		}
	}()
	var added int
	err = MountRef(ctx, child, func(root string, _ *mount.Mount) error {
		git := newConfinedGitCLI(ctx, gitutil.View{}, gitCheckoutAt(root)...)
		apply, err := tags.pointingInto(ctx, git)
		if err != nil {
			return fmt.Errorf("select the tags of commit %s: %w", ref.SHA, err)
		}
		span.SetAttributes(
			attribute.Int("dagger.git.checkout.listed_tags", len(tags)),
			attribute.Int("dagger.git.checkout.tags", len(apply)),
		)
		added = len(apply)
		if added == 0 {
			return nil
		}
		return apply.writeTo(ctx, root, git, func(missing GitTags) error {
			return repo.fetchTagObjects(ctx, root, missing)
		})
	})
	if err != nil || added == 0 {
		return nil, err
	}
	snapshot, err := child.Commit(ctx)
	if err != nil {
		return nil, err
	}
	child = nil
	return newGitCheckoutDirectory(query, snapshot), nil
}

// gitCheckoutAt is the options of a client that works in the checkout at root,
// which a confined one is let into.
func gitCheckoutAt(root string) []gitutil.Option {
	return []gitutil.Option{
		gitutil.WithDir(root),
		gitutil.WithWorkTree(root),
		gitutil.WithGitDir(filepath.Join(root, ".git")),
		gitutil.WithViewReadWrite(root),
	}
}

// pointingInto selects the tags that point into the history of git's HEAD, as
// far as the repository has it: a shallow one ends at its boundary. That the
// repository has an object doesn't say so, since a copy-on-write checkout keeps
// objects that its HEAD doesn't reach (see cowGitCheckout).
func (tags GitTags) pointingInto(ctx context.Context, git *gitutil.GitCLI) (GitTags, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	targets := make([]string, len(tags))
	for i, tag := range tags {
		targets[i] = tag.Peeled
	}
	out, err := git.RunWithStdin(ctx, strings.NewReader(strings.Join(targets, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	// Walking the history is only worth it for a target that is there at all,
	// and walking its trees and files for one that is no commit.
	history := []string{"rev-list", "HEAD"}
	reached := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		switch oid, kind, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " "); kind {
		case "missing":
		case "tree", "blob":
			history = []string{"rev-list", "--objects", "--no-object-names", "HEAD"}
			reached[oid] = false
		default:
			reached[oid] = false
		}
	}
	if len(reached) == 0 {
		return nil, nil
	}
	out, err = git.Run(ctx, history...)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(out)) {
		oid := strings.TrimSuffix(line, "\n")
		if _, wanted := reached[oid]; wanted {
			reached[oid] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(tags), func(tag GitTag) bool { return !reached[tag.Peeled] }), nil
}

// writeTo adds the tags to the checkout at root, which has what they point at.
// fetch brings it the tag objects that it lacks. Files that this doesn't write
// keep their times, so that none is copied up into the checkout's layer.
func (tags GitTags) writeTo(ctx context.Context, root string, git *gitutil.GitCLI, fetch func(GitTags) error) error {
	gitDir := filepath.Join(root, ".git")
	packDir := filepath.Join(gitDir, "objects", "pack")
	inherited, err := readDirNames(packDir)
	if err != nil {
		return err
	}
	missing, err := tags.withoutObject(ctx, git)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		if err := fetch(missing); err != nil {
			return err
		}
		if missing, err = missing.withoutObject(ctx, git); err != nil {
			return err
		}
		if len(missing) > 0 {
			return fmt.Errorf("tag %s pointed at %s when the repository's tags were listed, and the repository no longer has that object", missing[0].Name, missing[0].Object)
		}
	}
	var updates strings.Builder
	for _, tag := range tags {
		fmt.Fprintf(&updates, "update %s %s\n", tag.Name, tag.Object)
	}
	if _, err := git.RunWithStdin(ctx, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
		return fmt.Errorf("write tags: %w", err)
	}

	written := []string{gitDir, filepath.Join(gitDir, "objects"), packDir, filepath.Join(gitDir, "refs")}
	packs, err := readDirNames(packDir)
	if err != nil {
		return err
	}
	for name := range packs {
		if !inherited[name] {
			written = append(written, filepath.Join(packDir, name))
		}
	}
	for _, path := range written {
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, gitCheckoutTimes(), unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("normalize the time of %s: %w", path, err)
		}
	}
	return normalizeGitCheckoutTimes(ctx, filepath.Join(gitDir, "refs", "tags"), "", nil)
}

// withoutObject returns the tags whose object git's repository lacks.
func (tags GitTags) withoutObject(ctx context.Context, git *gitutil.GitCLI) (GitTags, error) {
	objects := make([]string, len(tags))
	for i, tag := range tags {
		objects[i] = tag.Object
	}
	present, err := gitObjectsPresent(ctx, git, objects)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(tags), func(tag GitTag) bool { return present[tag.Object] }), nil
}

func readDirNames(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	return names, nil
}

// fetchTagObjects copies the tag objects of tags into the checkout at root,
// which already has what they point at. Owned storage has its own tags, and the
// remote behind it the others. A tag that neither has is left to the caller.
func (repo *GitRepository) fetchTagObjects(ctx context.Context, root string, tags GitTags) error {
	switch backend := repo.Backend.(type) {
	case *RemoteGitRepository:
		return backend.fetchTagObjects(ctx, root, tags)
	case *LocalGitRepository:
		listed := backend
		if backend.Scoped {
			// The storage of a scoped repository holds none of the checkout's
			// tags (see GitRepository.LoadRemote).
			var err error
			if listed, err = backend.fullHistory(ctx); err != nil {
				return err
			}
		}
		var rest GitTags
		err := listed.mount(ctx, 0, false, nil, func(ctx context.Context, source *gitutil.GitCLI) error {
			var err error
			if rest, err = tags.withoutObject(ctx, source); err != nil {
				return err
			}
			stored := slices.DeleteFunc(slices.Clone(tags), func(tag GitTag) bool { return slices.Contains(rest, tag) })
			if len(stored) == 0 {
				return nil
			}
			sourceURL, err := source.URL(ctx)
			if err != nil {
				return err
			}
			return copyGitTagObjects(ctx, source.New(gitCheckoutAt(root)...), sourceURL, stored)
		})
		if err != nil {
			return fmt.Errorf("copy tags of the repository: %w", err)
		}
		if upstream := backend.Upstream.Self(); len(rest) > 0 && upstream != nil {
			return upstream.fetchTagObjects(ctx, root, rest)
		}
		return nil
	default:
		return fmt.Errorf("fetch tags: unsupported git repository %T", repo.Backend)
	}
}

// fetchTagObjects takes the tag objects by way of the repository's mirror, which
// keeps them for other checkouts. The mirror usually has the history that they
// point into, so the remote sends nothing else. The checkout can't be fetched
// into directly: it is mounted for the engine alone, and what talks to a remote
// runs without the engine's mounts (see setupGitExecNamespace).
func (repo *RemoteGitRepository) fetchTagObjects(ctx context.Context, root string, tags GitTags) error {
	return repo.mountFetched(ctx, 0, nil, func(ctx context.Context, mirror *gitutil.GitCLI, _ *gitMirrorFetch) error {
		missing, err := tags.withoutObject(ctx, mirror)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			err := repo.withFetch(ctx, mirror, func(ctx context.Context, git *gitutil.GitCLI) error {
				return fetchGitTagObjects(ctx, git, []string{"fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules"}, repo.URL.Remote(), missing)
			})
			if err != nil {
				return fmt.Errorf("fetch tags of %s: %w", repo.URL.RedactedRemote(), err)
			}
			if missing, err = missing.withoutObject(ctx, mirror); err != nil {
				return err
			}
		}
		fetched := slices.DeleteFunc(slices.Clone(tags), func(tag GitTag) bool { return slices.Contains(missing, tag) })
		if len(fetched) == 0 {
			return nil
		}
		url, err := mirror.URL(ctx)
		if err != nil {
			return err
		}
		checkout := newConfinedGitCLI(ctx, gitutil.View{ReadOnly: mirror.Paths()}, gitCheckoutAt(root)...)
		return copyGitTagObjects(ctx, checkout, url, fetched)
	})
}

// copyGitTagObjects brings tag objects from the engine's repository at url into
// a checkout.
func copyGitTagObjects(ctx context.Context, checkout *gitutil.GitCLI, url string, tags GitTags) error {
	return fetchGitTagObjects(ctx, gitCheckoutFetcher(checkout), gitCheckoutFetchArgs(), url, tags)
}

// fetchGitTagObjects fetches tag objects by ID, or by name from a remote that
// serves no object by its ID. The name may have moved since it was listed, so
// that the tag's object has arrived is for the caller to check. fetchArgs is the
// command, without the repository and refspecs.
func fetchGitTagObjects(ctx context.Context, git *gitutil.GitCLI, fetchArgs []string, url string, tags GitTags) error {
	fetch := func(wanted func(GitTag) string) error {
		var refspecs strings.Builder
		for _, tag := range tags {
			refspecs.WriteString(wanted(tag) + "\n")
		}
		_, err := git.RunWithStdin(ctx, strings.NewReader(refspecs.String()), append(slices.Clone(fetchArgs), "--stdin", url)...)
		return err
	}
	err := fetch(func(tag GitTag) string { return tag.Object })
	if errors.Is(err, gitutil.ErrSHAFetchUnsupported) || errors.Is(err, gitutil.ErrCommitNotFound) {
		if namedErr := fetch(func(tag GitTag) string { return tag.Name }); namedErr != nil {
			return fmt.Errorf("fetch by object ID failed: %w; fetch by name failed: %w", err, namedErr)
		}
		return nil
	}
	return err
}

// gitCheckoutFetcher is git for a fetch into a copy-on-write child of a
// checkout. Every received pack stays whole (index-pack never rewrites existing
// objects; unpacking loose ones could freshen an inherited pack and copy it up),
// and nothing is repacked and no graph written.
func gitCheckoutFetcher(git *gitutil.GitCLI) *gitutil.GitCLI {
	return git.New(gitutil.WithArgs(
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "fetch.unpackLimit=1",
		"-c", "transfer.unpackLimit=1",
		"-c", "fetch.writeCommitGraph=false",
	))
}

// gitCheckoutFetchArgs is the command of such a fetch, without the repository
// and refspecs. It negotiates from HEAD: a checkout's HEAD is usually detached,
// and fetch otherwise only offers refs as common history, so it would receive
// almost everything again.
func gitCheckoutFetchArgs() []string {
	return []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--negotiation-tip=HEAD"}
}
