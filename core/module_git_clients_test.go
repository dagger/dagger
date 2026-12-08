package core

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/internal/buildkit/session/filesync"
	fsutiltypes "github.com/dagger/dagger/internal/fsutil/types"
)

func TestModuleTreeReaderWithoutTree(t *testing.T) {
	ctx := t.Context()
	for _, src := range []*ModuleSource{
		{Kind: ModuleSourceKindGit, Git: &GitModuleSource{}},
		{Kind: ModuleSourceKindDir, DirSrc: &DirModuleSource{}},
		{Kind: ModuleSourceKindGit},
		{Kind: ModuleSourceKindDir},
		{Kind: ModuleSourceKindLocal},
		{Kind: ModuleSourceKindLocal, Local: &LocalModuleSource{Foreign: true, ContextDirectoryPath: "/src"}},
		{Kind: ModuleSourceKind("")},
	} {
		read, err := moduleTreeReader(ctx, nil, src)
		require.NoError(t, err)
		require.Nil(t, read, src.Kind)
	}
}

// gitClientsTestTrees serves module trees from memory through the Directory
// and File fields a declaration read selects, counting the files it reads.
// Only exists and contents skip the cache, so every read reaches them: a
// File result must be cached.
type gitClientsTestTrees struct {
	mu    sync.Mutex
	trees map[*Directory]map[string]string
	files map[*File]string
	reads int
}

func installGitClientsTestTrees(srv *dagql.Server) *gitClientsTestTrees {
	trees := &gitClientsTestTrees{trees: map[*Directory]map[string]string{}, files: map[*File]string{}}
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{Typed: &Directory{}}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*File]{Typed: &File{}}))
	ExistsTypes.Install(srv)
	dagql.Fields[*Directory]{
		dagql.Func("exists", func(_ context.Context, self *Directory, args struct {
			Path         string
			ExpectedType dagql.Optional[ExistsType]
		}) (dagql.Boolean, error) {
			trees.mu.Lock()
			defer trees.mu.Unlock()
			_, ok := trees.trees[self][args.Path]
			return dagql.Boolean(ok), nil
		}).DoNotCache("counts every read"),
		dagql.Func("file", func(_ context.Context, self *Directory, args struct{ Path string }) (*File, error) {
			trees.mu.Lock()
			defer trees.mu.Unlock()
			file := &File{}
			trees.files[file] = trees.trees[self][args.Path]
			return file, nil
		}),
	}.Install(srv)
	dagql.Fields[*File]{
		dagql.Func("contents", func(_ context.Context, self *File, _ struct{}) (dagql.String, error) {
			trees.mu.Lock()
			defer trees.mu.Unlock()
			trees.reads++
			return dagql.String(trees.files[self]), nil
		}).DoNotCache("counts every read"),
	}.Install(srv)
	return trees
}

type gitClientsTestServer struct {
	*mockServer
	memo *SchemaBuilderMemo
}

func (s *gitClientsTestServer) SessionSchemaBuilderMemo(context.Context) (*SchemaBuilderMemo, error) {
	return s.memo, nil
}

func gitClientsTestConfig(client string) string {
	return fmt.Sprintf(`[modules.go]
source = "github.com/acme/go"

[sdks.go]
module = "go"

[sdks.go.scopes."modules/caller"]
is-module = true
clients = [%q]

[sdks.go.scopes."modules/other"]
is-module = true
clients = ["github.com/acme/private/other-scope"]
`, client)
}

