package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/util/gitutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/wcprof"
)

type GitRepository struct {
	URL     dagql.Nullable[dagql.String] `field:"true" doc:"The URL of the git repository."`
	Backend GitRepositoryBackend
	// Remote is what the call that made the repository says of its refs: for a
	// remote repository the HEAD that the call pins, if any, and for a local one
	// the listing of its storage. It doesn't change once the repository is
	// shared, so that it can be read and saved while a session lists the refs,
	// which LoadStorageRemote keeps in listed.
	Remote   *gitutil.Remote
	remoteMu sync.Mutex
	// listed is the listing that LoadStorageRemote read last, and remoteSession
	// the session that read it. A remote repository result is shared across
	// sessions, but its refs are only fresh for the session that listed them
	// (RemoteGitRepository.Remote caches ls-remote per session): a later session
	// must list again rather than be answered from an earlier session's tags.
	// remoteSession is empty for backends whose refs never move.
	listed        *gitutil.Remote
	remoteSession string
	// completeRemote is the listing of the complete repository of a scoped
	// local repository (LocalGitRepository.Scoped), whose own storage lists
	// HEAD alone. It is read once per owner, under remoteMu, when a resolver
	// first needs a ref that storage does not hold (see LoadRemote), and
	// completeRemoteOwner is the client whose checkout it lists, as
	// remoteSession is the session for listed.
	completeRemote      *gitutil.Remote
	completeRemoteOwner scopedOwner

	DiscardGitDir bool

	// Remotes is registered routing metadata, not a credential grant: named
	// remotes recorded in materialized checkouts and consulted by push.
	Remotes []GitRemote
	// UpstreamRemote records the source checkout's selected upstream at capture.
	// A non-nil empty value denotes a captured detached or untracked branch.
	UpstreamRemote *string
}

// GitRemote is a named remote registered on a repository: the remote's name,
// its fetch URL, and any push destinations that differ from it. Registered
// remotes are written into checkouts materialized from the repository and
// route push when no explicit destination is given. They are routing
// metadata only, never a credential grant.
type GitRemote struct {
	Name    string `json:"name"`
	URL     string `json:"url,omitempty"`
	PushURL string `json:"pushURL,omitempty"`
	// Implicit origin metadata describes the source without fixing a push
	// route. The caller can still apply pushInsteadOf when choosing a target.
	Implicit bool `json:"implicit,omitempty"`
}

func (remote GitRemote) Clone() GitRemote {
	return remote
}

// CloneGitRemotes deep-copies a remote list so registrations never alias.
func CloneGitRemotes(remotes []GitRemote) []GitRemote {
	if remotes == nil {
		return nil
	}
	cloned := make([]GitRemote, len(remotes))
	for i, remote := range remotes {
		cloned[i] = remote.Clone()
	}
	return cloned
}

// WithGitRemote returns remotes with remote registered, replacing any
// existing entry of the same name.
func WithGitRemote(remotes []GitRemote, remote GitRemote) []GitRemote {
	out := CloneGitRemotes(remotes)
	for i := range out {
		if out[i].Name == remote.Name {
			out[i] = remote.Clone()
			return out
		}
	}
	return append(out, remote.Clone())
}

