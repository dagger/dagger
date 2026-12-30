package core

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
)

// CheckoutRepository is a repository the engine made of a client's own
// checkout, which lets a workspace of a commit be told apart from one of any
// other repository.
type CheckoutRepository struct {
	// ClientID is the client whose checkout it is.
	ClientID string
	// Path is the root of the checkout on that client's host.
	Path string
	// Repo is the repository as made, with what the checkout had uncommitted.
	Repo dagql.ObjectResult[*GitRepository]
}

// CheckoutRegistry holds the repositories made of the checkouts of a session's
// clients. The Query of each of them shares it, so that module code resolving a
// path on its caller's behalf finds what the caller does.
//
// It also remembers, for a client and a workspace, which checkout the workspace
// is of and which .env lines its modules take. Loads of the workspace's modules
// and addresses resolved in it need these, hundreds of times in a command, and
// working them out asks Git and the client's host. So what changes on the host
// during the session, in a .env file or in the ignore rules that decide whether
// it applies to a version, isn't seen for the same workspace, as a live run
// serves the modules of its workspace as it was when the session started.
//
// And it remembers which of the session's live checkouts give each tree with .git
// that was asked for, by the client that has the checkout. The tree that answers
// can be one that another client asked for and never read, and is then read from
// one of these.
type CheckoutRegistry struct {
	mu      sync.Mutex
	repos   []CheckoutRepository
	matches map[clientWorkspace]string
	dotEnvs map[clientWorkspace]CheckoutDotEnv
	trees   map[digest.Digest]map[string]dagql.ObjectResult[*GitRepository]
}

// clientWorkspace names a workspace as one client sees it.
type clientWorkspace struct {
	clientID  string
	workspace digest.Digest
}

// CheckoutDotEnv is what a client's modules take from the .env file of a
// workspace of its checkout: WorkspaceDotEnv's Lines, Edited and Scope.
type CheckoutDotEnv struct {
	Lines  *EnvFile
	Edited bool
	Scope  string
}

// UseCheckoutRegistry makes q record and list checkout repositories in
// registry, its session's.
func (q *Query) UseCheckoutRegistry(registry *CheckoutRegistry) {
	q.checkoutReposMu.Lock()
	defer q.checkoutReposMu.Unlock()
	q.checkoutRepos = registry
}

// checkoutRepositories returns the Query's registry, allocating it before it
// can be shared with a clone. A shared root has none: ErrSharedRootClientState.
func (q *Query) checkoutRepositories() (*CheckoutRegistry, error) {
	if err := q.clientState("checkout repositories"); err != nil {
		return nil, err
	}
	q.checkoutReposMu.Lock()
	defer q.checkoutReposMu.Unlock()
	if q.checkoutRepos == nil {
		q.checkoutRepos = &CheckoutRegistry{}
	}
	return q.checkoutRepos, nil
}

// RecordCheckoutRepository remembers that repo was made of a client's own
// checkout.
func (q *Query) RecordCheckoutRepository(repo CheckoutRepository) error {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return err
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.repos = append(registry.repos, repo)
	return nil
}

// CheckoutRepositories lists what RecordCheckoutRepository recorded of
// clientID's checkouts.
func (q *Query) CheckoutRepositories(clientID string) ([]CheckoutRepository, error) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return nil, err
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(registry.repos), func(repo CheckoutRepository) bool {
		return repo.ClientID != clientID
	}), nil
}

// RememberLiveGitTree remembers that repo, of a checkout of clientID's, gives the
// tree that manifest names (LiveGitCheckout.TreeManifest).
func (q *Query) RememberLiveGitTree(manifest digest.Digest, clientID string, repo dagql.ObjectResult[*GitRepository]) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.trees == nil {
		registry.trees = map[digest.Digest]map[string]dagql.ObjectResult[*GitRepository]{}
	}
	if registry.trees[manifest] == nil {
		registry.trees[manifest] = map[string]dagql.ObjectResult[*GitRepository]{}
	}
	registry.trees[manifest][clientID] = repo
}