// A git or directory module's declarations are read once per tree in a
// session, however many of its calls ask; a tree with an edited dagger.toml
// is read for its own.
func TestModuleDeclaredGitClientsReadOncePerTree(t *testing.T) {
	ctx := t.Context()
	server := &gitClientsTestServer{mockServer: &mockServer{}, memo: NewSchemaBuilderMemo()}
	query := &Query{Server: server}
	srv := newCoreDagqlServerForTest(t, query)
	trees := installGitClientsTestTrees(srv)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	const session = "git-clients"
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, cache), query)
	t.Cleanup(func() { _ = cache.ReleaseSession(context.Background(), session) })

	tree := func(op string, files map[string]string) dagql.ObjectResult[*Directory] {
		t.Helper()
		dir := &Directory{}
		trees.mu.Lock()
		trees.trees[dir] = files
		trees.mu.Unlock()
		call := &dagql.ResultCall{Kind: dagql.ResultCallKindSynthetic, SyntheticOp: op, Type: dagql.NewResultCallType(dir.Type())}
		detached, err := dagql.NewObjectResultForCall(dir, srv, call)
		require.NoError(t, err)
		attached, err := cache.GetOrInitCall(ctx, session, srv, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(detached))
		require.NoError(t, err)
		return attached.(dagql.ObjectResult[*Directory])
	}
	dirModuleAt := func(tree dagql.ObjectResult[*Directory], moduleDir string) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: moduleDir, DirSrc: &DirModuleSource{OriginalContextDir: tree}}
	}
	dirModule := func(tree dagql.ObjectResult[*Directory]) *ModuleSource {
		return dirModuleAt(tree, "modules/caller")
	}
	gitModule := func(tree dagql.ObjectResult[*Directory]) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindGit, SourceRootSubpath: "modules/caller", Git: &GitModuleSource{UnfilteredContextDir: tree}}
	}
	declared := func(src *ModuleSource) []string {
		t.Helper()
		clients, err := ModuleDeclaredGitClients(ctx, srv, src)
		require.NoError(t, err)
		return clients
	}

	original := tree("original", map[string]string{"dagger.toml": gitClientsTestConfig("github.com/acme/private/hello")})
	for range 5 {
		require.Equal(t, []string{"github.com/acme/private/hello"}, declared(dirModule(original)))
	}
	require.Equal(t, 1, trees.reads)

	// Loaded from git, the same tree is the same declarations.
	require.Equal(t, []string{"github.com/acme/private/hello"}, declared(gitModule(original)))
	require.Equal(t, 1, trees.reads)

	// Another module in the same tree has its own.
	require.Equal(t, []string{"github.com/acme/private/other-scope"}, declared(dirModuleAt(original, "modules/other")))
	require.Equal(t, []string{"github.com/acme/private/other-scope"}, declared(dirModuleAt(original, "modules/other")))
	require.Equal(t, 2, trees.reads)

	// An edited dagger.toml is a new tree, read for its own declarations.
	edited := tree("edited", map[string]string{"dagger.toml": gitClientsTestConfig("github.com/acme/private/other")})
	for range 5 {
		require.Equal(t, []string{"github.com/acme/private/other"}, declared(dirModule(edited)))
	}
	require.Equal(t, 3, trees.reads)
	require.Equal(t, []string{"github.com/acme/private/hello"}, declared(dirModule(original)))
	require.Equal(t, 3, trees.reads)

	// Another session reads again.
	server.memo = NewSchemaBuilderMemo()
	require.Equal(t, []string{"github.com/acme/private/hello"}, declared(dirModule(original)))
	require.Equal(t, 4, trees.reads)
}

func TestDeclaredGitClientsRetriesFailedRead(t *testing.T) {
	memo := NewSchemaBuilderMemo()
	key := declaredGitClientsKey{treeID: 1, moduleDir: "."}
	reads := 0
	failing := func() ([]string, error) {
		reads++
		return nil, fmt.Errorf("read failed")
	}
	_, err := memo.declaredGitClients(key, failing)
	require.Error(t, err)
	declared, err := memo.declaredGitClients(key, func() ([]string, error) {
		reads++
		return []string{"github.com/acme/private/hello"}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"github.com/acme/private/hello"}, declared)
	_, err = memo.declaredGitClients(key, failing)
	require.NoError(t, err)
	require.Equal(t, 2, reads)
}

// gitClientsTestHost is a client's files, served to the engine as its CLI
// serves them, counting the requests. A set failure answers every request.
type gitClientsTestHost struct {
	filesync.UnimplementedFileSyncServer
	conn *grpc.ClientConn

	mu       sync.Mutex
	files    map[string]string
	failure  error
	requests int
}

func (h *gitClientsTestHost) Conn() *grpc.ClientConn { return h.conn }
func (h *gitClientsTestHost) Supports(string) bool   { return false }

func (h *gitClientsTestHost) DiffCopy(stream filesync.FileSync_DiffCopyServer) error {
	opts, err := engine.LocalImportOptsFromContext(stream.Context())
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests++
	if h.failure != nil {
		return h.failure
	}
	data, ok := h.files[opts.Path]
	switch {
	case !ok:
		return status.Errorf(codes.NotFound, "no %s", opts.Path)
	case opts.StatPathOnly:
		return stream.SendMsg(&fsutiltypes.Stat{Mode: 0o644})
	default:
		return stream.SendMsg(&filesync.BytesMessage{Data: []byte(data)})
	}
}

func (h *gitClientsTestHost) write(path, data string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[path] = data
}

func (h *gitClientsTestHost) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failure = err
}

func (h *gitClientsTestHost) requestCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests
}

