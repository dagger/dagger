package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/opencontainers/go-digest"
	"google.golang.org/grpc/connectivity"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	gitsession "github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
)

// LiveGitCheckout is a checkout on a client's host, as its client described it:
// its HEAD, refs and remotes, without the objects they lead to and without the
// working tree. The repository made of it (NewLiveGitRepository) answers for its
// refs from that description. Its objects are packed by the client when a read
// first needs one (GitDir), and what is uncommitted is read from the host when
// something first asks for it (worktreeRepository).
//
// What is uncommitted differs from one reader to the next whatever the refs
// say, so a ref or commit of such a repository is identified by whose view of
// the checkout it was read in (see DigestInputs), and is never shared beyond it.
type LiveGitCheckout struct {
	// Git is the Git state of the workspace whose checkout it is. Its
	// WorkspaceGit.__repository holds the working tree.
	Git dagql.ObjectResult[*WorkspaceGit]
	// SessionID and ClientID name the client that owns the checkout, and Epoch
	// is its read epoch (WorkspaceReadEpoch): the checkout's state and the
	// uncommitted changes are each read once in one.
	SessionID string
	ClientID  string
	Epoch     string
	// Owner is whose checkout it is (HostGitCheckoutOwner). A later session has
	// no record of the client, and reads the checkout through its own client if
	// that is the same owner's.
	Owner string
	// State is the state of the checkout, at a commit.
	State *gitsession.CheckoutMetadata
}

// NewLiveGitRepository returns the repository of a checkout on a client's host.
// It is what the repository of the checkout's packed .git is, before the client
// packs it.
func NewLiveGitRepository(checkout *LiveGitCheckout) (*GitRepository, error) {
	if err := checkout.validate(); err != nil {
		return nil, err
	}
	upstream := checkout.State.UpstreamRemote
	return &GitRepository{
		Backend:        &LocalGitRepository{Checkout: checkout},
		Remote:         checkout.listing(),
		Remotes:        checkoutGitRemotes(checkout.State.Remotes),
		UpstreamRemote: &upstream,
	}, nil
}

func (checkout *LiveGitCheckout) validate() error {
	if checkout.Git.Self() == nil || checkout.Git.Self().Workspace.Self() == nil {
		return fmt.Errorf("live git checkout: missing workspace")
	}
	if checkout.ClientID == "" || checkout.State.GetStateDigest() == "" || !IsFullGitSHA(checkout.State.GetHeadSha()) {
		return fmt.Errorf("live git checkout: expected its client, state and complete HEAD commit")
	}
	return nil
}

// listing is the listing that git ls-remote gives of the repository that a pack
// of the checkout is reconstructed as.
func (checkout *LiveGitCheckout) listing() *gitutil.Remote {
	state := checkout.State
	refs := slices.Clone(state.Refs)
	// A branch checked out outside refs/heads is reconstructed at HEAD (see
	// finishCanonicalGitHead).
	if state.HeadRef != "" && !slices.ContainsFunc(refs, func(ref *gitsession.CheckoutRef) bool { return ref.Name == state.HeadRef }) {
		refs = append(refs, &gitsession.CheckoutRef{Name: state.HeadRef, Sha: state.HeadSha})
	}
	slices.SortFunc(refs, func(a, b *gitsession.CheckoutRef) int { return strings.Compare(a.Name, b.Name) })

	remote := &gitutil.Remote{
		Refs:    []*gitutil.Ref{{Name: "HEAD", SHA: state.HeadSha}},
		Symrefs: map[string]string{},
	}
	if state.HeadRef != "" {
		remote.Symrefs["HEAD"] = state.HeadRef
	}
	for _, ref := range refs {
		remote.Refs = append(remote.Refs, &gitutil.Ref{Name: ref.Name, SHA: ref.Sha})
		if ref.PeeledSha != "" {
			remote.Refs = append(remote.Refs, &gitutil.Ref{Name: ref.Name + "^{}", SHA: ref.PeeledSha})
		}
	}
	return remote
}

type persistedLiveGitCheckout struct {
	GitResultID uint64 `json:"gitResultID"`
	SessionID   string `json:"sessionID,omitempty"`
	ClientID    string `json:"clientID"`
	Epoch       string `json:"epoch,omitempty"`
	Owner       string `json:"owner,omitempty"`
	// State is an encoded CheckoutMetadata message, because the names of its
	// refs need not be UTF-8. The repository's listing is made of it.
	State []byte `json:"state"`
	// Head is the ref that the repository is pinned at, if any (see
	// GitRef.asRepository).
	Head *persistedLiveGitHead `json:"head,omitempty"`
}

type persistedLiveGitHead struct {
	Name []byte `json:"name"`
	SHA  string `json:"sha"`
}

