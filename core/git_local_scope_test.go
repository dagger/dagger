package core

import (
	"context"
	"strings"
	"testing"

	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func scopedTestListings() (storage, checkout *gitutil.Remote) {
	head := strings.Repeat("a", 40)
	tagged := strings.Repeat("b", 40)
	storage = &gitutil.Remote{
		Refs:    []*gitutil.Ref{{Name: "HEAD", SHA: head}, {Name: "refs/heads/main", SHA: head}},
		Symrefs: map[string]string{"HEAD": "refs/heads/main"},
	}
	checkout = &gitutil.Remote{
		Refs:    append(append([]*gitutil.Ref{}, storage.Refs...), &gitutil.Ref{Name: "refs/tags/v1.0.0", SHA: tagged}),
		Symrefs: storage.Symrefs,
	}
	return storage, checkout
}

// A scoped repository's own storage lists HEAD and nothing else, so the
// listing a resolver reads for any other name is the checkout's.
func TestScopedRepositoryListing(t *testing.T) {
	ctx := context.Background()
	storage, checkout := scopedTestListings()

	scoped := &GitRepository{Backend: &LocalGitRepository{Scoped: true}, Remote: storage}
	require.True(t, scoped.Backend.(*LocalGitRepository).partialHistory())

	got, err := scoped.LoadStorageRemote(ctx)
	require.NoError(t, err)
	require.Same(t, storage, got, "HEAD is listed from the storage")
	_, err = got.Lookup("v1.0.0")
	require.Error(t, err, "the storage holds no tag")

	got, err = scoped.completeRemoteOf("session", func() (*gitutil.Remote, error) { return checkout, nil })
	require.NoError(t, err)
	require.Same(t, checkout, got)
	_, err = got.Lookup("v1.0.0")
	require.NoError(t, err, "the checkout's tags are listed")

	// Any other local repository lists what its storage holds.
	plain := &GitRepository{Backend: &LocalGitRepository{}, Remote: storage}
	require.False(t, plain.Backend.(*LocalGitRepository).partialHistory())
	got, err = plain.LoadRemote(ctx)
	require.NoError(t, err)
	require.Same(t, storage, got)
}

// The result of a scoped repository is shared by sessions, and each session
// answers from its own checkout: the listing and the complete repository read
// for one session are never used for another, whose client may be gone.
func TestScopedRepositoryIsReadPerSession(t *testing.T) {
	storage, checkout := scopedTestListings()
	other := &gitutil.Remote{Refs: checkout.Refs[:2], Symrefs: storage.Symrefs}

	repo := &GitRepository{Backend: &LocalGitRepository{Scoped: true}, Remote: storage}
	reads := 0
	listing := func(remote *gitutil.Remote) func() (*gitutil.Remote, error) {
		return func() (*gitutil.Remote, error) {
			reads++
			return remote, nil
		}
	}

	got, err := repo.completeRemoteOf("a", listing(checkout))
	require.NoError(t, err)
	require.Same(t, checkout, got)
	got, err = repo.completeRemoteOf("a", listing(other))
	require.NoError(t, err)
	require.Same(t, checkout, got, "a session reads its checkout once")
	require.Equal(t, 1, reads)

	got, err = repo.completeRemoteOf("b", listing(other))
	require.NoError(t, err)
	require.Same(t, other, got, "another session reads its own checkout")
	require.Equal(t, 2, reads)
	got, err = repo.completeRemoteOf("a", listing(checkout))
	require.NoError(t, err)
	require.Same(t, checkout, got, "and the first session reads its own again")
	require.Equal(t, 3, reads)

	scoped := &LocalGitRepository{Scoped: true}
	first, second := &LocalGitRepository{}, &LocalGitRepository{}
	repositories := 0
	load := func(repo *LocalGitRepository) func() (*LocalGitRepository, error) {
		return func() (*LocalGitRepository, error) {
			repositories++
			return repo, nil
		}
	}
	got2, err := scoped.completeOf("a", load(first))
	require.NoError(t, err)
	require.Same(t, first, got2)
	got2, err = scoped.completeOf("a", load(second))
	require.NoError(t, err)
	require.Same(t, first, got2, "a session reads its checkout once")
	got2, err = scoped.completeOf("b", load(second))
	require.NoError(t, err)
	require.Same(t, second, got2, "another session never gets the complete repository of the first")
	require.Equal(t, 2, repositories)
}

// A repository pinned at a ref keeps the HEAD it was pinned at, in the
// checkout's listing too.
func TestScopedRepositoryKeepsPinnedHead(t *testing.T) {
	storage, checkout := scopedTestListings()
	pinned := &gitutil.Ref{Name: "refs/heads/main", SHA: strings.Repeat("c", 40)}
	storage.Head = pinned
	repo := &GitRepository{Backend: &LocalGitRepository{Scoped: true}, Remote: storage}
	got, err := repo.completeRemoteOf("a", func() (*gitutil.Remote, error) { return checkout, nil })
	require.NoError(t, err)
	require.Equal(t, pinned, got.Head)
}