func newGitClientsTestHost(t *testing.T) *gitClientsTestHost {
	t.Helper()
	host := &gitClientsTestHost{files: map[string]string{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	filesync.RegisterFileSyncServer(server, host)
	go func() { _ = server.Serve(listener) }()
	host.conn, err = grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { host.conn.Close() })
	return host
}

// gitClientsHostServer is an engine whose clients have hosts of their own.
// loader is the client loading a source.
type gitClientsHostServer struct {
	*mockServer
	engine *engineutil.Client
	loader string
}

func (s *gitClientsHostServer) Engine(context.Context) (*engineutil.Client, error) {
	return s.engine, nil
}

func (s *gitClientsHostServer) NonModuleParentClientMetadata(context.Context) (*engine.ClientMetadata, error) {
	return &engine.ClientMetadata{ClientID: s.loader}, nil
}

func (s *gitClientsHostServer) SpecificClientMetadata(_ context.Context, id string) (*engine.ClientMetadata, error) {
	return &engine.ClientMetadata{ClientID: id}, nil
}

func newGitClientsHostContext(t *testing.T, hosts map[string]*gitClientsTestHost) context.Context {
	t.Helper()
	client, err := engineutil.NewClient(t.Context(), &engineutil.Opts{
		GetClientCaller: func(_ context.Context, id string) (engineutil.SessionCaller, error) {
			host, ok := hosts[id]
			if !ok {
				return nil, fmt.Errorf("no client %q", id)
			}
			return host, nil
		},
	})
	require.NoError(t, err)
	return ContextWithQuery(t.Context(), &Query{Server: &gitClientsHostServer{
		mockServer: &mockServer{}, engine: client, loader: "cli",
	}})
}

func localGitClientsSource(root, moduleDir string) *ModuleSource {
	return &ModuleSource{
		Kind:              ModuleSourceKindLocal,
		ModuleName:        "caller",
		SourceRootSubpath: moduleDir,
		Local:             &LocalModuleSource{ContextDirectoryPath: root},
	}
}

// gitClientsCallDigest is what the source's module keys a function call on.
func gitClientsCallDigest(ctx context.Context, t *testing.T, src *ModuleSource) string {
	t.Helper()
	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Module]{Typed: &Module{}}))
	srcRes, err := dagql.NewObjectResultForCall(src, srv, testResultCall("source", src, nil))
	require.NoError(t, err)
	mod := &Module{Source: dagql.NonNull(srcRes)}
	modRes, err := dagql.NewObjectResultForCall(mod, srv, testResultCall("module", mod, nil))
	require.NoError(t, err)
	digest, err := (&ModuleFunction{mod: modRes}).declaredGitClientsDigest(ctx)
	require.NoError(t, err)
	return digest
}

// A local module's declarations are read as its source loads. Its calls and
// the lending of credentials answer from the source from then on, whatever
// the host holds by then; only another load reads again.
func TestModuleDeclaredGitClientsReadAtLoad(t *testing.T) {
	const declared, edited = "github.com/acme/private/hello", "github.com/acme/private/other"
	host := newGitClientsTestHost(t)
	host.write("/repo/dagger.toml", gitClientsTestConfig(declared))
	ctx := newGitClientsHostContext(t, map[string]*gitClientsTestHost{"cli": host})

	load := func() *ModuleSource {
		src := localGitClientsSource("/repo", "modules/caller")
		src.LoadDeclaredGitClients(ctx)
		return src
	}
	src := load()
	loaded := host.requestCount()
	require.Positive(t, loaded)
	digest := gitClientsCallDigest(ctx, t, src)
	require.NotEmpty(t, digest)

	host.write("/repo/dagger.toml", gitClientsTestConfig(edited))
	for range 3 {
		clients, err := ModuleDeclaredGitClients(ctx, nil, src.Clone())
		require.NoError(t, err)
		require.Equal(t, []string{declared}, clients)
		require.Equal(t, digest, gitClientsCallDigest(ctx, t, src))
	}
	require.Equal(t, loaded, host.requestCount())

	again := load()
	clients, err := ModuleDeclaredGitClients(ctx, nil, again)
	require.NoError(t, err)
	require.Equal(t, []string{edited}, clients)
	require.NotEqual(t, digest, gitClientsCallDigest(ctx, t, again))

	// None declared is an answer too, kept like any other.
	host.write("/repo/dagger.toml", gitClientsTestConfig("./local"))
	none := load()
	loaded = host.requestCount()
	clients, err = ModuleDeclaredGitClients(ctx, nil, none)
	require.NoError(t, err)
	require.Empty(t, clients)
	require.Empty(t, gitClientsCallDigest(ctx, t, none))
	require.Equal(t, loaded, host.requestCount())

	// One from another engine declares none, whatever it carries.
	foreign := src.Clone()
	foreign.Local.Foreign = true
	clients, err = ModuleDeclaredGitClients(ctx, nil, foreign)
	require.NoError(t, err)
	require.Empty(t, clients)
	require.Empty(t, gitClientsCallDigest(ctx, t, foreign))
}