// MergeGitRemotes overlays registered remotes over base ones -- same name,
// the overlay wins -- in a deterministic order (origin first, the rest
// sorted by name) so materialized checkouts converge byte-for-byte.
func MergeGitRemotes(base, overlay []GitRemote) []GitRemote {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	byName := map[string]GitRemote{}
	for _, remote := range base {
		byName[remote.Name] = remote
	}
	for _, remote := range overlay {
		byName[remote.Name] = remote
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		if name != "origin" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if _, ok := byName["origin"]; ok {
		names = append([]string{"origin"}, names...)
	}
	merged := make([]GitRemote, 0, len(names))
	for _, name := range names {
		merged = append(merged, byName[name].Clone())
	}
	return merged
}

// RemoteConfig returns the registered remote with the given name, or nil.
func (repo *GitRepository) RemoteConfig(name string) *GitRemote {
	for i := range repo.Remotes {
		if repo.Remotes[i].Name == name && !repo.Remotes[i].Implicit {
			return &repo.Remotes[i]
		}
	}
	return nil
}

type GitRepositoryBackend interface {
	// Remote returns information about the git remote.
	Remote(ctx context.Context) (*gitutil.Remote, error)
	// Get returns a reference to a specific git ref (branch, tag, or commit).
	Get(ctx context.Context, ref *gitutil.Ref) (GitRefBackend, error)

	// ResolveShortSHA expands an abbreviated commit SHA (a 4-40 character hex
	// prefix) to the full SHA of the single matching commit, like `git
	// rev-parse`. Locally available objects answer first; a remote backend
	// fetches the history of the refs its remote advertises when they don't.
	ResolveShortSHA(ctx context.Context, prefix string) (string, error)

	// Dirty returns a Directory representing the repository in it's current state.
	Dirty(ctx context.Context) (dagql.ObjectResult[*Directory], error)
	// Cleaned returns a Directory representing the repository with all uncommitted changes discarded.
	Cleaned(ctx context.Context) (dagql.ObjectResult[*Directory], error)

	// mount mounts the repository with the provided refs and executes the
	// given function. fn receives the context to do its work in: it descends
	// from ctx and carries the telemetry of whatever mount holds while fn
	// runs (e.g. a remote mirror's lock), so work done in fn nests under it.
	mount(ctx context.Context, depth int, includeTags bool, refs []GitRefBackend, fn func(context.Context, *gitutil.GitCLI) error) error
}

type GitRef struct {
	Repo    dagql.ObjectResult[*GitRepository]
	Backend GitRefBackend
	Ref     *gitutil.Ref
}

type GitCommit struct {
	Repo     dagql.ObjectResult[*GitRepository]
	Backend  GitRefBackend
	Ref      *gitutil.Ref
	FetchRef *gitutil.Ref

	metadataMu sync.Mutex
	metadata   *GitCommitMetadata
}

type GitCommitMetadata struct {
	SHA            string
	ShortSHA       string
	TreeSHA        string
	AuthoredDate   string
	CommittedDate  string
	AuthorName     string
	AuthorEmail    string
	CommitterName  string
	CommitterEmail string
	Message        string
	ParentSHAs     []string

	// rawBytes is the length of the commit object that parseGitCommitMetadata
	// read the metadata from. The tree and parent hashes, the names, the emails
	// and the message are substrings of it, so the whole object stays in memory
	// while any of them does, with the headers that the metadata has no field
	// for, such as a signature.
	rawBytes int
}

type GitRefBackend interface {
	Tree(ctx context.Context, srv *dagql.Server, discard bool, depth int, includeTags bool, remotes []GitRemote, upstreamRemote *string) (checkout *Directory, err error)

	// mount mounts the ref and executes the given function with a context
	// descending from ctx, as GitRepositoryBackend.mount does.
	mount(ctx context.Context, depth int, includeTags bool, fn func(context.Context, *gitutil.GitCLI) error) error
}

// SelectLatestGitRef selects the greatest stable release tag in remote after
// normalizing optional v prefixes, incomplete versions, and zero-padded numeric
// components. It falls back to HEAD when no eligible release tag exists.
func SelectLatestGitRef(remote *gitutil.Remote) (*gitutil.Ref, error) {
	return SelectGitRefWithVersionQuery(remote, "", "")
}

// SelectLatestGitRefWithTagPrefix selects the greatest normalized stable
// release tag below tagPrefix. If no matching prefixed release exists,
// repository-wide release tags are considered before falling back to HEAD.
func SelectLatestGitRefWithTagPrefix(
	remote *gitutil.Remote,
	tagPrefix string,
) (*gitutil.Ref, error) {
	return SelectGitRefWithVersionQuery(remote, tagPrefix, "")
}

// SelectGitRefWithVersionQuery selects the greatest release ref that matches
// versionQuery. Tags take priority over branches. An empty query selects the
// latest stable tag and falls back to HEAD when no release exists.
func SelectGitRefWithVersionQuery(
	remote *gitutil.Remote,
	tagPrefix string,
	versionQuery string,
) (*gitutil.Ref, error) {
	if remote == nil {
		return nil, fmt.Errorf("select git ref: nil remote")
	}

	tagPrefix = strings.Trim(tagPrefix, "/")
	if tagPrefix != "" {
		tagPrefix += "/"
	}

	bestRef, err := selectGitRelease(remote.Tags(), tagPrefix, versionQuery)
	if err != nil {
		return nil, err
	}
	if bestRef == "" && tagPrefix != "" {
		bestRef, err = selectGitRelease(remote.Tags(), "", versionQuery)
		if err != nil {
			return nil, err
		}
	}
	if bestRef == "" && versionQuery != "" {
		bestRef, err = selectGitRelease(remote.Branches(), tagPrefix, versionQuery)
		if err != nil {
			return nil, err
		}
		if bestRef == "" && tagPrefix != "" {
			bestRef, err = selectGitRelease(remote.Branches(), "", versionQuery)
			if err != nil {
				return nil, err
			}
		}
	}

	if bestRef == "" {
		if versionQuery != "" {
			return nil, fmt.Errorf("no Git ref matches version query %q", versionQuery)
		}
		ref, err := remote.Lookup("HEAD")
		if err != nil {
			return nil, fmt.Errorf("resolve git remote HEAD: %w", err)
		}
		return ref, nil
	}

	ref, err := remote.Lookup(bestRef)
	if err != nil {
		return nil, fmt.Errorf("resolve latest git release %q: %w", bestRef, err)
	}
	return ref, nil
}

func selectGitRelease(
	remote *gitutil.Remote,
	tagPrefix string,
	versionQuery string,
) (string, error) {
	candidates := make([]releaseTagCandidate, 0, len(remote.Refs))
	refs := map[string]string{}
	for _, ref := range remote.Refs {
		version := ref.ShortName()
		if tagPrefix != "" {
			var ok bool
			version, ok = strings.CutPrefix(version, tagPrefix)
			if !ok {
				continue
			}
		}
		original := ref.ShortName()
		candidates = append(candidates, releaseTagCandidate{
			Name:    original,
			Version: version,
			Target:  ref.SHA,
		})
		refs[original] = ref.Name
	}
	selected, found, err := selectReleaseTag(candidates, versionQuery)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return refs[selected.Name], nil
}

// ValidateGitLatestRef validates a ref selected by git-latest.
func ValidateGitLatestRef(refName string, tagPrefix string) error {
	return ValidateGitVersionRef(refName, tagPrefix, "")
}

// ValidateGitVersionRef validates a ref selected for versionQuery.
func ValidateGitVersionRef(refName string, tagPrefix string, versionQuery string) error {
	if tag, ok := strings.CutPrefix(refName, "refs/tags/"); ok {
		return validateGitVersionName("tag", tag, tagPrefix, versionQuery)
	}

	if branch, ok := strings.CutPrefix(refName, "refs/heads/"); ok && branch != "" {
		if versionQuery == "" {
			return nil
		}
		return validateGitVersionName("branch", branch, tagPrefix, versionQuery)
	}
	return fmt.Errorf("invalid git-latest ref %q", refName)
}

func validateGitVersionName(kind, name, tagPrefix, versionQuery string) error {
	version := name
	tagPrefix = strings.Trim(tagPrefix, "/")
	if tagPrefix != "" {
		version, _ = strings.CutPrefix(version, tagPrefix+"/")
	}
	parsed, ok := parseReleaseTag(releaseTagCandidate{Name: name, Version: version})
	if !ok {
		return fmt.Errorf("invalid git-latest %s %q: not a semantic version", kind, name)
	}
	query, err := parseReleaseVersionQuery(versionQuery)
	if err != nil {
		return err
	}
	if versionQuery == "" && parsed.Semver.Prerelease != "" {
		return fmt.Errorf("invalid git-latest %s %q: prerelease tags are not supported", kind, name)
	}
	if !query.matches(parsed) {
		return fmt.Errorf("invalid git-latest %s %q: does not match version query %q", kind, name, versionQuery)
	}
	return nil
}

var _ dagql.PersistedObject = (*GitRepository)(nil)
var _ dagql.PersistedObjectDecoder = (*GitRepository)(nil)
var _ dagql.OnReleaser = (*GitRepository)(nil)
var _ dagql.HasDependencyResults = (*GitRepository)(nil)
var _ dagql.PersistedObject = (*GitRef)(nil)
var _ dagql.PersistedObjectDecoder = (*GitRef)(nil)
var _ dagql.HasDependencyResults = (*GitRef)(nil)
var _ dagql.PersistedObject = (*GitCommit)(nil)
var _ dagql.PersistedObjectDecoder = (*GitCommit)(nil)
var _ dagql.HasDependencyResults = (*GitCommit)(nil)

func NewGitRepository(ctx context.Context, backend GitRepositoryBackend) (*GitRepository, error) {
	repo := &GitRepository{
		Backend: backend,
	}

	if remoteBackend, ok := backend.(*RemoteGitRepository); ok {
		repo.URL = dagql.NonNull(dagql.String(remoteBackend.URL.String()))
		repo.Remote = &gitutil.Remote{}
		return repo, nil
	}

	// A scoped repository is read here from its own storage, which holds what
	// a read of HEAD needs; the rest of its listing is read when it is needed.
	var err error
	if repo.Remote, err = backend.Remote(ctx); err != nil {
		return nil, err
	}
	if local, ok := backend.(*LocalGitRepository); ok {
		err := local.mount(ctx, 0, false, nil, func(ctx context.Context, git *gitutil.GitCLI) error {
			var err error
			repo.Remotes, repo.UpstreamRemote, err = readGitRemoteSelection(ctx, git)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return repo, nil
}

// LoadRemote returns the repository's listing of refs, loading it once when a
// resolver needs it. Lazy loading allows frozen lock lookups to use pins
// without network access.
//
// A scoped local repository holds the trees of HEAD and of a few commits (see
// LocalGitRepository.Scoped), so its own storage lists HEAD and no tag or
// branch. Its listing is that of the complete repository of the checkout of the
// client that asks, read from there on that client's first call. Only a read of
// HEAD may use LoadStorageRemote.
func (repo *GitRepository) LoadRemote(ctx context.Context) (*gitutil.Remote, error) {
	if local, ok := repo.Backend.(*LocalGitRepository); ok && local.Scoped {
		return repo.loadCompleteRemote(ctx, local)
	}
	return repo.LoadStorageRemote(ctx)
}

// loadCompleteRemote reads the listing of the complete repository of the
// checkout of the client that asks. A repository result is shared across
// sessions, so a listing an earlier owner read is never used for a later one:
// tags and branches move, that owner's client may be gone (see remoteSession),
// and the clients of one session can have checkouts of their own.
func (repo *GitRepository) loadCompleteRemote(ctx context.Context, local *LocalGitRepository) (*gitutil.Remote, error) {
	// The refs are the checkout's own, on its client's host, which no key names.
	dagql.MarkExternalRead(ctx)
	_, owner, err := scopedSession(ctx)
	if err != nil {
		return nil, err
	}
	return repo.completeRemoteOf(ownerOf(owner), func() (*gitutil.Remote, error) {
		complete, err := local.fullHistory(ctx)
		if err != nil {
			return nil, err
		}
		return complete.Remote(ctx)
	})
}

// completeRemoteOf returns the listing of the checkout of owner, which load
// reads the first time the owner asks, and again for each other owner.
func (repo *GitRepository) completeRemoteOf(owner scopedOwner, load func() (*gitutil.Remote, error)) (*gitutil.Remote, error) {
	repo.remoteMu.Lock()
	defer repo.remoteMu.Unlock()
	if repo.completeRemote != nil && repo.completeRemoteOwner == owner {
		return repo.completeRemote, nil
	}
	remote, err := load()
	if err != nil {
		return nil, err
	}
	// A repository pinned at a ref (see GitRef.asRepository) keeps its HEAD.
	if repo.Remote != nil && repo.Remote.Head != nil {
		remote.Head = repo.Remote.Head
	}
	repo.completeRemote, repo.completeRemoteOwner = remote, owner
	return remote, nil
}

// LoadStorageRemote returns the listing of the repository's own storage, loading
// it once. For every repository but a scoped one, it is the whole listing, and
// LoadRemote returns it.
//
// Under ContextWithLiveGitRemote, a remote repository lists its refs again
// instead of reusing this session's listing, and stores the new listing
// back: the result is shared by the session's clients, which converge on the
// newer refs rather than keep answering other names from a listing older
// than one already observed. Refs resolved earlier are unaffected; they hold
// their own commits.
func (repo *GitRepository) LoadStorageRemote(ctx context.Context) (*gitutil.Remote, error) {
	wcprof.Lock(ctx, &repo.remoteMu, gitRepositoryRemoteMuIdent)
	defer repo.remoteMu.Unlock()

	var session string
	remoteRepo, isRemote := repo.Backend.(*RemoteGitRepository)
	if isRemote {
		if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil {
			session = clientMetadata.SessionID
		}
	}
	held := repo.listed
	if held == nil && !isRemote {
		held = repo.Remote
	}
	live := isRemote && liveGitRemoteFromContext(ctx) != nil
	if isRemote {
		remoteRepo.MarkRead(ctx)
	}
	if !live && held != nil && (held.Refs != nil || held.Symrefs != nil) && repo.remoteSession == session {
		wcprof.Fact(ctx, 0, factRemoteCached, 0)
		return held, nil
	}
	wcprof.Fact(ctx, 0, listRemoteFact(live, held, repo.remoteSession, session), 0)

	remote, err := repo.Backend.Remote(ctx)
	if err != nil {
		return nil, err
	}
	if repo.Remote != nil && repo.Remote.Head != nil {
		remote.Head = repo.Remote.Head
	}
	repo.listed = remote
	repo.remoteSession = session
	return remote, nil
}

// ResolveShortSHA expands an abbreviated commit SHA the way `git rev-parse`
// does. Workspace-backed and other engine-side repositories carry their whole
// object database, so any commit's prefix resolves. A remote repository
// expands it against the commits its engine mirror already fetched, and
// otherwise fetches the history of the refs the remote advertises to find it
// (see RemoteGitRepository.ResolveShortSHA).
func (repo *GitRepository) ResolveShortSHA(ctx context.Context, prefix string) (string, error) {
	return repo.Backend.ResolveShortSHA(ctx, prefix)
}

// WalkRevision applies a revision's suffixes (e.g. the ~3 of HEAD~3) to base,
// the ref its base name resolved to, and returns the resulting commit SHA.
//
// Parents are read from commit objects. Local repositories walk the objects
// they already have. Remote repositories fetch just enough history below the
// base commit for the walk, falling back to a full-history fetch if that
// history turns out to be incomplete (e.g. a merge parent beyond the fetched
// depth). A commit that is still unavailable is an error, never a truncated
// answer.
func (repo *GitRepository) WalkRevision(ctx context.Context, base *gitutil.Ref, rev gitutil.Revision) (string, error) {
	backend, err := repo.Backend.Get(ctx, base)
	if err != nil {
		return "", err
	}
	walk := func(depth int) (sha string, err error) {
		err = backend.mount(ctx, depth, false, func(ctx context.Context, git *gitutil.GitCLI) error {
			var err error
			sha, err = git.WalkRevision(ctx, rev, base.SHA)
			return err
		})
		return sha, err
	}

	if _, ok := repo.Backend.(*RemoteGitRepository); !ok {
		return walk(0)
	}

	// Commits up to N generations below the base are needed to walk N parent
	// links; fetch one more so the resulting commit itself is available.
	depth := 0 // full history
	if gens := rev.Generations(); gens < maxRevisionFetchDepth {
		depth = gens + 1
	}
	sha, err := walk(depth)
	if depth > 0 && errors.Is(err, gitutil.ErrRevisionHistoryUnavailable) {
		sha, err = walk(0)
	}
	return sha, err
}

// maxRevisionFetchDepth bounds the shallow fetch used to walk a remote
// revision: deeper walks fetch the full history instead.
const maxRevisionFetchDepth = 1 << 16

// CloneWithBackend returns a repository with fresh remote metadata state. This
// is used when changing authentication so metadata loaded with one credential
// set cannot be reused with another.
func (repo *GitRepository) CloneWithBackend(backend GitRepositoryBackend) *GitRepository {
	if local, ok := backend.(*LocalGitRepository); ok && local.Checkout != nil {
		// Publishing the clone writes its attached checkout to its backend,
		// while refs of repo are identified by the checkout of theirs.
		backend = &LocalGitRepository{Directory: local.Directory, Checkout: local.Checkout}
	}
	clone := &GitRepository{
		URL:            repo.URL,
		Remotes:        CloneGitRemotes(repo.Remotes),
		UpstreamRemote: repo.UpstreamRemote,
		Backend:        backend,
		Remote:         &gitutil.Remote{},
		DiscardGitDir:  repo.DiscardGitDir,
	}
	if repo.Remote != nil && repo.Remote.Head != nil {
		head := *repo.Remote.Head
		clone.Remote.Head = &head
	}
	return clone
}

func (*GitRepository) Type() *ast.Type {
	return &ast.Type{
		NamedType: "GitRepository",
		NonNull:   true,
	}
}

func (*GitRepository) TypeDescription() string {
	return "A git repository."
}

func (*GitRef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "GitRef",
		NonNull:   true,
	}
}

func (*GitRef) TypeDescription() string {
	return "A git ref (tag, branch, or commit)."
}

func (*GitCommit) Type() *ast.Type {
	return &ast.Type{
		NamedType: "GitCommit",
		NonNull:   true,
	}
}

func (*GitCommit) TypeDescription() string {
	return "An immutable git commit."
}

func (repo *GitRepository) OnRelease(ctx context.Context) error {
	_ = ctx
	return nil
}

func (repo *GitRepository) PersistedSnapshotRefLinks() []dagql.PersistedSnapshotRefLink {
	return nil
}

func (repo *GitRepository) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if repo == nil {
		return nil, nil
	}

	var owned []dagql.AnyResult
	switch backend := repo.Backend.(type) {
	case *LocalGitRepository:
		return backend.attachDependencyResults(ctx, attach)
	case *RemoteGitRepository:
		if backend.Mirror.Self() != nil {
			attached, err := attach(backend.Mirror)
			if err != nil {
				return nil, fmt.Errorf("attach git repository remote mirror: %w", err)
			}
			typed, ok := attached.(dagql.ObjectResult[*RemoteGitMirror])
			if !ok {
				return nil, fmt.Errorf("attach git repository remote mirror: unexpected result %T", attached)
			}
			backend.Mirror = typed
			owned = append(owned, typed)
		}
		if backend.SSHAuthSocket.Self() != nil {
			attached, err := attach(backend.SSHAuthSocket)
			if err != nil {
				return nil, fmt.Errorf("attach git repository ssh auth socket: %w", err)
			}
			typed, ok := attached.(dagql.ObjectResult[*Socket])
			if !ok {
				return nil, fmt.Errorf("attach git repository ssh auth socket: unexpected result %T", attached)
			}
			backend.SSHAuthSocket = typed
			owned = append(owned, typed)
		}
		if backend.AuthToken.Self() != nil {
			attached, err := attach(backend.AuthToken)
			if err != nil {
				return nil, fmt.Errorf("attach git repository auth token: %w", err)
			}
			typed, ok := attached.(dagql.ObjectResult[*Secret])
			if !ok {
				return nil, fmt.Errorf("attach git repository auth token: unexpected result %T", attached)
			}
			backend.AuthToken = typed
			owned = append(owned, typed)
		}
		if backend.AuthHeader.Self() != nil {
			attached, err := attach(backend.AuthHeader)
			if err != nil {
				return nil, fmt.Errorf("attach git repository auth header: %w", err)
			}
			typed, ok := attached.(dagql.ObjectResult[*Secret])
			if !ok {
				return nil, fmt.Errorf("attach git repository auth header: unexpected result %T", attached)
			}
			backend.AuthHeader = typed
			owned = append(owned, typed)
		}
		if backend.AuthProvider.Self() != nil {
			attached, err := attach(backend.AuthProvider)
			if err != nil {
				return nil, fmt.Errorf("attach git repository auth provider: %w", err)
			}
			typed, ok := attached.(dagql.ObjectResult[*GitHTTPAuthProvider])
			if !ok {
				return nil, fmt.Errorf("attach git repository auth provider: unexpected result %T", attached)
			}
			backend.AuthProvider = typed
			owned = append(owned, typed)
		}
		for i := range backend.Services {
			if backend.Services[i].Service.Self() == nil {
				continue
			}
			attached, err := attach(backend.Services[i].Service)
			if err != nil {
				return nil, fmt.Errorf("attach git repository service binding %q: %w", backend.Services[i].Hostname, err)
			}
			typed, ok := attached.(dagql.ObjectResult[*Service])
			if !ok {
				return nil, fmt.Errorf("attach git repository service binding %q: unexpected result %T", backend.Services[i].Hostname, attached)
			}
			backend.Services[i].Service = typed
			owned = append(owned, typed)
		}
	}

	return owned, nil
}

func (repo *LocalGitRepository) attachDependencyResults(
	ctx context.Context,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if repo.Directory.Self() != nil {
		attached, err := attach(repo.Directory)
		if err != nil {
			return nil, fmt.Errorf("attach git repository directory: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Directory])
		if !ok {
			return nil, fmt.Errorf("attach git repository directory: unexpected result %T", attached)
		}
		repo.Directory = typed
		owned = append(owned, typed)
	}
	if repo.Committed.Self() != nil {
		committed, err := attachLazyInput(attach, repo.Committed, "git repository committed directory")
		if err != nil {
			return nil, err
		}
		repo.Committed = committed
		owned = append(owned, committed)
	}
	if repo.HistorySource.Self() != nil {
		if err := repo.validateHistorySource(ctx); err != nil {
			return nil, err
		}
		source, err := attachLazyInput(attach, repo.HistorySource, "git history source")
		if err != nil {
			return nil, err
		}
		repo.HistorySource = source
		owned = append(owned, source)
	}
	if repo.Checkout != nil {
		if err := repo.Checkout.validate(); err != nil {
			return nil, err
		}
		git, err := attachLazyInput(attach, repo.Checkout.Git, "git checkout workspace")
		if err != nil {
			return nil, err
		}
		checkout := *repo.Checkout
		checkout.Git = git
		repo.Checkout = &checkout
		owned = append(owned, git)
	}
	if repo.Upstream.Self() != nil {
		if err := repo.validateUpstream(); err != nil {
			return nil, err
		}
		upstream, err := attachLazyInput(attach, repo.Upstream, "git upstream")
		if err != nil {
			return nil, err
		}
		repo.Upstream = upstream
		owned = append(owned, upstream)
	}
	if repo.CheckoutBase != nil {
		parent, err := attachLazyInput(attach, repo.CheckoutBase.Parent, "git checkout parent")
		if err != nil {
			return nil, err
		}
		base := &GitCheckoutBase{Parent: parent, CommitSHA: repo.CheckoutBase.CommitSHA}
		owned = append(owned, parent)
		if provenTree := repo.CheckoutBase.provenTree(ctx); provenTree.Self() != nil {
			tree, err := attachLazyInput(attach, provenTree, "git checkout parent tree")
			if err != nil {
				return nil, err
			}
			base.Tree = tree
			owned = append(owned, tree)
		}
		repo.CheckoutBase = base
	}
	return owned, nil
}

func (ref *GitRef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if ref == nil {
		return nil, nil
	}
	return attachGitObjectRepo(&ref.Repo, "git ref", attach)
}

func (commit *GitCommit) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if commit == nil {
		return nil, nil
	}
	return attachGitObjectRepo(&commit.Repo, "git commit", attach)
}

func attachGitObjectRepo(
	repo *dagql.ObjectResult[*GitRepository],
	label string,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if repo == nil || repo.Self() == nil {
		return nil, nil
	}
	attached, err := attach(*repo)
	if err != nil {
		return nil, fmt.Errorf("attach %s repo: %w", label, err)
	}
	typed, ok := attached.(dagql.ObjectResult[*GitRepository])
	if !ok {
		return nil, fmt.Errorf("attach %s repo: unexpected result %T", label, attached)
	}
	*repo = typed
	return []dagql.AnyResult{typed}, nil
}

const (
	persistedGitRepositoryFormLocal  = "local"
	persistedGitRepositoryFormRemote = "remote"
)

type persistedGitRepositoryPayload struct {
	Form           string                      `json:"form"`
	URL            string                      `json:"url,omitempty"`
	Remotes        []persistedGitRemotePayload `json:"remotes,omitempty"`
	UpstreamRemote *string                     `json:"upstreamRemote,omitempty"`
	DiscardGitDir  bool                        `json:"discardGitDir,omitempty"`
	RemoteJSON     json.RawMessage             `json:"remoteJson,omitempty"`

	Local  *persistedLocalGitRepositoryPayload  `json:"local,omitempty"`
	Remote *persistedRemoteGitRepositoryPayload `json:"remote,omitempty"`
}

type persistedGitRemotePayload struct {
	Name     string `json:"name"`
	URL      string `json:"url,omitempty"`
	PushURL  string `json:"pushURL,omitempty"`
	Implicit bool   `json:"implicit,omitempty"`
}

type persistedLocalGitRepositoryPayload struct {
	HistorySourceResultID uint64                    `json:"historySourceResultID,omitempty"`
	UpstreamResultID      uint64                    `json:"upstreamResultID,omitempty"`
	DirectoryResultID     uint64                    `json:"directoryResultID"`
	CommittedResultID     uint64                    `json:"committedResultID,omitempty"`
	CommittedCheckout     bool                      `json:"committedCheckout,omitempty"`
	Edited                bool                      `json:"edited,omitempty"`
	CheckoutBase          *persistedGitCheckoutBase `json:"checkoutBase,omitempty"`
	Scoped                bool                      `json:"scoped,omitempty"`
	Checkout              *persistedLiveGitCheckout `json:"checkout,omitempty"`
}

type persistedLiveGitCheckout struct {
	GitResultID uint64 `json:"gitResultID"`
	SessionID   string `json:"sessionID,omitempty"`
	ClientID    string `json:"clientID"`
	Epoch       string `json:"epoch,omitempty"`
	StateDigest string `json:"stateDigest"`
	HeadSHA     string `json:"headSHA"`
}

type persistedGitCheckoutBase struct {
	ParentResultID uint64 `json:"parentResultID"`
	TreeResultID   uint64 `json:"treeResultID,omitempty"`
	CommitSHA      string `json:"commitSHA"`
}

func (p *persistedGitCheckoutBase) validate() error {
	if p.ParentResultID == 0 || !IsFullGitSHA(p.CommitSHA) {
		return fmt.Errorf("git checkout base: expected parent result and complete commit SHA")
	}
	return nil
}

type persistedRemoteGitRepositoryPayload struct {
	URL           string   `json:"url"`
	SSHKnownHosts string   `json:"sshKnownHosts,omitempty"`
	AuthUsername  string   `json:"authUsername,omitempty"`
	Platform      Platform `json:"platform"`

	// The retained mirror, authentication handles and service bindings are
	// exact row references. Attachment owns them; decode loads them exactly
	// and never selects a mirror by URL. Zero keeps an absent value absent,
	// and the ordinary use path reports a missing mirror. Secret and socket
	// material is resolved only through fresh session binding at use time.
	MirrorResultID        uint64                    `json:"mirrorResultID,omitempty"`
	SSHAuthSocketResultID uint64                    `json:"sshAuthSocketResultID,omitempty"`
	AuthTokenResultID     uint64                    `json:"authTokenResultID,omitempty"`
	AuthProviderResultID  uint64                    `json:"authProviderResultID,omitempty"`
	AuthHeaderResultID    uint64                    `json:"authHeaderResultID,omitempty"`
	Services              []persistedServiceBinding `json:"services,omitempty"`
}

func encodePersistedRemoteGitRepository(enc *dagql.PersistEncodeContext, backend *RemoteGitRepository) (*persistedRemoteGitRepositoryPayload, error) {
	if backend.URL == nil {
		return nil, fmt.Errorf("encode persisted git repository: remote backend missing URL")
	}
	payload := &persistedRemoteGitRepositoryPayload{
		URL:           backend.URL.String(),
		SSHKnownHosts: backend.SSHKnownHosts,
		AuthUsername:  backend.AuthUsername,
		Platform:      backend.Platform,
	}
	var err error
	if backend.Mirror.Self() != nil {
		if payload.MirrorResultID, err = encodePersistedObjectRef(enc, backend.Mirror, "git repository remote mirror"); err != nil {
			return nil, err
		}
	}
	if backend.SSHAuthSocket.Self() != nil {
		if payload.SSHAuthSocketResultID, err = encodePersistedObjectRef(enc, backend.SSHAuthSocket, "git repository ssh auth socket"); err != nil {
			return nil, err
		}
	}
	if backend.AuthToken.Self() != nil {
		if payload.AuthTokenResultID, err = encodePersistedObjectRef(enc, backend.AuthToken, "git repository auth token"); err != nil {
			return nil, err
		}
	}
	if backend.AuthHeader.Self() != nil {
		if payload.AuthHeaderResultID, err = encodePersistedObjectRef(enc, backend.AuthHeader, "git repository auth header"); err != nil {
			return nil, err
		}
	}
	if backend.AuthProvider.Self() != nil {
		if payload.AuthProviderResultID, err = encodePersistedObjectRef(enc, backend.AuthProvider, "git repository auth provider"); err != nil {
			return nil, err
		}
	}
	if payload.Services, err = encodePersistedServiceBindings(enc, "git repository", backend.Services); err != nil {
		return nil, err
	}
	return payload, nil
}

func decodePersistedRemoteGitRepository(ctx context.Context, dec *dagql.PersistDecodeContext, persisted *persistedRemoteGitRepositoryPayload) (*RemoteGitRepository, error) {
	parsedURL, err := gitutil.ParseURL(persisted.URL)
	if err != nil {
		return nil, fmt.Errorf("decode persisted git repository URL: %w", err)
	}
	backend := &RemoteGitRepository{
		URL:           parsedURL,
		SSHKnownHosts: persisted.SSHKnownHosts,
		AuthUsername:  persisted.AuthUsername,
		Platform:      persisted.Platform,
	}
	if backend.Mirror, err = loadPersistedObjectResultByResultID[*RemoteGitMirror](ctx, dec, persisted.MirrorResultID, "git repository remote mirror"); err != nil {
		return nil, err
	}
	if backend.SSHAuthSocket, err = loadPersistedObjectResultByResultID[*Socket](ctx, dec, persisted.SSHAuthSocketResultID, "git repository ssh auth socket"); err != nil {
		return nil, err
	}
	if backend.AuthToken, err = loadPersistedObjectResultByResultID[*Secret](ctx, dec, persisted.AuthTokenResultID, "git repository auth token"); err != nil {
		return nil, err
	}
	if backend.AuthHeader, err = loadPersistedObjectResultByResultID[*Secret](ctx, dec, persisted.AuthHeaderResultID, "git repository auth header"); err != nil {
		return nil, err
	}
	if backend.AuthProvider, err = loadPersistedObjectResultByResultID[*GitHTTPAuthProvider](ctx, dec, persisted.AuthProviderResultID, "git repository auth provider"); err != nil {
		return nil, err
	}
	if backend.Services, err = decodePersistedServiceBindings(ctx, dec, "git repository", persisted.Services); err != nil {
		return nil, err
	}
	return backend, nil
}

func (repo *GitRepository) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	if repo == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git repository: nil repository")
	}
	remoteJSON, err := json.Marshal(repo.Remote)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted git repository remote: %w", err)
	}
	payload := persistedGitRepositoryPayload{
		DiscardGitDir:  repo.DiscardGitDir,
		RemoteJSON:     remoteJSON,
		UpstreamRemote: repo.UpstreamRemote,
	}
	for _, remote := range repo.Remotes {
		payload.Remotes = append(payload.Remotes, persistedGitRemotePayload(remote))
	}
	if repo.URL.Valid {
		payload.URL = repo.URL.Value.String()
	}
	switch backend := repo.Backend.(type) {
	case *LocalGitRepository:
		dirID, err := encodePersistedObjectRef(enc, backend.Directory, "git repository directory")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.Form = persistedGitRepositoryFormLocal
		payload.Local = &persistedLocalGitRepositoryPayload{
			DirectoryResultID: dirID,
			CommittedCheckout: backend.CommittedCheckout,
			Edited:            backend.Edited,
			Scoped:            backend.Scoped,
		}
		if backend.Committed.Self() != nil {
			committedID, err := encodePersistedObjectRef(enc, backend.Committed, "git repository committed directory")
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Local.CommittedResultID = committedID
		}
		if checkout := backend.Checkout; checkout != nil {
			if err := checkout.validate(); err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			gitID, err := encodePersistedObjectRef(enc, checkout.Git, "git checkout workspace")
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Local.Checkout = &persistedLiveGitCheckout{
				GitResultID: gitID,
				SessionID:   checkout.SessionID,
				ClientID:    checkout.ClientID,
				Epoch:       checkout.Epoch,
				StateDigest: checkout.StateDigest,
				HeadSHA:     checkout.HeadSHA,
			}
		}
		if backend.HistorySource.Self() != nil {
			if err := backend.validateHistorySource(ctx); err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			sourceID, err := encodePersistedObjectRef(enc, backend.HistorySource, "git history source")
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Local.HistorySourceResultID = sourceID
		}
		if backend.Upstream.Self() != nil {
			if err := backend.validateUpstream(); err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			upstreamID, err := encodePersistedObjectRef(enc, backend.Upstream, "git upstream")
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Local.UpstreamResultID = upstreamID
		}
		if base := backend.CheckoutBase; base != nil {
			parentID, err := encodePersistedObjectRef(enc, base.Parent, "git checkout parent")
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			payload.Local.CheckoutBase = &persistedGitCheckoutBase{ParentResultID: parentID, CommitSHA: base.CommitSHA}
			if tree := base.provenTree(ctx); tree.Self() != nil {
				treeID, err := encodePersistedObjectRef(enc, tree, "git checkout parent tree")
				if err != nil {
					return dagql.PersistedObjectEncoding{}, err
				}
				payload.Local.CheckoutBase.TreeResultID = treeID
			}
			if err := payload.Local.CheckoutBase.validate(); err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
		}
	case *RemoteGitRepository:
		remote, err := encodePersistedRemoteGitRepository(enc, backend)
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
		payload.Form = persistedGitRepositoryFormRemote
		payload.Remote = remote
	default:
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git repository: unsupported backend %T", repo.Backend)
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted git repository payload: %w", err)
	}
	return encodePersistedObjectRawJSON(payloadJSON), nil
}

