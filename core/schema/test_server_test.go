package schema

import (
	"context"
	"net/http"
	"os"
	"sync"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/auth"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/clientdb"
	"github.com/dagger/dagger/engine/engineutil"
	serverresolver "github.com/dagger/dagger/engine/server/resolver"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/internal/buildkit/executor/oci"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/gitutil/gitutiltest"
	"github.com/moby/locker"
	"google.golang.org/grpc"
)

type currentTypeDefsTestServer struct {
	deps             *core.SchemaBuilder
	defaultDeps      *core.SchemaBuilder
	dag              *dagql.Server
	mainClient       *engine.ClientMetadata
	platform         core.Platform
	workspaceLock    *workspace.Lock
	workspaceLockOK  bool
	workspaceLockErr error
}

func (*currentTypeDefsTestServer) CurrentClientModules(context.Context) ([]core.WorkspaceClientModule, error) {
	return nil, nil
}

func (*currentTypeDefsTestServer) SharedCloudArtifactClient(context.Context, string) (*engineclient.Client, error) {
	panic("unexpected SharedCloudArtifactClient")
}

func (*currentTypeDefsTestServer) AuthorizeGitPush(context.Context, string, string, bool, string, bool) (*core.GitPushAuthorization, error) {
	panic("unexpected AuthorizeGitPush")
}

func (*currentTypeDefsTestServer) AuthorizeGitRead(context.Context, string) (*engine.ClientMetadata, error) {
	panic("unexpected AuthorizeGitRead")
}

func (*currentTypeDefsTestServer) AuthorizeSecret(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*currentTypeDefsTestServer) AuthorizeHostSocket(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*currentTypeDefsTestServer) AuthorizeHostNetwork(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (*currentTypeDefsTestServer) AuthorizeSSHAgent(context.Context, string) (*core.SSHAgentAuthorization, error) {
	return nil, nil
}

func (*currentTypeDefsTestServer) AuthorizeGitIdentity(context.Context) (core.GitIdentity, error) {
	panic("unexpected AuthorizeGitIdentity")
}

func (*currentTypeDefsTestServer) AuthorizeLLM(context.Context, string) error {
	panic("unexpected AuthorizeLLM")
}

func (*currentTypeDefsTestServer) Prompt(context.Context, *core.PromptRequest) (*core.PromptAnswer, error) {
	panic("unexpected Prompt")
}

func (s *currentTypeDefsTestServer) ServeModule(context.Context, dagql.ObjectResult[*core.Module], bool, bool) error {
	return nil
}

func (s *currentTypeDefsTestServer) CurrentModule(context.Context) (dagql.ObjectResult[*core.Module], error) {
	return dagql.ObjectResult[*core.Module]{}, nil
}

func (s *currentTypeDefsTestServer) ModuleParent(context.Context) (dagql.ObjectResult[*core.Module], error) {
	return dagql.ObjectResult[*core.Module]{}, nil
}

func (s *currentTypeDefsTestServer) CurrentFunctionCall(context.Context) (*core.FunctionCall, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) EnclosingFunctionCall(context.Context) (*core.FunctionCall, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) CurrentWorkspace(context.Context) (*core.Workspace, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) EnsureWorkspaceModules(context.Context, []string, core.ModuleLoadMode) ([]core.ModuleLoadFailure, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) CurrentServedDeps(context.Context) (*core.SchemaBuilder, error) {
	return s.deps, nil
}

func (s *currentTypeDefsTestServer) MainClientCallerMetadata(context.Context) (*engine.ClientMetadata, error) {
	if s.mainClient != nil {
		return s.mainClient, nil
	}
	return &engine.ClientMetadata{}, nil
}

func (s *currentTypeDefsTestServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) ModuleParentHostClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) SpecificClientMetadata(context.Context, string) (*engine.ClientMetadata, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) SpecificClientAttachableConn(context.Context, string, core.SpecificClientAttachableConnOpts) (*grpc.ClientConn, bool, error) {
	return nil, false, nil
}

func (s *currentTypeDefsTestServer) DefaultDeps(context.Context) (*core.SchemaBuilder, error) {
	return s.defaultDeps, nil
}

func (s *currentTypeDefsTestServer) SchemaBuilderMemo(context.Context) (*core.SchemaBuilderMemo, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) SessionSchemaBuilderMemo(context.Context) (*core.SchemaBuilderMemo, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) TelemetrySeenKeyStore(context.Context) (dagql.TelemetrySeenKeyStore, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) CallPayloadSeenKeyStore(context.Context) (dagql.CallPayloadSeenKeyStore, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) Server(context.Context) (*dagql.Server, error) {
	return s.dag, nil
}

func (s *currentTypeDefsTestServer) MuxEndpoint(context.Context, string, http.Handler) error {
	return nil
}