// Each load walks up to its own context root, on the host it loads from: the
// same module directory loaded directly, outside a repository, and through a
// workspace can declare different clients.
func TestModuleDeclaredGitClientsPerLoad(t *testing.T) {
	const declared = "github.com/acme/private/hello"
	cli, owner := newGitClientsTestHost(t), newGitClientsTestHost(t)
	cli.write("/repo/dagger.toml", gitClientsTestConfig("github.com/acme/private/cli"))
	owner.write("/repo/dagger.toml", gitClientsTestConfig(declared))
	ctx := newGitClientsHostContext(t, map[string]*gitClientsTestHost{"cli": cli, "owner": owner})

	direct := localGitClientsSource("/repo/modules/caller", ".")
	direct.LoadDeclaredGitClients(ctx)
	clients, err := ModuleDeclaredGitClients(ctx, nil, direct)
	require.NoError(t, err)
	require.Empty(t, clients)
	require.Zero(t, owner.requestCount())

	srv := newCoreDagqlServerForTest(t, &Query{})
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Workspace]{Typed: &Workspace{}}))
	ws := &Workspace{ClientID: "owner", hostPath: "/repo"}
	wsRes, err := dagql.NewObjectResultForCall(ws, srv, testResultCall("workspace", ws, nil))
	require.NoError(t, err)
	throughWorkspace := localGitClientsSource("/repo", "modules/caller")
	throughWorkspace.Workspace = wsRes
	cliRequests := cli.requestCount()
	throughWorkspace.LoadDeclaredGitClients(ctx)
	clients, err = ModuleDeclaredGitClients(ctx, nil, throughWorkspace)
	require.NoError(t, err)
	require.Equal(t, []string{declared}, clients)
	require.Equal(t, cliRequests, cli.requestCount())
}

// A read that fails is kept as a failure: the load goes on, each call gets a
// key of its own and lending fails, without asking the host again.
func TestModuleDeclaredGitClientsUnreadable(t *testing.T) {
	host := newGitClientsTestHost(t)
	host.fail(status.Error(codes.PermissionDenied, "not yours to read"))
	ctx := newGitClientsHostContext(t, map[string]*gitClientsTestHost{"cli": host})
	src := localGitClientsSource("/repo", "modules/caller")
	src.LoadDeclaredGitClients(ctx)
	loaded := host.requestCount()
	host.fail(nil)

	_, err := ModuleDeclaredGitClients(ctx, nil, src)
	require.ErrorContains(t, err, "not yours to read")
	first, second := gitClientsCallDigest(ctx, t, src), gitClientsCallDigest(ctx, t, src)
	require.Contains(t, first, "unreadable:")
	require.NotEqual(t, first, second)
	require.Equal(t, loaded, host.requestCount())

	// So is a source nothing was read for.
	unread := localGitClientsSource("/repo", "modules/caller")
	_, err = ModuleDeclaredGitClients(ctx, nil, unread)
	require.ErrorContains(t, err, "were not read")
	require.Contains(t, gitClientsCallDigest(ctx, t, unread), "unreadable:")
	require.Equal(t, loaded, host.requestCount())
}

// The saved source holds what was read, a list, none or a failure, and a
// source nothing was read for stays one.
func TestModuleSourcePersistsDeclaredGitClients(t *testing.T) {
	for name, kept := range map[string]*LocalGitClients{
		"declared":   {Declared: []string{"github.com/acme/private/hello"}},
		"none":       {},
		"unreadable": {ReadError: "not yours to read"},
		"never read": nil,
	} {
		t.Run(name, func(t *testing.T) {
			src := localGitClientsSource("/repo", "modules/caller")
			src.Local.GitClients = kept
			encoded, err := src.EncodePersistedObject(t.Context(), nil)
			require.NoError(t, err)
			decoded, err := (&ModuleSource{}).DecodePersistedObject(t.Context(), nil, encoded.JSON)
			require.NoError(t, err)
			require.Equal(t, kept, decoded.(*ModuleSource).Local.GitClients)
		})
	}
}
