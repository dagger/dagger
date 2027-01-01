package schema

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

type workspaceWithResetArgs struct {
	Commit string
	Hard   bool `default:"false"`
}

// validate rejects malformed targets before withReset crosses the host
// approval boundary. Whether the target exists is only known once it has
// been resolved against the frozen repository.
func (args workspaceWithResetArgs) validate() error {
	if args.Commit == "" {
		return fmt.Errorf("withReset commit must not be empty")
	}
	if _, err := gitutil.ParseRevision(args.Commit); err != nil {
		return fmt.Errorf("withReset commit: %w", err)
	}
	return nil
}

// withReset crosses the host approval boundary once, like withCommit, then
// returns a composition over a frozen receiver: the reset checkout, with the
// previous working tree overlaid as uncommitted changes unless hard.
func (s *workspaceSchema) withReset(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args workspaceWithResetArgs) (inst dagql.ObjectResult[*core.Workspace], err error) {
	if err := args.validate(); err != nil {
		return inst, err
	}

	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	frozen, err := s.freeze(ctx, parent)
	if err != nil {
		return inst, err
	}
	// Start with the frozen workspace's reachable objects, then materialize
	// the target's reachable history. This validates the target locally and
	// prevents a later reset from recovering orphaned descendant commits.
	var head dagql.ObjectResult[*core.GitRef]
	if err := srv.Select(ctx, frozen, &head, dagql.Selector{Field: "git"}, dagql.Selector{Field: "head"}); err != nil {
		return inst, err
	}
	base, err := core.GitStorageCheckout(ctx, srv, head)
	if err != nil {
		return inst, err
	}
	sha, err := resolveWorkspaceResetTarget(ctx, srv, base, head.Self().Repo, args.Commit)
	if err != nil {
		return inst, err
	}
	if err := requireWorkspaceResetReachable(ctx, srv, base, sha); err != nil {
		return inst, fmt.Errorf("commit %s is not in this workspace's repository: %w", args.Commit, err)
	}
	var dir dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, base, &dir,
		dagql.Selector{Field: "asGit"},
		dagql.Selector{Field: "ref", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString(sha)}}},
		dagql.Selector{Field: "tree", Args: []dagql.NamedInput{{Name: "depth", Value: dagql.NewInt(0)}}},
	); err != nil {
		return inst, fmt.Errorf("commit %s is not in this workspace's repository: %w", args.Commit, err)
	}
	repo, err := gitRepositoryWithContents(ctx, srv, head.Self().Repo, dir)
	if err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, repo, &inst,
		dagql.Selector{Field: "head"},
		dagql.Selector{Field: "asWorkspace", Args: []dagql.NamedInput{
			{Name: "cwd", Value: dagql.NewString(frozen.Self().Cwd)},
		}},
	); err != nil {
		return inst, err
	}

	if !args.Hard {
		// Like git reset --mixed, only HEAD moves: the complete approved
		// working tree is preserved, and diffing it against the target
		// commit's checkout leaves everything since that commit uncommitted.
		// Read the complete frozen source, not git.uncommitted.After: a clean
		// Git-ref workspace represents no changes as scratch -> scratch.
		// Source reads also exclude mounts, which are restored as
		// metadata below rather than becoming uncommitted files.
		root, err := workspaceRootfs(frozen.Self())
		if err != nil {
			return inst, err
		}
		// Directory-backed workspaces can carry .git, unlike Git-ref sources.
		// Keep the target's repository separate from the preserved worktree.
		var workingTree dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, root, &workingTree, dagql.Selector{
			Field: "withoutDirectory", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString(".git")}},
		}); err != nil {
			return inst, err
		}
		var newBase dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, inst, &newBase, dagql.Selector{
			Field: "directory", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString("/")}},
		}); err != nil {
			return inst, err
		}
		baseID, err := newBase.ID()
		if err != nil {
			return inst, err
		}
		var remaining dagql.ObjectResult[*core.Changeset]
		if err := srv.Select(ctx, workingTree, &remaining, dagql.Selector{
			Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](baseID)}},
		}); err != nil {
			return inst, err
		}
		remainingID, err := remaining.ID()
		if err != nil {
			return inst, err
		}
		var overlaid dagql.ObjectResult[*core.Workspace]
		if err := srv.Select(ctx, inst, &overlaid, dagql.Selector{
			Field: "withChanges", Args: []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](remainingID)}},
		}); err != nil {
			return inst, err
		}
		inst = overlaid
	}
	return checkpointWorkspaceMetadataComposition(ctx, srv, inst, frozen.Self(), frozen.Self().SelectedEnv())
}