func (*GitRepository) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedGitRepositoryPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted git repository payload: %w", err)
	}
	var remote gitutil.Remote
	if len(persisted.RemoteJSON) > 0 && string(persisted.RemoteJSON) != "null" {
		if err := json.Unmarshal(persisted.RemoteJSON, &remote); err != nil {
			return nil, fmt.Errorf("decode persisted git repository remote: %w", err)
		}
	}

	repo := &GitRepository{
		Remote:         &remote,
		DiscardGitDir:  persisted.DiscardGitDir,
		UpstreamRemote: persisted.UpstreamRemote,
	}
	for _, persistedRemote := range persisted.Remotes {
		repo.Remotes = append(repo.Remotes, GitRemote(persistedRemote))
	}
	if persisted.URL != "" {
		repo.URL = dagql.NonNull(dagql.String(persisted.URL))
	}
	switch persisted.Form {
	case persistedGitRepositoryFormLocal:
		if persisted.Local == nil {
			return nil, fmt.Errorf("decode persisted git repository: missing local payload")
		}
		dir, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.Local.DirectoryResultID, "git repository directory")
		if err != nil {
			return nil, err
		}
		backend := &LocalGitRepository{Directory: dir, CommittedCheckout: persisted.Local.CommittedCheckout, Edited: persisted.Local.Edited, Scoped: persisted.Local.Scoped}
		if persisted.Local.CommittedResultID != 0 {
			committed, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, persisted.Local.CommittedResultID, "git repository committed directory")
			if err != nil {
				return nil, err
			}
			backend.Committed = committed
		}
		if checkout := persisted.Local.Checkout; checkout != nil {
			git, err := loadPersistedObjectResultByResultID[*WorkspaceGit](ctx, dec, checkout.GitResultID, "git checkout workspace")
			if err != nil {
				return nil, err
			}
			backend.Checkout = &LiveGitCheckout{
				Git:         git,
				SessionID:   checkout.SessionID,
				ClientID:    checkout.ClientID,
				Epoch:       checkout.Epoch,
				StateDigest: checkout.StateDigest,
				HeadSHA:     checkout.HeadSHA,
			}
			if err := backend.Checkout.validate(); err != nil {
				return nil, err
			}
		}
		if persisted.Local.HistorySourceResultID != 0 {
			source, err := loadPersistedObjectResultByResultID[*GitRef](ctx, dec, persisted.Local.HistorySourceResultID, "git history source")
			if err != nil {
				return nil, err
			}
			backend.HistorySource = source
		}
		if persisted.Local.UpstreamResultID != 0 {
			upstream, err := loadPersistedObjectResultByResultID[*GitRepository](ctx, dec, persisted.Local.UpstreamResultID, "git upstream")
			if err != nil {
				return nil, err
			}
			backend.Upstream = upstream
			if err := backend.validateUpstream(); err != nil {
				return nil, err
			}
		}
		if base := persisted.Local.CheckoutBase; base != nil {
			if err := base.validate(); err != nil {
				return nil, err
			}
			parent, err := loadPersistedObjectResultByResultID[*GitRef](ctx, dec, base.ParentResultID, "git checkout parent")
			if err != nil {
				return nil, err
			}
			backend.CheckoutBase = &GitCheckoutBase{Parent: parent, CommitSHA: base.CommitSHA}
			if base.TreeResultID != 0 {
				tree, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, base.TreeResultID, "git checkout parent tree")
				if err != nil {
					return nil, err
				}
				backend.CheckoutBase.Tree = tree
				backend.CheckoutBase.Tree = backend.CheckoutBase.provenTree(ctx)
			}
		}
		// Validation depends on CheckoutBase, so run it once both are restored.
		if err := backend.validateHistorySource(ctx); err != nil {
			return nil, err
		}
		repo.Backend = backend
	case persistedGitRepositoryFormRemote:
		if persisted.Remote == nil {
			return nil, fmt.Errorf("decode persisted git repository: missing remote payload")
		}
		backend, err := decodePersistedRemoteGitRepository(ctx, dec, persisted.Remote)
		if err != nil {
			return nil, err
		}
		repo.Backend = backend
		repo.URL = dagql.NonNull(dagql.String(backend.URL.String()))
	default:
		return nil, fmt.Errorf("decode persisted git repository: unsupported form %q", persisted.Form)
	}
	return repo, nil
}

