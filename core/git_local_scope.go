package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/gitutil"
)

// A scoped repository is the repository of a local checkout that holds the
// trees of HEAD and of a few named commits, and none of their history (see
// Host.__gitTrees). Reading the trees of those commits needs nothing more, but
// any other read of the history would find a two-commit repository and answer
// from it: a tag listing without the tags, a log that ends at HEAD, a commit
// that is not there.
//
// So a scoped repository never answers a read of the history from its own
// storage. It reads the history from the complete repository of the checkout of
// the session that reads it, when a read first needs it. Reads of the trees of
// HEAD and of the named commits do not.
//
// The scoped repository is the same in every session that has the same commits:
// it names no checkout, so that a result made from it by one session is
// shared with another, as results of repositories that hold no history are.
// Its tags are not part of that sharing (see localRepositoryDigestInputs).

// partialHistory reports whether the repository's own storage lacks history
// that a read of it may need: an owned shallow clone (HistorySource), whose
// history the remote it derived from holds, or a scoped repository (Scoped),
// whose history the checkout holds.
func (repo *LocalGitRepository) partialHistory() bool {
	return repo.HistorySource.Self() != nil || repo.Scoped
}

// scopedSession is the session whose checkout a read of the history of a scoped
// repository is answered from: the one of the nearest client that is not a
// module, which is the client that owns the checkout. A read made by a module
// has no checkout of its own to read it from.
func scopedSession(ctx context.Context) (query *Query, owner *engine.ClientMetadata, _ error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil, err
	}
	owner, err = query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read the history of a scoped repository: %w", err)
	}
	return query, owner, nil
}

// scopedFullHistory returns the repository that holds the whole history of the
// checkout of the session reading it. It is read once per session, on the first
// read of history, from the current workspace of the client that owns the
// session.
//
// The scoped repository is shared by sessions, as its result is, so a complete
// repository read for another session is never used: its client may be gone, and
// its checkout is not this session's. It is kept per session as
// GitRepository.remoteSession keeps the listing of a remote repository.
//
// The checkout may have moved since the scoped repository was read from it. A
// history that no longer holds a commit the scoped repository holds is an
// error, never a reason to answer from the scoped storage.
func (repo *LocalGitRepository) scopedFullHistory(ctx context.Context) (*LocalGitRepository, error) {
	query, owner, err := scopedSession(ctx)
	if err != nil {
		return nil, err
	}
	return repo.completeOf(owner.SessionID, func() (*LocalGitRepository, error) {
		return repo.readCheckout(ctx, query, owner)
	})
}

// completeOf returns the complete repository of the checkout of session, which
// load reads the first time the session asks, and again for each other session.
func (repo *LocalGitRepository) completeOf(session string, load func() (*LocalGitRepository, error)) (*LocalGitRepository, error) {
	repo.completeMu.Lock()
	defer repo.completeMu.Unlock()
	if repo.complete != nil && repo.completeSession == session {
		return repo.complete, nil
	}
	complete, err := load()
	if err != nil {
		return nil, err
	}
	repo.complete, repo.completeSession = complete, session
	return complete, nil
}

// readCheckout reads the complete repository of the current workspace of owner,
// and checks that it still holds the commits the scoped repository holds.
func (repo *LocalGitRepository) readCheckout(ctx context.Context, query *Query, owner *engine.ClientMetadata) (*LocalGitRepository, error) {
	ownerCtx := engine.ContextWithClientMetadata(ctx, owner)
	// The schema of the owner holds its workspace, which the schema of a module
	// does not.
	servedDeps, err := query.Server.CurrentServedDeps(ownerCtx)
	if err != nil {
		return nil, fmt.Errorf("read the history of a scoped repository: %w", err)
	}
	srv, err := servedDeps.Schema(ownerCtx)
	if err != nil {
		return nil, fmt.Errorf("read the history of a scoped repository: %w", err)
	}
	var whole dagql.ObjectResult[*GitRepository]
	if err := srv.Select(ownerCtx, srv.Root(), &whole,
		dagql.Selector{Field: "currentWorkspace"},
		dagql.Selector{Field: "git"},
		dagql.Selector{Field: "__repository"},
	); err != nil {
		return nil, fmt.Errorf("read the history of a scoped repository: %w", err)
	}
	complete, ok := whole.Self().Backend.(*LocalGitRepository)
	if !ok || complete.Scoped {
		return nil, fmt.Errorf("read the history of a scoped repository: the checkout's repository is not a complete local repository")
	}

	commits, err := repo.ShallowBoundary(ctx)
	if err != nil {
		return nil, err
	}
	if err := complete.requireCommits(ctx, commits); err != nil {
		return nil, fmt.Errorf("read the history of a scoped repository: the checkout has changed since it was read: %w", err)
	}
	return complete, nil
}

// requireCommits fails unless the repository holds each of the commits.
func (repo *LocalGitRepository) requireCommits(ctx context.Context, commits []string) error {
	if len(commits) == 0 {
		return nil
	}
	return repo.mount(ctx, 0, false, nil, func(ctx context.Context, git *gitutil.GitCLI) error {
		out, err := git.New(gitutil.WithEnv("GIT_NO_LAZY_FETCH=1")).RunWithStdin(
			ctx, strings.NewReader(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if err != nil {
			return err
		}
		held := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if sha, kind, ok := strings.Cut(line, " "); ok && kind == "commit" {
				held[sha] = true
			}
		}
		for _, sha := range commits {
			if !held[sha] {
				return fmt.Errorf("commit %s is gone", sha)
			}
		}
		return nil
	})
}