// liveGitTrees returns the repositories that RememberLiveGitTree was told give
// the tree, by client.
func (q *Query) liveGitTrees(manifest digest.Digest) map[string]dagql.ObjectResult[*GitRepository] {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return nil // a shared root remembers nothing
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return maps.Clone(registry.trees[manifest])
}

// MatchedCheckout returns the root of the checkout of clientID that
// RememberMatchedCheckout was told the workspace is of.
func (q *Query) MatchedCheckout(clientID string, workspace digest.Digest) (string, bool) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return "", false // a shared root remembers nothing
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	root, ok := registry.matches[clientWorkspace{clientID, workspace}]
	return root, ok
}

// RememberMatchedCheckout remembers that the workspace is of clientID's
// checkout at root. That it is of none isn't remembered, as the checkout's
// repository may be recorded later.
func (q *Query) RememberMatchedCheckout(clientID string, workspace digest.Digest, root string) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.matches == nil {
		registry.matches = map[clientWorkspace]string{}
	}
	registry.matches[clientWorkspace{clientID, workspace}] = root
}

// CheckoutDotEnv returns what RememberCheckoutDotEnv was told of the
// workspace's .env for clientID.
func (q *Query) CheckoutDotEnv(clientID string, workspace digest.Digest) (CheckoutDotEnv, bool) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return CheckoutDotEnv{}, false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	env, ok := registry.dotEnvs[clientWorkspace{clientID, workspace}]
	return env, ok
}

// RememberCheckoutDotEnv remembers what clientID's modules take from the
// workspace's .env.
func (q *Query) RememberCheckoutDotEnv(clientID string, workspace digest.Digest, env CheckoutDotEnv) {
	registry, err := q.checkoutRepositories()
	if err != nil {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.dotEnvs == nil {
		registry.dotEnvs = map[clientWorkspace]CheckoutDotEnv{}
	}
	registry.dotEnvs[clientWorkspace{clientID, workspace}] = env
}

// ExecutingClientHasHost reports whether the client making the request has a
// host with files of its own: it is neither module code nor a host-less client.
// It asks the client scope, which keeps who is executing when the context takes
// another client's metadata to act on its behalf.
func ExecutingClientHasHost(ctx context.Context) (bool, error) {
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok {
		return false, nil
	}
	metadata, err := scope.Metadata()
	if err != nil || metadata.InertAttachables {
		return false, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return false, err
	}
	// Whether it is one follows from who calls. Which one it is, which a commit can
	// decide, isn't asked.
	_, err = query.CurrentModule(dagql.WithoutReadState(ctx))
	if errors.Is(err, ErrNoCurrentModule) {
		return true, nil
	}
	return false, err
}

// WorkspaceDotEnv is the caller's .env file as a workspace has it, for the
// modules loaded from that workspace.
type WorkspaceDotEnv struct {
	// Workspace identifies the workspace Lines were read for.
	Workspace string
	// ClientID is the client that asked. Lines apply to its loads alone.
	ClientID string
	// Lines are the file's, or nil where the workspace's modules read the .env
	// on the client's host as it is.
	Lines *EnvFile
	// Scope tells apart, in the client's cache, loads that read different lines.
	Scope string
	// Edited marks a live copy whose edits touch a .env file Lines can come
	// from.
	Edited bool
	// ModuleFile reads the .env file in a module's directory, as a version of
	// the checkout has it. Nil where the module's source reads it as ever.
	ModuleFile func(ctx context.Context, moduleDir string) (lines *EnvFile, found bool, _ error)
}

type workspaceDotEnvKey struct{}

// ContextWithWorkspaceDotEnv makes module sources loaded with the context take
// the caller's defaults from env.
func ContextWithWorkspaceDotEnv(ctx context.Context, env *WorkspaceDotEnv) context.Context {
	return context.WithValue(ctx, workspaceDotEnvKey{}, env)
}

// WorkspaceDotEnvFromContext returns what ContextWithWorkspaceDotEnv set, or
// nil.
func WorkspaceDotEnvFromContext(ctx context.Context) *WorkspaceDotEnv {
	env, _ := ctx.Value(workspaceDotEnvKey{}).(*WorkspaceDotEnv)
	return env
}