type persistedGitRefPayload struct {
	RepoResultID uint64 `json:"repoResultID"`
	Name         string `json:"name,omitempty"`
	SHA          string `json:"sha"`
}

func (ref *GitRef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if ref == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git ref: nil ref")
	}
	if ref.Ref == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git ref: missing ref")
	}
	repoID, err := encodePersistedObjectRef(enc, ref.Repo, "git ref repo")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	payloadJSON, err := json.Marshal(persistedGitRefPayload{
		RepoResultID: repoID,
		Name:         ref.Ref.Name,
		SHA:          ref.Ref.SHA,
	})
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted git ref payload: %w", err)
	}
	return encodePersistedObjectRawJSON(payloadJSON), nil
}

func (*GitRef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedGitRefPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted git ref payload: %w", err)
	}
	repo, err := loadPersistedObjectResultByResultID[*GitRepository](ctx, dec, persisted.RepoResultID, "git ref repo")
	if err != nil {
		return nil, err
	}
	ref := &gitutil.Ref{
		Name: persisted.Name,
		SHA:  persisted.SHA,
	}
	backend, err := repo.Self().Backend.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &GitRef{
		Repo:    repo,
		Backend: backend,
		Ref:     ref,
	}, nil
}

type persistedGitCommitPayload struct {
	RepoResultID uint64 `json:"repoResultID"`
	SHA          string `json:"sha"`
	FetchName    string `json:"fetchName,omitempty"`
}

func (commit *GitCommit) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if commit == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git commit: nil commit")
	}
	if commit.Ref == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git commit: missing ref")
	}
	if commit.Ref.SHA == "" {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted git commit: missing commit SHA")
	}
	repoID, err := encodePersistedObjectRef(enc, commit.Repo, "git commit repo")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	fetchName := ""
	if commit.FetchRef != nil {
		fetchName = commit.FetchRef.Name
	}
	payloadJSON, err := json.Marshal(persistedGitCommitPayload{
		RepoResultID: repoID,
		SHA:          commit.Ref.SHA,
		FetchName:    fetchName,
	})
	if err != nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("marshal persisted git commit payload: %w", err)
	}
	return encodePersistedObjectRawJSON(payloadJSON), nil
}

func (*GitCommit) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedGitCommitPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted git commit payload: %w", err)
	}
	repo, err := loadPersistedObjectResultByResultID[*GitRepository](ctx, dec, persisted.RepoResultID, "git commit repo")
	if err != nil {
		return nil, err
	}
	ref := &gitutil.Ref{SHA: persisted.SHA}
	fetchRef := ref
	if persisted.FetchName != "" {
		fetchRef = &gitutil.Ref{
			Name: persisted.FetchName,
			SHA:  persisted.SHA,
		}
	}
	backend, err := repo.Self().Backend.Get(ctx, fetchRef)
	if err != nil {
		return nil, err
	}
	return &GitCommit{
		Repo:     repo,
		Backend:  backend,
		Ref:      ref,
		FetchRef: fetchRef,
	}, nil
}

func (ref *GitRef) Tree(ctx context.Context, srv *dagql.Server, discardGitDir bool, depth int, includeTags bool) (*Directory, error) {
	return ref.Backend.Tree(ctx, srv, ref.Repo.Self().DiscardGitDir || discardGitDir, depth, includeTags, ref.Repo.Self().Remotes, ref.Repo.Self().UpstreamRemote)
}

func (commit *GitCommit) Tree(ctx context.Context, srv *dagql.Server, discardGitDir bool, depth int, includeTags bool) (*Directory, error) {
	if commit == nil || commit.Ref == nil {
		return nil, fmt.Errorf("git commit tree: missing commit")
	}
	prefetchDepth := depth
	if commit.Repo.Self().DiscardGitDir || discardGitDir {
		prefetchDepth = 1
	}
	if err := commit.prefetch(ctx, prefetchDepth, includeTags); err != nil {
		return nil, err
	}
	backend, err := commit.Repo.Self().Backend.Get(ctx, commit.Ref)
	if err != nil {
		return nil, err
	}
	return backend.Tree(ctx, srv, commit.Repo.Self().DiscardGitDir || discardGitDir, depth, includeTags, commit.Repo.Self().Remotes, commit.Repo.Self().UpstreamRemote)
}

func (commit *GitCommit) Metadata(ctx context.Context) (*GitCommitMetadata, error) {
	if commit == nil || commit.Ref == nil {
		return nil, fmt.Errorf("git commit metadata: missing commit")
	}
	if commit.Ref.SHA == "" {
		return nil, fmt.Errorf("git commit metadata: missing commit SHA")
	}
	if commit.Backend == nil {
		return nil, fmt.Errorf("git commit metadata: missing backend")
	}

	commit.metadataMu.Lock()
	defer commit.metadataMu.Unlock()
	if commit.metadata != nil {
		return commit.metadata, nil
	}

	var out []byte
	if ref, ok := commit.Backend.(*RemoteGitRef); ok {
		out = ref.repo.mirroredCommit(ctx, commit.Ref.SHA)
	}
	if out == nil {
		err := commit.Backend.mount(ctx, 1, false, func(ctx context.Context, git *gitutil.GitCLI) error {
			var err error
			out, err = git.Run(ctx, "cat-file", "commit", commit.Ref.SHA)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("read git commit metadata for %s: %w", commit.Ref.SHA, err)
		}
	}

	meta, err := parseGitCommitMetadata(commit.Ref.SHA, string(out))
	if err != nil {
		return nil, fmt.Errorf("read git commit metadata for %s: %w", commit.Ref.SHA, err)
	}
	commit.metadata = meta
	return meta, nil
}

// PrefillMetadata seeds the commit's cached metadata, so that reading its
// fields doesn't have to mount the repository again. Metadata that has already
// been read wins; it was read from the same commit object either way.
func (commit *GitCommit) PrefillMetadata(meta *GitCommitMetadata) {
	if commit == nil || meta == nil {
		return
	}
	commit.metadataMu.Lock()
	defer commit.metadataMu.Unlock()
	if commit.metadata == nil {
		commit.metadata = meta
	}
}

func (commit *GitCommit) prefetch(ctx context.Context, depth int, includeTags bool) error {
	return commit.Mount(ctx, depth, includeTags, nil)
}

// Mount mounts the commit's repository with this commit available at the
// requested depth, running fn with a context descending from ctx (see
// GitRepositoryBackend.mount).
func (commit *GitCommit) Mount(ctx context.Context, depth int, includeTags bool, fn func(context.Context, *gitutil.GitCLI) error) error {
	if commit == nil || commit.Backend == nil {
		return fmt.Errorf("git commit: missing backend")
	}
	if fn == nil {
		fn = func(context.Context, *gitutil.GitCLI) error { return nil }
	}
	return commit.Backend.mount(ctx, depth, includeTags, fn)
}

func (commit *GitCommit) MessageHeadline(ctx context.Context) (string, error) {
	meta, err := commit.Metadata(ctx)
	if err != nil {
		return "", err
	}
	headline, _, _ := strings.Cut(meta.Message, "\n")
	return headline, nil
}

func (commit *GitCommit) MessageBody(ctx context.Context) (string, error) {
	meta, err := commit.Metadata(ctx)
	if err != nil {
		return "", err
	}
	_, body, ok := strings.Cut(meta.Message, "\n")
	if !ok {
		return "", nil
	}
	return strings.TrimPrefix(body, "\n"), nil
}

func parseGitCommitMetadata(sha string, raw string) (*GitCommitMetadata, error) {
	headers, message, _ := strings.Cut(raw, "\n\n")
	meta := &GitCommitMetadata{
		SHA:      sha,
		ShortSHA: sha,
		Message:  strings.TrimSuffix(message, "\n"),
		rawBytes: len(raw),
	}
	if len(sha) > 7 {
		meta.ShortSHA = sha[:7]
	}

	for _, line := range strings.Split(headers, "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch key {
		case "tree":
			if meta.TreeSHA == "" {
				meta.TreeSHA = value
			}
		case "parent":
			meta.ParentSHAs = append(meta.ParentSHAs, value)
		case "author":
			sig, err := parseGitCommitSignature(value)
			if err != nil {
				return nil, fmt.Errorf("parse author: %w", err)
			}
			meta.AuthorName = sig.Name
			meta.AuthorEmail = sig.Email
			meta.AuthoredDate = sig.Date
		case "committer":
			sig, err := parseGitCommitSignature(value)
			if err != nil {
				return nil, fmt.Errorf("parse committer: %w", err)
			}
			meta.CommitterName = sig.Name
			meta.CommitterEmail = sig.Email
			meta.CommittedDate = sig.Date
		}
	}

	if meta.TreeSHA == "" {
		return nil, fmt.Errorf("missing tree")
	}
	if meta.AuthorName == "" || meta.AuthorEmail == "" || meta.AuthoredDate == "" {
		return nil, fmt.Errorf("missing author metadata")
	}
	if meta.CommitterName == "" || meta.CommitterEmail == "" || meta.CommittedDate == "" {
		return nil, fmt.Errorf("missing committer metadata")
	}
	return meta, nil
}

