package core

import (
	"context"
	"strings"
	"testing"

	gitsession "github.com/dagger/dagger/engine/session/git"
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

	got, err = scoped.completeRemoteOf(scopedOwner{session: "s", client: "a"}, func() (*gitutil.Remote, error) { return checkout, nil })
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

// The result of a scoped repository is shared by sessions, and each owner of a
// checkout answers from its own: the listing and the complete repository read
// for one owner are never used for another, whose client may be gone, or which
// may be another client of the same session with a checkout of its own.
func TestScopedRepositoryIsReadPerOwner(t *testing.T) {
	storage, checkout := scopedTestListings()
	other := &gitutil.Remote{Refs: checkout.Refs[:2], Symrefs: storage.Symrefs}
	a := scopedOwner{session: "s1", client: "a"}
	sameSession := scopedOwner{session: "s1", client: "b"}
	otherSession := scopedOwner{session: "s2", client: "a"}

	repo := &GitRepository{Backend: &LocalGitRepository{Scoped: true}, Remote: storage}
	reads := 0
	listing := func(remote *gitutil.Remote) func() (*gitutil.Remote, error) {
		return func() (*gitutil.Remote, error) {
			reads++
			return remote, nil
		}
	}

	got, err := repo.completeRemoteOf(a, listing(checkout))
	require.NoError(t, err)
	require.Same(t, checkout, got)
	got, err = repo.completeRemoteOf(a, listing(other))
	require.NoError(t, err)
	require.Same(t, checkout, got, "an owner reads its checkout once")
	require.Equal(t, 1, reads)

	got, err = repo.completeRemoteOf(sameSession, listing(other))
	require.NoError(t, err)
	require.Same(t, other, got, "another client of the same session reads its own checkout")
	require.Equal(t, 2, reads)
	got, err = repo.completeRemoteOf(otherSession, listing(checkout))
	require.NoError(t, err)
	require.Same(t, checkout, got, "so does the same client of another session")
	require.Equal(t, 3, reads)
	got, err = repo.completeRemoteOf(a, listing(checkout))
	require.NoError(t, err)
	require.Same(t, checkout, got)
	require.Equal(t, 4, reads, "and the first owner reads its own again")

	scoped := &LocalGitRepository{Scoped: true}
	first, second, third := &LocalGitRepository{}, &LocalGitRepository{}, &LocalGitRepository{}
	repositories := 0
	load := func(repo *LocalGitRepository) func() (*LocalGitRepository, error) {
		return func() (*LocalGitRepository, error) {
			repositories++
			return repo, nil
		}
	}
	got2, err := scoped.completeOf(a, load(first))
	require.NoError(t, err)
	require.Same(t, first, got2)
	got2, err = scoped.completeOf(a, load(second))
	require.NoError(t, err)
	require.Same(t, first, got2, "an owner reads its checkout once")
	got2, err = scoped.completeOf(sameSession, load(second))
	require.NoError(t, err)
	require.Same(t, second, got2, "another client of the same session never gets the complete repository of the first")
	got2, err = scoped.completeOf(otherSession, load(third))
	require.NoError(t, err)
	require.Same(t, third, got2, "nor does another session")
	require.Equal(t, 3, repositories)
}

// A repository pinned at a ref keeps the HEAD it was pinned at, in the
// checkout's listing too.
func TestScopedRepositoryKeepsPinnedHead(t *testing.T) {
	storage, checkout := scopedTestListings()
	pinned := &gitutil.Ref{Name: "refs/heads/main", SHA: strings.Repeat("c", 40)}
	storage.Head = pinned
	repo := &GitRepository{Backend: &LocalGitRepository{Scoped: true}, Remote: storage}
	got, err := repo.completeRemoteOf(scopedOwner{session: "s", client: "a"}, func() (*gitutil.Remote, error) { return checkout, nil })
	require.NoError(t, err)
	require.Equal(t, pinned, got.Head)
}

// The digest of the history of a checkout is of what it is, not of how the
// client listed it, and it differs with every part of it.
func TestCheckoutHistoryDigest(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	v1 := &gitsession.CheckoutRef{Name: "refs/tags/v1", Sha: sha("a")}
	v2 := &gitsession.CheckoutRef{Name: "refs/tags/v2", Sha: sha("b")}
	tags := []*gitsession.CheckoutRef{v1, v2}

	base := checkoutHistoryDigest([]string{sha("c"), sha("d")}, tags)
	require.Equal(t, base, checkoutHistoryDigest([]string{sha("d"), sha("c")}, []*gitsession.CheckoutRef{v2, v1}), "in any order")
	require.Equal(t, base, checkoutHistoryDigest([]string{sha("c"), sha("d")}, tags), "and again")

	for name, other := range map[string]string{
		"no history":    string(checkoutHistoryDigest(nil, nil)),
		"deepened":      string(checkoutHistoryDigest([]string{sha("c")}, tags)),
		"cut elsewhere": string(checkoutHistoryDigest([]string{sha("c"), sha("e")}, tags)),
		"a tag less":    string(checkoutHistoryDigest([]string{sha("c"), sha("d")}, tags[:1])),
		"a tag moved":   string(checkoutHistoryDigest([]string{sha("c"), sha("d")}, []*gitsession.CheckoutRef{v1, {Name: v2.Name, Sha: sha("c")}})),
		"a tag renamed": string(checkoutHistoryDigest([]string{sha("c"), sha("d")}, []*gitsession.CheckoutRef{v1, {Name: "refs/tags/v3", Sha: v2.Sha}})),
	} {
		require.NotEqual(t, string(base), other, name)
	}
}