func (s *currentTypeDefsTestServer) RegisterNestedClientTransport(context.Context, *engine.ClientMetadata, string) (*engine.NestedClientTransport, error) {
	return engine.NewNestedClientTransport(nil), nil
}

func (s *currentTypeDefsTestServer) ServeHTTPToNestedClient(http.ResponseWriter, *http.Request, *engine.NestedClientTransport, *engine.ClientMetadata, string, bool, dagql.AnyObjectResult, dagql.Typed) {
}

func (*currentTypeDefsTestServer) WithHostlessClient(context.Context, func(context.Context) error) error {
	panic("unexpected WithHostlessClient")
}

func (*currentTypeDefsTestServer) OpenReplayClient(context.Context, dagql.ObjectResult[*core.Module]) (func(context.Context) (context.Context, error), func() error, error) {
	panic("unexpected OpenReplayClient")
}

func (s *currentTypeDefsTestServer) Auth(context.Context) (*auth.RegistryAuthProvider, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) Engine(context.Context) (*engineutil.Client, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) RegistryResolver(context.Context) (*serverresolver.Resolver, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) Services(context.Context) (*core.Services, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) Platform() core.Platform { return s.platform }

func (s *currentTypeDefsTestServer) Agents(context.Context) (*core.AgentRuntimes, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) MCPSessions(context.Context) (*core.MCPSessions, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) OCIStore() content.Store { return nil }

func (s *currentTypeDefsTestServer) DNS() *oci.DNSConfig { return &oci.DNSConfig{} }

func (s *currentTypeDefsTestServer) LeaseManager() *bkcache.LeaseManager { return nil }

func (s *currentTypeDefsTestServer) EngineLocalCacheEntries(context.Context) (*core.EngineCacheEntrySet, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) PruneEngineLocalCacheEntries(context.Context, core.EngineCachePruneOptions) (*core.EngineCacheEntrySet, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) EngineLocalCachePolicy() *dagql.CachePrunePolicy { return nil }

func (s *currentTypeDefsTestServer) SnapshotManager() bkcache.SnapshotManager { return nil }

// testServerLocker is the engine's one locker, as a server has: a remote Git
// mirror's lock is taken on it.
var testServerLocker = locker.New()

func (s *currentTypeDefsTestServer) Locker() *locker.Locker { return testServerLocker }

func (s *currentTypeDefsTestServer) SecretSalt() []byte { return nil }

func (s *currentTypeDefsTestServer) EngineVolumeState() core.EngineVolumeState {
	return core.EngineVolumeState{}
}

func (s *currentTypeDefsTestServer) FlushSessionTracesAndLogs(context.Context) error {
	return nil
}

func (s *currentTypeDefsTestServer) SetSessionTitle(context.Context, string) error {
	return nil
}

func (s *currentTypeDefsTestServer) SessionScopedContext(ctx context.Context) (context.Context, error) {
	return context.WithoutCancel(ctx), nil
}

func (s *currentTypeDefsTestServer) ClientTelemetry(context.Context, string, string) (*clientdb.DB, error) {
	return nil, nil
}

func (s *currentTypeDefsTestServer) EngineName() string { return "testEngine" }

func (s *currentTypeDefsTestServer) Clients() []string { return nil }

func (s *currentTypeDefsTestServer) CloudEngineClient(context.Context, string, string, []string) (*engineclient.Client, bool, error) {
	return nil, false, nil
}

// testServerMountNS is the test process's own mount namespace, which git's
// commands join as an engine's join its clean one.
var testServerMountNS = sync.OnceValue(func() *os.File {
	f, err := os.Open("/proc/self/ns/mnt")
	if err != nil {
		return nil
	}
	return f
})

func (s *currentTypeDefsTestServer) CleanMountNS() *os.File { return testServerMountNS() }

// GitConfiner has no engine to make views, so the commands run on the host's
// git, in the directories they name.
func (s *currentTypeDefsTestServer) GitConfiner() gitutil.Confiner { return gitutiltest.HostConfiner{} }

func (s *currentTypeDefsTestServer) CurrentWorkspaceLock(context.Context, bool) (*workspace.Lock, bool, error) {
	return s.workspaceLock, s.workspaceLockOK, s.workspaceLockErr
}

func (s *currentTypeDefsTestServer) CurrentWorkspaceLockDigest(context.Context) (string, error) {
	return "", nil
}

func (s *currentTypeDefsTestServer) SetCurrentWorkspaceLookup(context.Context, string, string, []any, string) error {
	return nil
}

func (s *currentTypeDefsTestServer) GetOrSetCurrentWorkspaceLookup(_ context.Context, _, _ string, _ []any, value string) (string, error) {
	return value, nil
}