func (checkout *LiveGitCheckout) encodePersisted(enc *dagql.PersistEncodeContext, listing *gitutil.Remote) (*persistedLiveGitCheckout, error) {
	if err := checkout.validate(); err != nil {
		return nil, err
	}
	gitID, err := encodePersistedObjectRef(enc, checkout.Git, "git checkout workspace")
	if err != nil {
		return nil, err
	}
	state, err := checkout.State.Marshal()
	if err != nil {
		return nil, fmt.Errorf("encode git checkout state: %w", err)
	}
	persisted := &persistedLiveGitCheckout{
		GitResultID: gitID,
		SessionID:   checkout.SessionID,
		ClientID:    checkout.ClientID,
		Epoch:       checkout.Epoch,
		Owner:       checkout.Owner,
		State:       state,
	}
	if listing != nil && listing.Head != nil {
		persisted.Head = &persistedLiveGitHead{Name: []byte(listing.Head.Name), SHA: listing.Head.SHA}
	}
	return persisted, nil
}

// decode returns the checkout and the listing of its repository.
func (persisted *persistedLiveGitCheckout) decode(ctx context.Context, dec *dagql.PersistDecodeContext) (*LiveGitCheckout, *gitutil.Remote, error) {
	git, err := loadPersistedObjectResultByResultID[*WorkspaceGit](ctx, dec, persisted.GitResultID, "git checkout workspace")
	if err != nil {
		return nil, nil, err
	}
	state := &gitsession.CheckoutMetadata{}
	if err := state.Unmarshal(persisted.State); err != nil {
		return nil, nil, fmt.Errorf("decode git checkout state: %w", err)
	}
	checkout := &LiveGitCheckout{
		Git:       git,
		SessionID: persisted.SessionID,
		ClientID:  persisted.ClientID,
		Epoch:     persisted.Epoch,
		Owner:     persisted.Owner,
		State:     state,
	}
	if err := checkout.validate(); err != nil {
		return nil, nil, err
	}
	listing := checkout.listing()
	if persisted.Head != nil {
		listing.Head = &gitutil.Ref{Name: string(persisted.Head.Name), SHA: persisted.Head.SHA}
	}
	return checkout, listing, nil
}

// checkoutGitRemotes are the remotes that a client reported of its checkout.
func checkoutGitRemotes(reported []*gitsession.CheckoutRemote) []GitRemote {
	remotes := make([]GitRemote, 0, len(reported))
	for _, remote := range reported {
		remotes = append(remotes, GitRemote{Name: remote.Name, URL: remote.Url, PushURL: remote.PushUrl})
	}
	return remotes
}

// GitDir is the checkout's .git in the state it was described in, which the
// client packs when a read first needs its objects (see Host.__describedGitDir).
// Every reader of that state shares it. A checkout that has moved since is packed
// as it was. Once its repository no longer holds what it was, the read fails, and
// is never answered from another state.
func (checkout *LiveGitCheckout) GitDir(ctx context.Context) (dir dagql.ObjectResult[*Directory], _ error) {
	ws := checkout.Git.Self().Workspace.Self()
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return dir, err
	}
	clientCtx, err := checkout.clientContext(ctx)
	if err != nil {
		return dir, err
	}
	err = srv.Select(clientCtx, srv.Root(), &dir,
		dagql.Selector{Field: "host"},
		dagql.Selector{
			Field: "__describedGitDir",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(ws.HostPath())},
				{Name: "stateDigest", Value: dagql.String(checkout.State.StateDigest)},
			},
		},
	)
	if errors.Is(err, engineutil.ErrGitCheckoutStateChanged) {
		return dir, fmt.Errorf("the checkout at %s moved from commit %s after its refs were read, and can no longer be read as it was: %w",
			ws.HostPath(), checkout.State.HeadSha, err)
	}
	return dir, err
}

// clientContext is ctx as the client that the checkout is read through: the one
// that described it, or once that has gone, the one that asks, if it is on the
// same host. No other host has the checkout at that path.
func (checkout *LiveGitCheckout) clientContext(ctx context.Context) (context.Context, error) {
	ws := checkout.Git.Self().Workspace.Self()
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	clientCtx, err := WorkspaceClientContext(ctx, ws)
	if err != nil && !errors.Is(err, ErrClientRecordNotFound) {
		return nil, err
	}
	if err == nil && checkout.clientConnected(ctx, query) {
		return clientCtx, nil
	}
	reader, readerErr := query.NonModuleParentClientMetadata(ctx)
	if readerErr != nil {
		return nil, readerErr
	}
	if checkout.Owner != "" && HostGitCheckoutOwner(reader) == checkout.Owner {
		return engine.ContextWithClientMetadata(ctx, reader), nil
	}
	if err != nil {
		return nil, fmt.Errorf("the checkout at %s was read in a session that has ended, and this client is on another host: %w", ws.HostPath(), err)
	}
	// It can still be connecting, which the read waits for. If it has gone, the
	// read fails with that.
	return clientCtx, nil
}