type gitCommitSignature struct {
	Name  string
	Email string
	Date  string
}

func parseGitCommitSignature(raw string) (gitCommitSignature, error) {
	nameEnd := strings.LastIndex(raw, " <")
	emailEnd := strings.LastIndex(raw, "> ")
	if nameEnd < 0 || emailEnd < nameEnd {
		return gitCommitSignature{}, fmt.Errorf("invalid signature %q", raw)
	}
	name := raw[:nameEnd]
	email := raw[nameEnd+2 : emailEnd]
	dateParts := strings.Fields(raw[emailEnd+2:])
	if len(dateParts) != 2 {
		return gitCommitSignature{}, fmt.Errorf("invalid signature date %q", raw)
	}
	seconds, err := strconv.ParseInt(dateParts[0], 10, 64)
	if err != nil {
		return gitCommitSignature{}, fmt.Errorf("parse timestamp: %w", err)
	}
	// git tolerates malformed and oversized timezone offsets in commit
	// objects, and imported history commonly has them; the timestamp itself
	// is still exact, so degrade to UTC rather than failing the commit (and
	// with it any log containing the commit)
	loc := time.UTC
	if offset, ok := parseGitTimezoneOffset(dateParts[1]); ok {
		loc = time.FixedZone(dateParts[1], offset)
	}
	return gitCommitSignature{
		Name:  name,
		Email: email,
		Date:  time.Unix(seconds, 0).In(loc).Format(time.RFC3339),
	}, nil
}

// parseGitTimezoneOffset parses a timezone offset the way git does: a sign
// followed by decimal digits interpreted as hours*100+minutes, so oversized
// forms like +051800 (git renders it as +518:00) are accepted. Offsets that
// RFC3339 cannot represent (beyond +/-23:59) report !ok so the caller can
// fall back to UTC.
func parseGitTimezoneOffset(raw string) (int, bool) {
	if len(raw) < 2 || (raw[0] != '+' && raw[0] != '-') {
		return 0, false
	}
	n, err := strconv.Atoi(raw[1:])
	if err != nil || n < 0 {
		return 0, false
	}
	offset := ((n/100)*60 + n%100) * 60
	if raw[0] == '-' {
		offset = -offset
	}
	if offset <= -24*60*60 || offset >= 24*60*60 {
		return 0, false
	}
	return offset, true
}

// doGitCheckout performs a git checkout using the given git helper.
//
// remotes are written into the checkout's configuration (remote.<name>.url
// and remote.<name>.pushurl), so the result stays resolvable by remote-aware
// tooling; the checkout itself always fetches from cloneURL.
//
// The provided git dir should *always* be empty.
func doGitCheckout(
	ctx context.Context,
	checkoutGit *gitutil.GitCLI,
	remotes []GitRemote,
	cloneURL string,
	ref *gitutil.Ref,
	depth int,
	discardGitDir bool,
) error {
	tmpref, err := fetchGitCheckout(ctx, checkoutGit, cloneURL, ref, depth)
	if err != nil {
		return err
	}
	return finishGitCheckout(ctx, checkoutGit, remotes, cloneURL, ref, discardGitDir, tmpref, gitCheckoutFresh)
}

// fetchGitCheckout initializes the checkout and copies ref's objects from
// cloneURL into a temporary ref. This is the only phase of a checkout that
// reads the source: a caller borrowing a locked mirror only needs to hold it
// until this returns. Fetching from a file:// URL goes through the pack
// transport, so the checkout owns full copies of its objects, with no
// alternates or hardlinks back to the source.
func fetchGitCheckout(ctx context.Context, checkoutGit *gitutil.GitCLI, cloneURL string, ref *gitutil.Ref, depth int) (string, error) {
	_, err := checkoutGit.Run(ctx, "-c", "init.defaultBranch=main", "init")
	if err != nil {
		return "", err
	}

	tmpref := "refs/dagger.tmp/" + rand.Text()

	// TODO: maybe this should use --no-tags by default, but that's a breaking change :(
	// also, we currently don't do any special work to ensure that the fetched
	// tags are consistent with the GitRepository.Remote (oops)
	//
	// A source whose history is cut, such as the reconstruction of a shallow
	// clone, cuts the checkout's at the same commits. Without --update-shallow
	// git fetches the objects but refuses the ref, and the checkout has
	// commits whose parents it lacks.
	args := []string{"fetch", "-u", "--update-shallow"}
	if depth > 0 {
		args = append(args, fmt.Sprintf("--depth=%d", depth))
	}
	args = append(args, cloneURL)
	args = append(args, ref.SHA+":"+tmpref)
	_, err = checkoutGit.Run(ctx, args...)
	if err != nil {
		return "", err
	}
	return tmpref, nil
}

// gitCheckoutReuse says what a checkout inherits rather than writes itself.
type gitCheckoutReuse int

const (
	// gitCheckoutFresh: the caller copied the objects into an empty
	// repository (fetchGitCheckout, or copyGitCheckout from a locked
	// mirror); finishGitCheckout writes everything else.
	gitCheckoutFresh gitCheckoutReuse = iota
	// gitCheckoutInheritedObjects: the object database was not written by
	// this checkout (see cowGitCheckout). Its files keep their timestamps,
	// since changing them would copy every inherited pack up into a new
	// snapshot layer.
	gitCheckoutInheritedObjects
	// gitCheckoutInheritedWorktree: the objects and the worktree are
	// inherited, the worktree already holding exactly ref's tree with
	// normalized timestamps (see cowGitCheckout's delta mode). Only the
	// metadata is written: refs as the checkout would leave them (see
	// gitCheckoutRefs), the index, and their timestamps.
	gitCheckoutInheritedWorktree
)

// copyGitCheckout is fetchGitCheckout from a borrowed source repository (a
// remote's mirror, under its lock). A full-history checkout copies its
// objects with pack-objects instead (see packGitClosure), falling back to the
// fetch on any failure; gitDir, the checkout's git directory, is discarded
// whole before the fallback. The result is the same either way: ref's
// history in the checkout's own object database under the returned tmpref,
// and the tags a fetch would have followed. method reports which copy ran.
func copyGitCheckout(ctx context.Context, checkoutGit, source *gitutil.GitCLI, gitDir string, ref *gitutil.Ref, depth int, fetched *gitMirrorFetch) (tmpref, method string, _ error) {
	sourceURL, err := source.URL(ctx)
	if err != nil {
		return "", "", fmt.Errorf("could not find git dir: %w", err)
	}
	var pack, discard func(context.Context) error
	switch {
	case depth <= 0:
		pack = func(ctx context.Context) (err error) {
			tmpref, err = packGitCheckout(ctx, checkoutGit, source, ref)
			return err
		}
	case fetched != nil && fetched.sha == ref.SHA && fetched.depth == depth:
		pack = func(ctx context.Context) (err error) {
			tmpref, err = fetchedGitCheckout(ctx, checkoutGit, gitDir, fetched)
			return err
		}
	}
	if pack != nil {
		discard = func(context.Context) error {
			tmpref = ""
			return os.RemoveAll(gitDir)
		}
	}
	method, err = copyGitObjects(ctx, "checkout", pack, discard, func(ctx context.Context) (err error) {
		tmpref, err = fetchGitCheckout(ctx, checkoutGit, sourceURL, ref, depth)
		return err
	})
	return tmpref, method, err
}

// fetchedGitCheckout initializes the checkout like fetchGitCheckout and gives
// it the pack and shallow file that fetching the same commit at the same
// depth into an empty mirror just wrote: a fetch from the mirror would write
// the same objects and boundaries again, re-indexing every object of the
// pack, where copying it needs none.
func fetchedGitCheckout(ctx context.Context, checkoutGit *gitutil.GitCLI, gitDir string, fetched *gitMirrorFetch) (string, error) {
	if _, err := checkoutGit.Run(ctx, "-c", "init.defaultBranch=main", "init"); err != nil {
		return "", err
	}
	packDir := filepath.Join(gitDir, "objects", "pack")
	for _, ext := range []string{".pack", ".idx", ".rev"} {
		src := fetched.pack + ext
		if ext == ".rev" {
			if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err := copyGitFile(src, filepath.Join(packDir, filepath.Base(src))); err != nil {
			return "", err
		}
	}
	if err := copyGitFile(filepath.Join(fetched.gitDir, "shallow"), filepath.Join(gitDir, "shallow")); err != nil {
		return "", err
	}
	tmpref := "refs/dagger.tmp/" + rand.Text()
	if _, err := checkoutGit.Run(ctx, "update-ref", tmpref, fetched.sha); err != nil {
		return "", err
	}
	return tmpref, nil
}

// copyGitFile copies src to the new file dst with src's permissions.
func copyGitFile(src, dst string) (rerr error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, out.Close()) }()
	_, err = io.Copy(out, in)
	return err
}

// packGitCheckout initializes the checkout like fetchGitCheckout and gives it
// ref's complete history with pack-objects, plus what the fetch's tag
// auto-following would have added: every tag in source whose peeled object
// is in that history, as refs/tags/<name> with its tag object. Refs are only
// written, in one transaction, once all objects are in place.
func packGitCheckout(ctx context.Context, checkoutGit, source *gitutil.GitCLI, ref *gitutil.Ref) (string, error) {
	if _, err := checkoutGit.Run(ctx, "-c", "init.defaultBranch=main", "init"); err != nil {
		return "", err
	}
	copier, err := newGitPackCopy(ctx, checkoutGit, source)
	if err != nil {
		return "", err
	}
	// List the tags first: a source the copy cannot follow tags from falls
	// back to the fetch before packing a history it would throw away.
	candidates, err := gitTagCandidates(ctx, source)
	if err != nil {
		return "", err
	}
	if err := copier.pack(ctx, []string{ref.SHA}, true); err != nil {
		return "", err
	}
	tags, err := gitFollowedTags(ctx, checkoutGit, candidates)
	if err != nil {
		return "", err
	}
	var tagObjects []string
	for _, tag := range tags {
		if tag.annotated {
			tagObjects = append(tagObjects, tag.oid)
		}
	}
	if len(tagObjects) > 0 {
		if err := copier.pack(ctx, tagObjects, false); err != nil {
			return "", fmt.Errorf("pack followed tags: %w", err)
		}
	}
	tmpref := "refs/dagger.tmp/" + rand.Text()
	var updates strings.Builder
	updates.WriteString("create " + tmpref + " " + ref.SHA + "\n")
	for _, tag := range tags {
		updates.WriteString("create " + tag.name + " " + tag.oid + "\n")
	}
	if _, err := checkoutGit.RunWithStdin(ctx, strings.NewReader(updates.String()), "update-ref", "--stdin"); err != nil {
		return "", err
	}
	return tmpref, nil
}

// gitSubmoduleCLI is the client that updates the submodules of the checkout of
// checkoutGit, and whether there is anything to update.
//
// Updating submodules runs git-submodule, a shell script, and fetches from the
// URLs of the .gitmodules file over the network, which no view of a
// repository provides. So a checkout whose commands are confined (it was made
// from a repository of a client's) is updated by a client that is not, and only
// when its index has a submodule: with none, the update does nothing. The
// checkout is a repository that the engine made, with its own configuration.
func gitSubmoduleCLI(ctx context.Context, checkoutGit *gitutil.GitCLI) (*gitutil.GitCLI, bool, error) {
	if _, confined := checkoutGit.View(); !confined {
		return checkoutGit, true, nil
	}
	index, err := checkoutGit.Run(ctx, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, false, err
	}
	for entry := range bytes.SplitSeq(index, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			return checkoutGit.New(gitutil.WithoutConfinement()), true, nil
		}
	}
	return nil, false, nil
}

type gitFollowedTag struct {
	name      string
	oid       string
	annotated bool
	// peeled is the object the tag points at, through its tag object.
	peeled string
}

