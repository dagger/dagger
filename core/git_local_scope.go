package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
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
// The scoped repository is the same in every session that has the same commits
// and the same history around them: it names no checkout, so that a result made
// from it by one session is shared with another, as results of repositories
// that hold no history are. The history around them is the checkout's tags and,
// for a shallow clone, where its history is cut (see checkoutHistoryDigest).

// partialHistory reports whether the repository's own storage lacks history
// that a read of it may need: an owned shallow clone (HistorySource), whose
// history the remote it derived from holds, or a scoped repository (Scoped),
// whose history the checkout holds.
func (repo *LocalGitRepository) partialHistory() bool {
	return repo.HistorySource.Self() != nil || repo.Scoped
}

// scopedOwner names a checkout's owner: the client that reads it. A session
// alone does not name one, as the clients of a session can have checkouts of
// their own: each privileged nested exec of a caller is a client of the
// caller's session.
type scopedOwner struct {
	session string
	client  string
}

func ownerOf(md *engine.ClientMetadata) scopedOwner {
	return scopedOwner{session: md.SessionID, client: md.ClientID}
}

// scopedSession is the client whose checkout a read of the history of a scoped
// repository is answered from: the nearest client that is not a module, which
// is the client that owns the checkout. A read made by a module has no checkout
// of its own to read it from.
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
// checkout of the client reading it. It is read once per client, on the first
// read of history, from the current workspace of the client that owns the
// checkout.
//
// The scoped repository is shared by sessions, as its result is, so a complete
// repository read for another owner is never used: its client may be gone, and
// its checkout is not this one's. It is kept for the owner that read it as
// GitRepository.remoteSession keeps the listing of a remote repository for the
// session that read it, and the owner is the client rather than the session,
// because the clients of one session can have checkouts of their own.
//
// The checkout may have moved since the scoped repository was read from it. A
// history that no longer holds a commit the scoped repository holds is an
// error, never a reason to answer from the scoped storage (see readCheckout for
// the repository of a committed checkout, which no one commit identifies).
func (repo *LocalGitRepository) scopedFullHistory(ctx context.Context) (*LocalGitRepository, error) {
	query, owner, err := scopedSession(ctx)
	if err != nil {
		return nil, err
	}
	return repo.completeOf(ownerOf(owner), func() (*LocalGitRepository, error) {
		return repo.readCheckout(ctx, query, owner)
	})
}

// completeOf returns the complete repository of the checkout of owner, which
// load reads the first time the owner asks, and again for each other owner.
func (repo *LocalGitRepository) completeOf(owner scopedOwner, load func() (*LocalGitRepository, error)) (*LocalGitRepository, error) {
	repo.completeMu.Lock()
	defer repo.completeMu.Unlock()
	if repo.complete != nil && repo.completeOwner == owner {
		return repo.complete, nil
	}
	complete, err := load()
	if err != nil {
		return nil, err
	}
	repo.complete, repo.completeOwner = complete, owner
	return complete, nil
}

// readCheckout reads the complete repository of the current workspace of owner,
// and checks that it still holds the commits the scoped repository holds.
//
// The repository of a committed checkout is not checked. It is shared by the
// checkouts at any HEAD (see CommittedCheckout), and a read of it names the
// commit it reads, so the commits its storage holds besides that one are those
// of the checkout it was first read from: HEAD there, replaced since, says
// nothing of a read of the base. A checkout that lacks the commit a read names
// fails that read.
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

	if repo.CommittedCheckout {
		return complete, nil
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

// gitCheckoutHistoryKey is the configuration entry of a scoped repository that
// holds checkoutHistoryDigest.
const gitCheckoutHistoryKey = "dagger.checkoutHistory"

// checkoutHistoryDigest identifies the history of a checkout that a scoped
// repository leaves out and that a ref or commit of the checkout is identified
// by: its tags, and where it is cut when it is a shallow clone. These are the
// inputs a repository that holds the whole checkout takes from its own storage
// (see localRepositoryDigestInputs), so a scoped repository and the complete
// one are shared by the same checkouts.
//
// It is a digest, not the lists themselves, because they are long: the thousand
// tags of dagger/dagger are some 75 KB as lines of a name and a SHA, too much
// for one argument of git config.
func checkoutHistoryDigest(shallow []string, tags []*gitsession.CheckoutRef) digest.Digest {
	inputs := make([]string, 0, len(shallow)+len(tags))
	for _, sha := range slices.Sorted(slices.Values(shallow)) {
		inputs = append(inputs, "shallow:"+sha)
	}
	for _, tag := range slices.SortedFunc(slices.Values(tags), func(a, b *gitsession.CheckoutRef) int {
		return strings.Compare(a.Name, b.Name)
	}) {
		// An annotated tag's is the tag object, not only the commit.
		inputs = append(inputs, string((&gitutil.Ref{Name: tag.Name, SHA: tag.Sha}).Digest()))
	}
	return hashutil.HashStrings(inputs...)
}

// writeGitCheckoutHistory records history in the git directory at root, in the
// configuration entry of its repository.
func writeGitCheckoutHistory(ctx context.Context, root string, history digest.Digest) error {
	if _, err := gitutil.NewEngineGitCLI(gitutil.WithDir(root)).Run(ctx, "config", gitCheckoutHistoryKey, history.String()); err != nil {
		return fmt.Errorf("record the history of the checkout: %w", err)
	}
	// As a repository's configuration is when its remotes are written: the time
	// of the file is part of the directory.
	config := filepath.Join(root, ".git", "config")
	return os.Chtimes(config, gitCheckoutTime, gitCheckoutTime)
}

// CheckoutHistory is the checkoutHistoryDigest the scoped repository was read
// with, read once: Directory doesn't change. A scoped repository without it was
// not made by the engine, and is an error: its identity would leave the tags
// and the cut of the history out.
func (repo *LocalGitRepository) CheckoutHistory(ctx context.Context) (string, error) {
	repo.historyMu.Lock()
	defer repo.historyMu.Unlock()
	if repo.historyLoaded {
		return repo.history, nil
	}
	var history string
	err := repo.mount(ctx, 0, false, nil, func(ctx context.Context, git *gitutil.GitCLI) error {
		out, err := git.Run(ctx, "config", "--get", gitCheckoutHistoryKey)
		if err != nil {
			return fmt.Errorf("read the history of the checkout of a scoped repository: %w", err)
		}
		history = strings.TrimSpace(string(out))
		return nil
	})
	if err != nil {
		return "", err
	}
	repo.history, repo.historyLoaded = history, true
	return history, nil
}
