package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql"
)

// LiveGitCheckout is the checkout on a client's host that a repository was read
// from without its working tree. The repository's Directory is then the
// checkout's .git alone, which every read of its refs, commits and trees is
// answered from. What is uncommitted is read from the host when something first
// asks for it.
//
// What is uncommitted differs from one reader to the next whatever the refs
// say, so a ref or commit of such a repository is identified by whose view of
// the checkout it was read in (see DigestInputs), and is never shared beyond it.
type LiveGitCheckout struct {
	// Git is the Git state of the workspace whose checkout it is. Its
	// WorkspaceGit.__repository holds the working tree.
	Git dagql.ObjectResult[*WorkspaceGit]
	// SessionID and ClientID name the client that owns the checkout, and Epoch
	// is its read epoch (WorkspaceReadEpoch): the uncommitted changes are read
	// once in each.
	SessionID string
	ClientID  string
	Epoch     string
	// StateDigest is the state of the checkout's refs that Directory is of
	// (see Host.__gitDir), and HeadSHA the commit that was checked out in it.
	StateDigest string
	HeadSHA     string
}

func (checkout *LiveGitCheckout) validate() error {
	if checkout.Git.Self() == nil || checkout.Git.Self().Workspace.Self() == nil {
		return fmt.Errorf("live git checkout: missing workspace")
	}
	if checkout.ClientID == "" || checkout.StateDigest == "" || !IsFullGitSHA(checkout.HeadSHA) {
		return fmt.Errorf("live git checkout: expected its client, state and complete HEAD commit")
	}
	return nil
}

// DigestInputs is what a ref or commit of the checkout's repository is
// identified by besides its name, SHA and remotes: the refs of the checkout, and
// the view that what is uncommitted in it is read in. A view is of one read
// epoch of one client, at one path, with the workspace's own edits on top.
func (checkout *LiveGitCheckout) DigestInputs(ctx context.Context, digests dagql.InputDigests) ([]string, error) {
	ws := checkout.Git.Self().Workspace.Self()
	inputs := []string{
		"liveCheckout",
		checkout.SessionID, checkout.ClientID, ws.HostPath(), checkout.Epoch,
		checkout.StateDigest,
	}
	if changes, ok := ws.OverlayChanges(); ok && changes.Self() != nil {
		edits, err := digests.Of(ctx, changes)
		if err != nil {
			return nil, fmt.Errorf("edits of the workspace: %w", err)
		}
		inputs = append(inputs, "edits", edits.String())
	}
	return inputs, nil
}

// worktreeRepository is the checkout's repository with its working tree, for a
// read that combines the two. The host's checkout may have moved since its refs
// were read, and changes relative to another commit say nothing of this one: a
// read that would combine them fails.
func (checkout *LiveGitCheckout) worktreeRepository(ctx context.Context) (repo dagql.ObjectResult[*GitRepository], _ error) {
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return repo, err
	}
	if err := srv.Select(ctx, checkout.Git, &repo, dagql.Selector{Field: "__repository"}); err != nil {
		return repo, fmt.Errorf("read the working tree of the checkout: %w", err)
	}
	remote, err := repo.Self().LoadStorageRemote(ctx)
	if err != nil {
		return repo, err
	}
	head, err := remote.Lookup("HEAD")
	if err != nil {
		return repo, fmt.Errorf("read the HEAD of the checkout: %w", err)
	}
	if head.SHA != checkout.HeadSHA {
		return repo, fmt.Errorf("the checkout at %s moved from commit %s to %s after its HEAD was read, so its uncommitted changes are no longer those of the commit that was read",
			checkout.Git.Self().Workspace.Self().HostPath(), checkout.HeadSHA, head.SHA)
	}
	return repo, nil
}

// WorktreeRepository returns the repository that holds repo's working tree: the
// checkout's, for one read without it (see LiveGitCheckout), and nothing for any
// other, which holds its own.
func (repo *LocalGitRepository) WorktreeRepository(ctx context.Context) (whole dagql.ObjectResult[*GitRepository], _ error) {
	if repo.Checkout == nil {
		return whole, nil
	}
	return repo.Checkout.worktreeRepository(ctx)
}