// gitTagCandidates lists every tag in source, with the object each peels to.
// It refuses tags of tags, which only the fetch follows.
func gitTagCandidates(ctx context.Context, source *gitutil.GitCLI) ([]gitFollowedTag, error) {
	// %(object)/%(type) name what an annotated tag points at directly, and
	// %(*objectname) what it peels to. Ref names cannot contain spaces, so
	// splitting keeps a lightweight tag's empty fields in place.
	out, err := source.Run(ctx, "for-each-ref", "--format=%(objectname) %(objecttype) %(type) %(*objectname) %(refname)", "refs/tags/")
	if err != nil {
		return nil, err
	}
	var candidates []gitFollowedTag
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) != 5 {
			return nil, fmt.Errorf("unexpected tag listing %q", line)
		}
		tag := gitFollowedTag{name: fields[4], oid: fields[0], peeled: fields[0]}
		if fields[1] == "tag" {
			if fields[2] == "tag" {
				return nil, fmt.Errorf("tag %s points at another tag", tag.name)
			}
			tag.annotated = true
			tag.peeled = fields[3]
		}
		candidates = append(candidates, tag)
	}
	return candidates, nil
}

// gitFollowedTags selects the candidates a fetch into dest would follow
// automatically: those whose peeled object dest now has.
func gitFollowedTags(ctx context.Context, dest *gitutil.GitCLI, candidates []gitFollowedTag) ([]gitFollowedTag, error) {
	peeled := make([]string, len(candidates))
	for i, tag := range candidates {
		peeled[i] = tag.peeled
	}
	present, err := gitObjectsPresent(ctx, dest, peeled)
	if err != nil {
		return nil, err
	}
	var tags []gitFollowedTag
	for _, tag := range candidates {
		if present[tag.peeled] {
			tags = append(tags, tag)
		}
	}
	return tags, nil
}

// finishGitCheckout materializes a ref whose objects are already available.
// tmpref is set only when the caller fetched the objects into a temporary ref.
// cloneURL is only used in error messages. After fetchGitCheckout (or
// copyGitCheckout) the checkout owns its objects, so this may run after a
// borrowed mirror has been released.
func finishGitCheckout(
	ctx context.Context,
	checkoutGit *gitutil.GitCLI,
	remotes []GitRemote,
	cloneURL string,
	ref *gitutil.Ref,
	discardGitDir bool,
	tmpref string,
	reuse gitCheckoutReuse,
) error {
	checkoutDirGit, err := checkoutGit.GitDir(ctx)
	if err != nil {
		return fmt.Errorf("could not find git dir: %w", err)
	}
	switch reuse {
	case gitCheckoutInheritedWorktree:
		if err := gitCheckoutRefs(ctx, checkoutGit, ref); err != nil {
			return fmt.Errorf("failed to checkout remote %s: %w", cloneURL, err)
		}
	default:
		if err := gitCheckoutOnce(ctx, checkoutGit, ref); err != nil {
			return fmt.Errorf("failed to checkout remote %s: %w", cloneURL, err)
		}
	}
	for _, remote := range remotes {
		if err := writeGitCheckoutRemote(ctx, checkoutGit, remote); err != nil {
			return err
		}
	}
	if tmpref != "" {
		_, err = checkoutGit.Run(ctx, "update-ref", "-d", tmpref)
		if err != nil {
			return fmt.Errorf("failed to delete tmp ref: %w", err)
		}
	}
	_, err = checkoutGit.Run(ctx, "reflog", "expire", "--all", "--expire=now")
	if err != nil {
		return fmt.Errorf("failed to expire reflog: %w", err)
	}

	if err := os.Remove(filepath.Join(checkoutDirGit, "FETCH_HEAD")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove FETCH_HEAD: %w", err)
	}

	// TODO: this feels completely out-of-sync from how we do the rest
	// of the clone - caching will not be as great here
	subArgs := []string{"submodule", "update", "--init", "--recursive", "--depth=1"}
	submoduleGit, hasSubmodules, err := gitSubmoduleCLI(ctx, checkoutGit)
	if err != nil {
		return fmt.Errorf("failed to update submodules: %w", err)
	}
	if hasSubmodules {
		if _, err := submoduleGit.Run(ctx, subArgs...); err != nil {
			if errors.Is(err, gitutil.ErrShallowNotSupported) {
				subArgs = slices.DeleteFunc(subArgs, func(s string) bool {
					return strings.HasPrefix(s, "--depth")
				})
				_, err = submoduleGit.Run(ctx, subArgs...)
			}
			if err != nil {
				return fmt.Errorf("failed to update submodules: %w", err)
			}
		}
	}

	if !discardGitDir {
		if _, err := checkoutGit.Run(ctx, "read-tree", "HEAD"); err != nil {
			return fmt.Errorf("failed to normalize git index: %w", err)
		}
	}

	checkoutDir, err := checkoutGit.WorkTree(ctx)
	if err != nil {
		return fmt.Errorf("could not find worktree: %w", err)
	}
	// Each file's time comes from its object ID, which the index holds, and a
	// submodule's files' from the submodule's own index below .git. So the
	// listing is read before .git is removed. An inherited worktree was timed
	// when its own checkout was made: only the metadata just written needs it.
	var objects gitCheckoutObjects
	if reuse != gitCheckoutInheritedWorktree {
		objects, err = readGitCheckoutObjects(ctx, checkoutGit.New(gitutil.WithDir(checkoutDir)))
		if err != nil {
			return err
		}
	}

	if discardGitDir {
		if err := os.RemoveAll(checkoutDirGit); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to remove .git: %w", err)
		}
	}

	switch reuse {
	case gitCheckoutInheritedObjects:
		if !discardGitDir {
			return normalizeGitCheckoutTimes(ctx, checkoutDir, filepath.Join(checkoutDirGit, "objects"), objects)
		}
	case gitCheckoutInheritedWorktree:
		if discardGitDir {
			return nil
		}
		return normalizeGitCheckoutTimes(ctx, checkoutDirGit, filepath.Join(checkoutDirGit, "objects"), nil)
	}
	return normalizeGitCheckoutTimes(ctx, checkoutDir, "", objects)
}

// normalizeGitCheckoutTimes sets every timestamp below checkoutDir, except
// below skip, to gitCheckoutTime, except those of the files and symlinks that
// objects names: each of those gets the time of its object ID (gitObjectTime).
// The keys of objects are paths relative to checkoutDir.
func normalizeGitCheckoutTimes(ctx context.Context, checkoutDir, skip string, objects gitCheckoutObjects) (rerr error) {
	_, span := Tracer(ctx).Start(ctx, "normalize checkout timestamps", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	fixedTime := gitCheckoutTimes()
	var paths, objectPaths int
	defer func() {
		span.SetAttributes(
			attribute.Int("dagger.git.checkout.normalized_paths", paths),
			attribute.Int("dagger.git.checkout.object_time_paths", objectPaths),
		)
	}()
	// Identify the skipped directory by inode, not by spelling: a path
	// mismatch here would silently copy every inherited pack up.
	var skipInfo os.FileInfo
	if skip != "" {
		info, err := os.Lstat(skip)
		if err != nil {
			return err
		}
		skipInfo = info
	}
	if err := filepath.WalkDir(checkoutDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if skipInfo != nil && entry.IsDir() && entry.Name() == skipInfo.Name() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if os.SameFile(info, skipInfo) {
				return filepath.SkipDir
			}
		}
		paths++
		times := fixedTime
		if len(objects) > 0 && !entry.IsDir() {
			rel, err := filepath.Rel(checkoutDir, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if _, ok := objects[rel]; ok {
				if times, err = objects.timesOf(rel); err != nil {
					return err
				}
				objectPaths++
			}
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW)
	}); err != nil {
		return fmt.Errorf("failed to normalize checkout timestamps: %w", err)
	}
	return nil
}

// gitCheckoutWorkers bounds Git's parallel checkout per process: concurrent
// checkouts each spawn their own workers.
const gitCheckoutWorkers = 4

// gitCheckoutOnce leaves the same HEAD, refs, index and worktree as a
// checkout of ref followed by reset --hard to its commit, but writes the
// worktree only once, with parallel workers. The reset only matters when
// the checkout finds HEAD already on the branch (the unborn default branch),
// where it switches nothing and leaves the worktree empty; otherwise it
// rewrites, or re-reads, every file just checked out. checkout -f populates
// the worktree in both cases. The reset's one other trace is ORIG_HEAD, its
// previous HEAD: already ref.SHA.
func gitCheckoutOnce(ctx context.Context, checkoutGit *gitutil.GitCLI, ref *gitutil.Ref) error {
	git := checkoutGit.New(gitutil.WithArgs("-c", fmt.Sprintf("checkout.workers=%d", gitCheckoutWorkers)))
	if ref.Name == "" {
		_, err := git.Run(ctx, "checkout", ref.SHA)
		return err
	}
	if _, err := git.Run(ctx, "update-ref", ref.Name, ref.SHA); err != nil {
		return err
	}
	if _, err := git.Run(ctx, "checkout", "-f", strings.TrimPrefix(ref.Name, "refs/heads/")); err != nil {
		return err
	}
	_, err := git.Run(ctx, "update-ref", "--no-deref", "ORIG_HEAD", ref.SHA)
	return err
}

// gitCheckoutRefsSupported reports whether gitCheckoutRefs reproduces the
// checkout of a ref with this name: detached commits, branches, tags, and
// commit IDs kept as names. Anything else (HEAD, or a name the checkout
// resolves some other way) needs the real checkout.
func gitCheckoutRefsSupported(ref *gitutil.Ref) bool {
	return ref.Name == "" || ref.Name == ref.SHA ||
		strings.HasPrefix(ref.Name, "refs/heads/") || strings.HasPrefix(ref.Name, "refs/tags/")
}

// gitCheckoutRefs leaves HEAD and the refs as gitCheckoutOnce does, from an
// unborn repository, without touching the index or worktree: the caller has
// already put them in place. The checkout of a branch attaches HEAD to it,
// of anything else detaches HEAD at the commit; with a name, the reset (or
// its stand-in) also records ORIG_HEAD.
func gitCheckoutRefs(ctx context.Context, git *gitutil.GitCLI, ref *gitutil.Ref) error {
	if !gitCheckoutRefsSupported(ref) {
		return fmt.Errorf("cannot reproduce the checkout of %q", ref.Name)
	}
	message := "checkout: moving from main to " + ref.SHA
	if ref.Name == "" {
		_, err := git.Run(ctx, "update-ref", "--no-deref", "-m", message, "HEAD", ref.SHA)
		return err
	}
	if _, err := git.Run(ctx, "update-ref", ref.Name, ref.SHA); err != nil {
		return err
	}
	if branch, ok := strings.CutPrefix(ref.Name, "refs/heads/"); ok {
		if _, err := git.Run(ctx, "symbolic-ref", "-m", "checkout: moving from main to "+branch, "HEAD", ref.Name); err != nil {
			return err
		}
	} else if _, err := git.Run(ctx, "update-ref", "--no-deref", "-m", message, "HEAD", ref.SHA); err != nil {
		return err
	}
	_, err := git.Run(ctx, "update-ref", "--no-deref", "ORIG_HEAD", ref.SHA)
	return err
}

// writeGitCheckoutRemote records one remote in a checkout's configuration:
// its fetch URL (when known) and its push destination, if any.
func writeGitCheckoutRemote(ctx context.Context, checkoutGit *gitutil.GitCLI, remote GitRemote) error {
	if remote.Name == "" || (remote.URL == "" && remote.PushURL == "") {
		return nil
	}
	if remote.URL != "" {
		if _, err := checkoutGit.Run(ctx, "remote", "add", "--", remote.Name, remote.URL); err != nil {
			return fmt.Errorf("failed to add remote %s: %w", remote.Name, err)
		}
	}
	if remote.PushURL != "" {
		if _, err := checkoutGit.Run(ctx, "config", "remote."+remote.Name+".pushurl", remote.PushURL); err != nil {
			return fmt.Errorf("failed to set remote %s push URL: %w", remote.Name, err)
		}
	}
	return nil
}

// gitRepositoryKey identifies the repository that serves the objects of repo's
// refs. Remote repositories that reach one remote in the same way are the same
// one, whichever refs each of them listed or pinned.
func gitRepositoryKey(ctx context.Context, repo dagql.ObjectResult[*GitRepository]) ([]string, error) {
	if remote, ok := repo.Self().Backend.(*RemoteGitRepository); ok {
		return remote.accessKey(ctx)
	}
	dgst, err := dagql.ValueDigest(ctx, repo)
	if err != nil {
		return nil, err
	}
	return []string{dgst.String()}, nil
}