// requireWorkspaceResetReachable rejects a target the frozen checkout's HEAD
// does not reach. A retained checkout may hold more objects than its history:
// a copy-on-write checkout shares its repository's object database, orphaned
// commits included (see core.cowGitCheckout). Reset semantics are defined by
// history, not by which objects happen to be stored, so a reverted commit
// stays unreachable however the checkout was built.
func requireWorkspaceResetReachable(ctx context.Context, srv *dagql.Server, checkout dagql.ObjectResult[*core.Directory], sha string) error {
	var repo dagql.ObjectResult[*core.GitRepository]
	if err := srv.Select(ctx, checkout, &repo, dagql.Selector{Field: "asGit"}); err != nil {
		return err
	}
	var head, target dagql.ObjectResult[*core.GitRef]
	if err := srv.Select(ctx, repo, &head, dagql.Selector{Field: "head"}); err != nil {
		return err
	}
	if err := srv.Select(ctx, repo, &target, dagql.Selector{Field: "ref", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString(sha)}}}); err != nil {
		return err
	}
	reachable, err := head.Self().Contains(ctx, target.Self())
	if err != nil {
		return err
	}
	if !reachable {
		return fmt.Errorf("not reachable from HEAD %s", head.Self().Ref.SHA)
	}
	return nil
}

// resolveWorkspaceResetTarget resolves a reset target (a commit hash or
// abbreviation, a ref name, or either followed by revision suffixes such as
// HEAD~1) against the frozen checkout's repository, like git reset <commit>.
// repo is the repository the checkout is of.
//
// Only the resolved full hash enters the recorded recipe: named targets would
// otherwise check out that ref (e.g. switching to a branch) instead of moving
// HEAD, and the result must not depend on how the target was spelled.
func resolveWorkspaceResetTarget(ctx context.Context, srv *dagql.Server, checkout dagql.ObjectResult[*core.Directory], repo dagql.ObjectResult[*core.GitRepository], target string) (string, error) {
	if core.IsFullGitSHA(target) {
		return target, nil
	}
	sha, err := resolveWorkspaceResetName(ctx, srv, checkout, repo, target)
	if err != nil {
		return "", fmt.Errorf("resolve %q in this workspace's repository: %w", target, err)
	}
	if !core.IsFullGitSHA(sha) {
		return "", fmt.Errorf("resolve %q in this workspace's repository: unexpected commit %q", target, sha)
	}
	return sha, nil
}

// resolveWorkspaceResetName resolves names in the order GitRepository.ref does:
// HEAD and branches, tags, abbreviated hashes, and then what only the remote
// that repo was derived from has. The checkout says what HEAD, its branch and
// an abbreviation of a commit in its history are. It has no say in tags, which
// are looked up in repo.
func resolveWorkspaceResetName(ctx context.Context, srv *dagql.Server, checkout dagql.ObjectResult[*core.Directory], repo dagql.ObjectResult[*core.GitRepository], target string) (string, error) {
	rev, err := gitutil.ParseRevision(target)
	if err != nil {
		return "", err
	}
	var checkoutRepo dagql.ObjectResult[*core.GitRepository]
	if err := srv.Select(ctx, checkout, &checkoutRepo, dagql.Selector{Field: "asGit"}); err != nil {
		return "", err
	}
	resolve := func(base string) (string, error) {
		var sha dagql.String
		err := srv.Select(ctx, checkoutRepo, &sha,
			dagql.Selector{Field: "ref", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString(base + strings.TrimPrefix(target, rev.Base))}}},
			dagql.Selector{Field: "commitSha"},
		)
		return sha.String(), err
	}

	refs, err := checkoutRepo.Self().LoadRemote(ctx)
	if err != nil {
		return "", err
	}
	// The caller checks that HEAD reaches the commit that a target resolves to.
	// Where that is walked to from a tag, HEAD must reach the tag's commit too: the
	// checkout can hold one that it doesn't (see requireWorkspaceResetReachable),
	// and then only some checkouts of the same HEAD could walk from it.
	resolveTag := func(tag core.GitTag) (string, error) {
		if !rev.HasSuffix() {
			return tag.Peeled, nil
		}
		if err := requireWorkspaceResetReachable(ctx, srv, checkout, tag.Peeled); err != nil {
			return "", fmt.Errorf("commit %s of tag %s: %w", tag.Peeled, strings.TrimPrefix(tag.Name, "refs/tags/"), err)
		}
		return resolve(tag.Peeled)
	}
	var missing *gitutil.RefNotFoundError
	if _, err := refs.Lookup(rev.Base); !errors.As(err, &missing) {
		return resolve(rev.Base)
	}
	tags, _, err := selectGitTags(ctx, srv, repo, false)
	if err != nil {
		return "", err
	}
	if tag, ok := tags.Lookup(rev.Base); ok {
		return resolveTag(tag)
	}
	sha, err := resolve(rev.Base)
	if err == nil || !errors.As(err, &missing) || ownedUpstream(repo.Self()).Self() == nil {
		return sha, err
	}
	if gitutil.IsCommitSHAPrefix(rev.Base) && !errors.Is(err, gitutil.ErrShortSHANotFound) {
		// An ambiguous abbreviation is final, as in GitRepository.ref.
		return "", err
	}
	tags, _, upstreamErr := selectGitTags(ctx, srv, repo, true)
	if upstreamErr != nil {
		return "", fmt.Errorf("%w; %w", err, upstreamErr)
	}
	if tag, ok := tags.Lookup(rev.Base); ok {
		return resolveTag(tag)
	}
	return "", err
}