// clientConnected reports whether the client that the checkout is of can be asked
// now. The session keeps its record of a client that has gone, and for a while the
// broken connection to one that didn't close it, such as a nested exec's.
func (checkout *LiveGitCheckout) clientConnected(ctx context.Context, query *Query) bool {
	conn, ok, err := query.SpecificClientAttachableConn(ctx, checkout.ClientID, SpecificClientAttachableConnOpts{IfAvailable: true})
	if err != nil || !ok {
		return false
	}
	state := conn.GetState()
	return state == connectivity.Ready || state == connectivity.Connecting
}

// GitTreeShape is what a tree of a ref is asked for with.
type GitTreeShape struct {
	// DiscardGitDir is whether the tree has no .git. Depth and Tags shape nothing then.
	DiscardGitDir bool
	Depth         int
	Tags          GitTags
}

// TreeManifest names a tree of ref in repo, a repository of the checkout, by what
// shapes the tree. That says nothing of where the checkout is, what else it holds or
// what is uncommitted in it, so a checkout that names it the same gives the same tree.
// Without .git the tree is the files of the commit, whichever ref has it, and the
// remotes, since the URL of a submodule can be relative to one.
//
// A tree with .git and the whole history is made on a copy of the .git of its checkout,
// which can have more in it than the history of the ref, such as the objects of another
// branch or of a commit that was amended. So its name says whose checkout it is
// (Owner), and no other owner is given it. The checkouts of one owner share it, whatever
// else they hold. A tree of a limited depth is a pack of what it shows, for any owner.
func (checkout *LiveGitCheckout) TreeManifest(repo *GitRepository, ref *gitutil.Ref, shape GitTreeShape) digest.Digest {
	inputs := []string{"liveCheckoutFiles", GitCheckoutTimesDigestEntry, ref.SHA}
	if !shape.DiscardGitDir {
		inputs = []string{
			"liveCheckoutTree", GitCheckoutTimesDigestEntry,
			ref.Name, ref.SHA, strconv.Itoa(max(shape.Depth, 0)), shape.Tags.Digest().String(),
			// A tree is as shallow as its checkout, whose boundaries are in no
			// particular order.
			"shallow",
		}
		inputs = append(inputs, slices.Sorted(slices.Values(checkout.State.Shallow))...)
		if shape.Depth <= 0 {
			owner := checkout.Owner
			if owner == "" {
				owner = "client:" + checkout.ClientID
			}
			inputs = append(inputs, "owner", owner)
		}
	}
	inputs = append(inputs, "remotes")
	for _, remote := range repo.Remotes {
		inputs = append(inputs, remote.Name, remote.URL, remote.PushURL, strconv.FormatBool(remote.Implicit))
	}
	if repo.UpstreamRemote != nil {
		inputs = append(inputs, "upstreamRemote", *repo.UpstreamRemote)
	}
	return hashutil.HashStrings(inputs...)
}

// sessionGitRepository is the repository to read a tree of ref from that was
// asked for in a shape: repo, unless that is another client's
// checkout. A call can be answered by a tree that such a client asked for and never
// read, and the checkout of the client that asks now is then the one to read. One
// that has none, having been given the tree, reads any whose client is still
// connected.
func sessionGitRepository(ctx context.Context, repo dagql.ObjectResult[*GitRepository], ref *gitutil.Ref, shape GitTreeShape) (dagql.ObjectResult[*GitRepository], error) {
	local, ok := repo.Self().Backend.(*LocalGitRepository)
	if !ok || local.Checkout == nil {
		return repo, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return repo, err
	}
	reader, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return repo, err
	}
	if reader.ClientID == local.Checkout.ClientID {
		return repo, nil
	}
	known := query.liveGitTrees(local.Checkout.TreeManifest(repo.Self(), ref, shape))
	if own, ok := known[reader.ClientID]; ok {
		return own, nil
	}
	if local.Checkout.clientConnected(ctx, query) {
		return repo, nil
	}
	for _, other := range known {
		if other.Self().Backend.(*LocalGitRepository).Checkout.clientConnected(ctx, query) {
			return other, nil
		}
	}
	return repo, nil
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
		checkout.State.StateDigest,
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
	if head.SHA != checkout.State.HeadSha {
		return repo, fmt.Errorf("the checkout at %s moved from commit %s to %s after its HEAD was read, so its uncommitted changes are no longer those of the commit that was read",
			checkout.Git.Self().Workspace.Self().HostPath(), checkout.State.HeadSha, head.SHA)
	}
	return repo, nil
}

// stored returns the repository that holds repo's objects: that of the packed
// .git for a live checkout, which the client then packs if it hasn't, and repo
// itself for any other.
func (repo *LocalGitRepository) stored(ctx context.Context) (*LocalGitRepository, error) {
	if repo.Checkout == nil {
		return repo, nil
	}
	dir, err := repo.Checkout.GitDir(ctx)
	if err != nil {
		return nil, err
	}
	return &LocalGitRepository{Directory: dir}, nil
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