// mountRefs mounts the given refs with their full history and calls fn with a
// GitCLI positioned in a repository containing all of them, along with their
// resolved commit SHAs (in the same order as refs).
//
// Refs sharing a repository are mounted together. Refs from different local
// repositories share their cached objects read-only; others use refJoin.
// fn runs with the context of the mount that holds the objects it reads.
func mountRefs(ctx context.Context, refs []*GitRef, fn func(ctx context.Context, git *gitutil.GitCLI, shas []string) error) error {
	if len(refs) == 0 {
		return fmt.Errorf("mount refs: no refs given")
	}
	// A single ref needs neither repository identity nor a joined object store.
	if len(refs) == 1 {
		return refs[0].Backend.mount(ctx, 0, false, func(ctx context.Context, git *gitutil.GitCLI) error {
			return fn(ctx, git, []string{refs[0].Ref.SHA})
		})
	}

	shas := make([]string, len(refs))
	backends := make([]GitRefBackend, len(refs))
	sameRepo := true
	var repoKey []string
	for i, ref := range refs {
		shas[i] = ref.Ref.SHA
		backends[i] = ref.Backend

		key, err := gitRepositoryKey(ctx, ref.Repo)
		if err != nil {
			return fmt.Errorf("mount refs: ref %d repository: %w", i+1, err)
		}
		if i == 0 {
			repoKey = key
		} else if !slices.Equal(key, repoKey) {
			sameRepo = false
		}
	}

	if sameRepo { // fast-path, just grab all the refs from the same repo
		// depth 0 = full fetch, so that history is available
		return refs[0].Repo.Self().Backend.mount(ctx, 0, false, backends, func(ctx context.Context, git *gitutil.GitCLI) error {
			return fn(ctx, git, shas)
		})
	}

	// The paths below only borrow local object stores or private joins:
	// their reads hold no mount whose telemetry fn needs to nest under.
	localFn := func(git *gitutil.GitCLI, shas []string) error {
		return fn(ctx, git, shas)
	}
	if handled, err := mountOwnedShallowHistory(ctx, refs, localFn); err != nil || handled {
		return err
	}
	if handled, err := mountRefsWithLocalDonor(ctx, refs, localFn); err != nil || handled {
		return err
	}
	historyRefs, err := nativeParentHistoryRefs(ctx, refs)
	if err != nil {
		return err
	}
	allLocal := true
	for _, ref := range historyRefs {
		if _, ok := ref.Backend.(*LocalGitRef); !ok {
			allLocal = false
			break
		}
	}
	if allLocal {
		err := mountCachedGitRefs(ctx, historyRefs, localFn)
		if !errors.Is(err, errShallowCachedGitHistory) {
			return err
		}
	}

	git, shas, cleanup, err := refJoin(ctx, refs)
	if err != nil {
		return err
	}
	defer cleanup()

	return fn(ctx, git, shas)
}

func MergeBase(ctx context.Context, ref1 *GitRef, ref2 *GitRef) (*GitRef, error) {
	var mergeBase string
	err := mountRefs(ctx, []*GitRef{ref1, ref2}, func(ctx context.Context, git *gitutil.GitCLI, shas []string) error {
		out, err := git.Run(ctx, append([]string{"merge-base"}, shas...)...)
		if err != nil {
			return fmt.Errorf("git merge-base failed: %w", err)
		}
		mergeBase = strings.TrimSpace(string(out))
		return nil
	})
	if err != nil {
		return nil, err
	}

	ref := &gitutil.Ref{SHA: mergeBase}
	backend, err := ref1.Repo.Self().Backend.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &GitRef{Repo: ref1.Repo, Backend: backend, Ref: ref}, nil
}

type GitLogOptions struct {
	// Limit is the maximum number of commits to return. Must be at least 1.
	Limit int
	// Paths restricts the log to commits touching any of these repo-root-relative
	// paths.
	Paths []string
	// Base excludes commits reachable from this ref, i.e. base..ref.
	Base *GitRef
}

// Log returns metadata for the commits reachable from the ref, newest first,
// starting with the ref's own commit.
func (ref *GitRef) Log(ctx context.Context, opts GitLogOptions) ([]*GitCommitMetadata, error) {
	if ref == nil || ref.Ref == nil {
		return nil, fmt.Errorf("git log: missing ref")
	}
	if opts.Limit < 1 {
		return nil, fmt.Errorf("git log: limit must be at least 1, got %d", opts.Limit)
	}

	refs := []*GitRef{ref}
	if opts.Base != nil {
		refs = append(refs, opts.Base)
	}

	var commits []*GitCommitMetadata
	// Without filtering, at most Limit generations can contribute to the first
	// Limit commits, so remote mirrors need only fetch that deep. Local
	// repositories ignore depth: their first mount already has all the history
	// there is, and a shallow boundary there cannot be deepened by retrying.
	bounded := opts.Base == nil && len(opts.Paths) == 0
	_, local := ref.Backend.(*LocalGitRef)
	needsFullHistory := false
	readLog := func(ctx context.Context, git *gitutil.GitCLI, shas []string) error {
		args := []string{"rev-list", "-n", strconv.Itoa(opts.Limit), shas[0]}
		if len(shas) > 1 {
			args = append(args, "^"+shas[1])
		}
		if len(opts.Paths) > 0 {
			args = append(args, "--")
			args = append(args, opts.Paths...)
		}
		out, err := git.Run(ctx, args...)
		if err != nil {
			return fmt.Errorf("git rev-list failed: %w", err)
		}

		logSHAs := strings.Fields(string(out))
		if bounded && !local && !needsFullHistory {
			// A shared mirror can have uneven shallow boundaries (for example,
			// a merge's second parent fetched separately). The mount's depth
			// estimate alone does not guarantee this walk is complete.
			needsFullHistory, err = gitLogReachesShallowBoundary(ctx, git, logSHAs, opts.Limit)
			if err != nil || needsFullHistory {
				return err
			}
		}

		// read every commit while the repo is still mounted, rather than leaving
		// each one to mount again on demand
		for _, sha := range logSHAs {
			raw, err := git.Run(ctx, "cat-file", "commit", sha)
			if err != nil {
				return fmt.Errorf("read git commit metadata for %s: %w", sha, err)
			}
			meta, err := parseGitCommitMetadata(sha, string(raw))
			if err != nil {
				return fmt.Errorf("read git commit metadata for %s: %w", sha, err)
			}
			commits = append(commits, meta)
		}
		return nil
	}

	var err error
	if bounded {
		// Avoid unshallowing an entire remote just to read a short log. Path
		// filters and base exclusions need full history.
		err = ref.Backend.mount(ctx, opts.Limit, false, func(ctx context.Context, git *gitutil.GitCLI) error {
			return readLog(ctx, git, []string{ref.Ref.SHA})
		})
	} else {
		needsFullHistory = true
	}
	if err == nil && needsFullHistory {
		err = mountRefs(ctx, refs, readLog)
	}
	if err != nil {
		return nil, err
	}
	return commits, nil
}

// gitLogReachesShallowBoundary reports whether the bounded walk may have omitted
// ancestors. The final commit need not have traversable parents when the limit
// was reached: its metadata is read from the raw object, not the shallow graph.
func gitLogReachesShallowBoundary(ctx context.Context, git *gitutil.GitCLI, shas []string, limit int) (bool, error) {
	if len(shas) == limit {
		shas = shas[:len(shas)-1]
	}
	if len(shas) == 0 {
		return false, nil
	}
	// Linked worktrees keep shallow boundaries in the common directory, not
	// their own git directory. Let Git resolve the effective shallow file.
	shallowPath, err := git.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "shallow")
	if err != nil {
		return false, err
	}
	shallow, err := gitReadFile(git, strings.TrimSuffix(string(shallowPath), "\n"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read git shallow boundaries: %w", err)
	}
	boundaries := make(map[string]struct{})
	for _, sha := range strings.Fields(string(shallow)) {
		boundaries[sha] = struct{}{}
	}
	for _, sha := range shas {
		if _, ok := boundaries[sha]; ok {
			return true, nil
		}
	}
	return false, nil
}

var errShallowCachedGitHistory = errors.New("cannot share shallow git history")

// mountCachedGitRefs borrows object databases for the duration of fn, without
// fetching or copying any objects. Only use this for local, read-only mounts:
// recursively mounting remote refs can deadlock on a shared mirror lock.
func mountCachedGitRefs(ctx context.Context, refs []*GitRef, fn func(*gitutil.GitCLI, []string) error) error {
	var objects []string
	var shas []string
	var mounted []*gitutil.GitCLI
	var objectFormat string
	var mountNext func(context.Context, int) error
	mountNext = func(ctx context.Context, i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i == len(refs) {
			return withGitObjectView(ctx, gitViewPaths(mounted...), objects, objectFormat, func(git *gitutil.GitCLI) error {
				return fn(git, shas)
			})
		}
		return refs[i].Backend.mount(ctx, 0, false, func(ctx context.Context, git *gitutil.GitCLI) error {
			shallow, err := git.Run(ctx, "rev-parse", "--is-shallow-repository")
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(shallow)) != "false" {
				// Alternates share objects, not shallow boundaries. Dropping the
				// boundaries invents history; unioning them can truncate another
				// source's complete history. Leave shallow inputs to refJoin.
				return errShallowCachedGitHistory
			}
			format, err := git.Run(ctx, "rev-parse", "--show-object-format")
			if err != nil {
				return err
			}
			if i == 0 {
				objectFormat = strings.TrimSpace(string(format))
			} else if strings.TrimSpace(string(format)) != objectFormat {
				return fmt.Errorf("cannot compare git repositories with different object formats")
			}
			// --git-path resolves the common directory for linked worktrees.
			// Strip only the output terminator: whitespace can be part of a path.
			path, err := git.Run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects")
			if err != nil {
				return err
			}
			objects = append(objects, strings.TrimSuffix(string(path), "\n"))
			shas = append(shas, refs[i].Ref.SHA)
			mounted = append(mounted, git)
			return mountNext(ctx, i+1)
		})
	}
	return mountNext(ctx, 0)
}

// withGitObjectView creates only private repository metadata. Every source
// object database (including its own alternates) stays read-only and mounted
// until the callback returns. No refs or configuration are imported.
//
// readable are the paths that the commands of the view see of the sources:
// the view reads the sources' objects (and their own alternates) only there.
// There are none when no source is confined, and the view is not confined
// either. objects are only named by the alternates file: a path that a source's
// own git printed is never a path of the view.
func withGitObjectView(ctx context.Context, readable, objects []string, format string, fn func(*gitutil.GitCLI) error) error {
	tmp, err := os.MkdirTemp("", "dagger-git-history-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	opts := []gitutil.Option{gitutil.WithDir(tmp), gitutil.WithGitDir(tmp)}
	var git *gitutil.GitCLI
	if len(readable) == 0 {
		git = gitutil.NewEngineGitCLI(opts...)
	} else {
		git = newConfinedGitCLI(ctx, gitutil.View{ReadWrite: []string{tmp}, ReadOnly: readable}, opts...)
	}
	if _, err := git.Run(ctx, "-c", "init.defaultBranch=main", "init", "--bare", "--object-format="+format); err != nil {
		return fmt.Errorf("initialize git history view: %w", err)
	}
	if err := writeGitAlternates(filepath.Join(tmp, "objects"), objects); err != nil {
		return fmt.Errorf("write git history alternates: %w", err)
	}
	return fn(git)
}

// writeGitAlternates points an object database at others. Git's alternates
// file takes one C-quoted path per line, so spaces, newlines, quotes and
// backslashes in a mount path cannot add or alter an entry.
func writeGitAlternates(objectsDir string, paths []string) error {
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	var alternates strings.Builder
	for _, path := range paths {
		alternates.WriteString(`"` + quote.Replace(path) + "\"\n")
	}
	return os.WriteFile(filepath.Join(objectsDir, "info", "alternates"), []byte(alternates.String()), 0600)
}

// refJoin creates a temporary git repository, adds the given refs as remotes,
// fetches them, and returns a GitCLI instance.
func refJoin(ctx context.Context, refs []*GitRef) (_ *gitutil.GitCLI, _ []string, _ func() error, rerr error) {
	tmpDir, err := os.MkdirTemp("", "dagger-mergebase")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	cleanup := func() error {
		return os.RemoveAll(tmpDir)
	}
	defer func() {
		if rerr != nil {
			cleanup()
		}
	}()
	git := gitutil.NewEngineGitCLI(
		gitutil.WithDir(tmpDir),
		gitutil.WithGitDir(filepath.Join(tmpDir, ".git")),
	)
	if _, err := git.Run(ctx, "-c", "init.defaultBranch=main", "init"); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to init temp repo: %w", err)
	}

	eg, egCtx := errgroup.WithContext(ctx)
	mu := sync.Mutex{} // cannot simultaneously add+fetch remotes
	commits := make([]string, len(refs))
	// Commits whose history git already owns, guarded by mu. Fetching or
	// packing a commit ID writes no ref, so these are what later copies
	// exclude (the pack) or negotiate from (the fetch fallback).
	var joined []string

	for i, ref := range refs {
		eg.Go(func() error {
			commits[i] = ref.Ref.SHA
			// The callback's ctx descends from egCtx: it is canceled with the
			// group, and nests the work under the ref's mount.
			return ref.Backend.mount(egCtx, 0, false, func(egCtx context.Context, gitN *gitutil.GitCLI) error {
				remoteURL, err := gitN.URL(egCtx)
				if err != nil {
					return err
				}
				remoteName := fmt.Sprintf("origin%d", i+1)
				mu.Lock()
				defer mu.Unlock()
				if _, err := git.Run(egCtx, "remote", "add", remoteName, remoteURL); err != nil {
					return fmt.Errorf("failed to add remote %s: %w", remoteName, err)
				}
				if err := joinGitObjects(egCtx, git, gitN, remoteName, ref.Ref.SHA, joined); err != nil {
					return fmt.Errorf("failed to fetch ref %d: %w", i+1, err)
				}
				joined = append(joined, ref.Ref.SHA)
				return nil
			})
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, nil, nil, err
	}
	return git, commits, cleanup, nil
}

// joinGitObjects copies sha's history from source into git, a refJoin
// repository that already owns the complete history of every commit in
// joined. Joined refs usually share most of their history (a fork and its
// upstream, two branches): the pack copies only what joined lacks rather than
// a second full history. The fetch fallback reaches source as remoteName,
// negotiating from joined: fetch otherwise negotiates only from refs, and git
// has none, so it would claim to have nothing and receive the whole shared
// history again.
//
// Both copies read source's repository, in git's own process, so git sees the
// paths that source sees too.
func joinGitObjects(ctx context.Context, git, source *gitutil.GitCLI, remoteName, sha string, joined []string) error {
	git = gitReadingFrom(ctx, git, source)
	// A failed pack can only leave objects of this ref's own history behind,
	// which the fetch then completes.
	_, err := copyGitObjects(ctx, "join", func(ctx context.Context) error {
		return packGitClosure(ctx, git, source, []string{sha}, joined...)
	}, nil, func(ctx context.Context) error {
		args := []string{"fetch", "--no-tags", "--update-shallow"}
		for _, tip := range joined {
			args = append(args, "--negotiation-tip="+tip)
		}
		_, err := git.Run(ctx, append(args, remoteName, sha)...)
		return err
	})
	return err
}

// visitPersistedRemoteGitRepositoryRefs walks every declared reference of a
// remote Git repository payload: the retained mirror row, the authentication
// handles and the ordered service bindings.
func visitPersistedRemoteGitRepositoryRefs(w *persistedRefWalker, p *persistedRemoteGitRepositoryPayload) error {
	if err := w.child("mirrorResultID", &p.MirrorResultID); err != nil {
		return err
	}
	if err := w.child("sshAuthSocketResultID", &p.SSHAuthSocketResultID); err != nil {
		return err
	}
	if err := w.child("authTokenResultID", &p.AuthTokenResultID); err != nil {
		return err
	}
	if err := w.child("authHeaderResultID", &p.AuthHeaderResultID); err != nil {
		return err
	}
	if err := w.child("authProviderResultID", &p.AuthProviderResultID); err != nil {
		return err
	}
	return w.services("services", p.Services)
}

const persistedDirectoryLazyKindGitTree = "gitTree"

// The full checkout is saved under its own kind: an engine that predates it
// rejects the recipe instead of rebuilding a tree without .git.
const persistedDirectoryLazyKindGitFullCheckout = "gitFullCheckout"

type DirectoryGitTreeLazy struct {
	LazyState
	ContentDigest digest.Digest
	Ref           dagql.ObjectResult[*GitRef]
	DiscardGitDir bool
	// KeepGitDir keeps .git even when the repository discards it: the full
	// checkout shared by public trees and workspaces (GitRef.__fullCheckout).
	KeepGitDir  bool
	Depth       int
	IncludeTags bool
}

type persistedDirectoryGitTreeLazy struct {
	ContentDigest digest.Digest `json:"contentDigest,omitempty"`
	RefResultID   uint64        `json:"refResultID"`
	DiscardGitDir bool          `json:"discardGitDir"`
	Depth         int           `json:"depth"`
	IncludeTags   bool          `json:"includeTags"`
}

func (p *persistedDirectoryGitTreeLazy) validate() error {
	if p.RefResultID == 0 {
		return fmt.Errorf("DirectoryGitTreeLazy: missing refResultID")
	}
	return nil
}
func (lazy *DirectoryGitTreeLazy) Evaluate(ctx context.Context, dir *Directory) error {
	if err := deferGitTreeContentDigest(ctx, dir, lazy.ContentDigest); err != nil {
		return err
	}
	op := "GitRef.tree"
	if lazy.KeepGitDir {
		op = "GitRef.__fullCheckout"
	}
	return evaluateGitTreeInto(ctx, &lazy.LazyState, op, dir, func(ctx context.Context, srv *dagql.Server) (*Directory, error) {
		input := lazy.Ref.Self()
		if input == nil || input.Ref == nil || input.Ref.SHA == "" {
			return nil, fmt.Errorf("DirectoryGitTreeLazy: missing Ref SHA")
		}
		if _, remote := input.Repo.Self().Backend.(*RemoteGitRepository); remote && lazy.DiscardGitDir && !lazy.KeepGitDir && !input.Repo.Self().DiscardGitDir {
			return nil, remoteTreeWithoutGitDir(ctx, srv, dir, lazy.Ref, lazy.Depth)
		}
		return gitRefTreeInto(ctx, dir, input, srv, lazy.DiscardGitDir, lazy.KeepGitDir, lazy.Depth, lazy.IncludeTags)
	})
}

// A tree's recipe retains its credential-bearing ref until materialization.
// Only successful materialization may equate outputs across those scopes.
func deferGitTreeContentDigest(ctx context.Context, dir *Directory, contentDigest digest.Digest) error {
	if contentDigest == "" || dir == nil || dir.PartHostBinding() == nil {
		return nil
	}
	return dir.PartHostBinding().SetContentDigestAfterEvaluation(ctx, contentDigest)
}

func deferPrivateGitTreeContentDigest(ctx context.Context, operation Lazy[*Directory]) error {
	var contentDigest digest.Digest
	switch lazy := operation.(type) {
	case *DirectoryGitTreeLazy:
		contentDigest = lazy.ContentDigest
	case *DirectoryGitCommitTreeLazy:
		contentDigest = lazy.ContentDigest
	}
	if contentDigest == "" {
		return nil
	}
	return dagql.PartTaskFromContext(ctx).SetContentDigestAfterEvaluation(contentDigest)
}

// evaluateGitTreeInto is the shared evaluation of the two git tree recipes:
// validate the receiver, resolve the server, produce the tree into dir, and
// release whatever the producer left unmoved.
func evaluateGitTreeInto(ctx context.Context, state *LazyState, op string, dir *Directory, produce func(context.Context, *dagql.Server) (*Directory, error)) error {
	var unmoved *Directory
	err := dir.evaluateLazy(ctx, state, op, func(ctx context.Context) error {
		if err := validateLazyDirectoryReceiver(dir); err != nil {
			return err
		}
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return err
		}
		unmoved, err = produce(ctx, srv)
		return err
	})
	if unmoved != nil {
		err = errors.Join(err, unmoved.OnRelease(context.WithoutCancel(ctx)))
	}
	return err
}

func gitRefTreeInto(ctx context.Context, dst *Directory, input *GitRef, srv *dagql.Server, discardGitDir, keepGitDir bool, depth int, includeTags bool) (*Directory, error) {
	if err := validateLazyDirectoryReceiver(dst); err != nil {
		return nil, err
	}
	var src *Directory
	var err error
	if keepGitDir {
		src, err = input.Backend.Tree(ctx, srv, false, depth, includeTags, input.Repo.Self().Remotes, input.Repo.Self().UpstreamRemote)
	} else {
		src, err = input.Tree(ctx, srv, discardGitDir, depth, includeTags)
	}
	if err != nil {
		return nil, err
	}
	if err := moveDirectoryOutput(dst, src); err != nil {
		return src, err
	}
	return nil, nil
}
func (lazy *DirectoryGitTreeLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	ref, err := attachLazyInput(attach, lazy.Ref, "DirectoryGitTreeLazy.Ref")
	if err != nil {
		return nil, err
	}
	lazy.Ref = ref
	return []dagql.AnyResult{ref}, nil
}
func (lazy *DirectoryGitTreeLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	refID, err := encodePersistedObjectRef(enc, lazy.Ref, "DirectoryGitTreeLazy.Ref")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryGitTreeLazy{ContentDigest: lazy.ContentDigest, RefResultID: refID, DiscardGitDir: lazy.DiscardGitDir, Depth: lazy.Depth, IncludeTags: lazy.IncludeTags})
}
func decodeDirectoryGitTreeLazy(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage, keepGitDir bool) (Lazy[*Directory], error) {
	var p persistedDirectoryGitTreeLazy
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, fmt.Errorf("decode DirectoryGitTreeLazy: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	ref, err := loadPersistedObjectResultByResultID[*GitRef](ctx, dec, p.RefResultID, "DirectoryGitTreeLazy.Ref")
	if err != nil {
		return nil, err
	}
	return &DirectoryGitTreeLazy{LazyState: NewLazyState(), ContentDigest: p.ContentDigest, Ref: ref, DiscardGitDir: p.DiscardGitDir, KeepGitDir: keepGitDir, Depth: p.Depth, IncludeTags: p.IncludeTags}, nil
}

const persistedDirectoryLazyKindGitCommitTree = "gitCommitTree"

type DirectoryGitCommitTreeLazy struct {
	LazyState
	ContentDigest digest.Digest
	Commit        dagql.ObjectResult[*GitCommit]
	DiscardGitDir bool
	Depth         int
	IncludeTags   bool
}

type persistedDirectoryGitCommitTreeLazy struct {
	ContentDigest  digest.Digest `json:"contentDigest,omitempty"`
	CommitResultID uint64        `json:"commitResultID"`
	DiscardGitDir  bool          `json:"discardGitDir"`
	Depth          int           `json:"depth"`
	IncludeTags    bool          `json:"includeTags"`
}

func (p *persistedDirectoryGitCommitTreeLazy) validate() error {
	if p.CommitResultID == 0 {
		return fmt.Errorf("DirectoryGitCommitTreeLazy: missing commitResultID")
	}
	return nil
}
func (lazy *DirectoryGitCommitTreeLazy) Evaluate(ctx context.Context, dir *Directory) error {
	if err := deferGitTreeContentDigest(ctx, dir, lazy.ContentDigest); err != nil {
		return err
	}
	return evaluateGitTreeInto(ctx, &lazy.LazyState, "GitCommit.tree", dir, func(ctx context.Context, srv *dagql.Server) (*Directory, error) {
		input := lazy.Commit.Self()
		if input == nil || input.Ref == nil || input.Ref.SHA == "" {
			return nil, fmt.Errorf("DirectoryGitCommitTreeLazy: missing Commit SHA")
		}
		return gitCommitTreeInto(ctx, dir, input, srv, lazy.DiscardGitDir, lazy.Depth, lazy.IncludeTags)
	})
}

func gitCommitTreeInto(ctx context.Context, dst *Directory, input *GitCommit, srv *dagql.Server, discardGitDir bool, depth int, includeTags bool) (*Directory, error) {
	if err := validateLazyDirectoryReceiver(dst); err != nil {
		return nil, err
	}
	src, err := input.Tree(ctx, srv, discardGitDir, depth, includeTags)
	if err != nil {
		return nil, err
	}
	if err := moveDirectoryOutput(dst, src); err != nil {
		return src, err
	}
	return nil, nil
}
func (lazy *DirectoryGitCommitTreeLazy) AttachDependencies(ctx context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	commit, err := attachLazyInput(attach, lazy.Commit, "DirectoryGitCommitTreeLazy.Commit")
	if err != nil {
		return nil, err
	}
	lazy.Commit = commit
	return []dagql.AnyResult{commit}, nil
}
func (lazy *DirectoryGitCommitTreeLazy) EncodePersisted(ctx context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	commitID, err := encodePersistedObjectRef(enc, lazy.Commit, "DirectoryGitCommitTreeLazy.Commit")
	if err != nil {
		return nil, err
	}
	return json.Marshal(persistedDirectoryGitCommitTreeLazy{ContentDigest: lazy.ContentDigest, CommitResultID: commitID, DiscardGitDir: lazy.DiscardGitDir, Depth: lazy.Depth, IncludeTags: lazy.IncludeTags})
}
func decodeDirectoryGitCommitTreeLazy(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (Lazy[*Directory], error) {
	var p persistedDirectoryGitCommitTreeLazy
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, fmt.Errorf("decode DirectoryGitCommitTreeLazy: %w", err)
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	commit, err := loadPersistedObjectResultByResultID[*GitCommit](ctx, dec, p.CommitResultID, "DirectoryGitCommitTreeLazy.Commit")
	if err != nil {
		return nil, err
	}
	return &DirectoryGitCommitTreeLazy{LazyState: NewLazyState(), ContentDigest: p.ContentDigest, Commit: commit, DiscardGitDir: p.DiscardGitDir, Depth: p.Depth, IncludeTags: p.IncludeTags}, nil
}
