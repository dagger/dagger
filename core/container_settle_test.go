package core

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
	"github.com/dagger/dagger/internal/buildkit/util/compression"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// settleEngine is an engine whose x is a withExec whose command writes the
// engine's name to its rootfs and to its stdout, and whose env file sets VAR
// from its client's HOST_VAR, the engine's name too.
type settleEngine struct {
	name    string
	ctx     context.Context
	cache   *dagql.Cache
	srv     *dagql.Server
	store   *testutil.Store
	base    dagql.ObjectResult[*Container]
	envFile dagql.ObjectResult[*EnvFile]
	known   *dagql.KnownRows
}

func newSettleEngine(t *testing.T, name string) settleEngine {
	t.Helper()
	store := testutil.NewStore(t)
	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: name, SessionID: name})
	// A cache with a database has an identity of its own, which its runs are
	// named after.
	cache, err := dagql.NewCache(ctx, filepath.Join(t.TempDir(), name+".db"), store.Manager, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	require.NotEmpty(t, cache.Identity().ID)
	host := newTestAttachableConn(t, func(server *grpc.Server) {
		secrets.RegisterSecretsServer(server, &testSecretsServer{data: []byte(name)})
	})
	query := &Query{Server: &cacheVolumeTestQueryServer{
		mockServer:   &mockServer{attachables: map[string]*grpc.ClientConn{name: host}},
		cacheManager: store.Manager,
	}}
	ctx = ContextWithQuery(dagql.ContextWithCache(ctx, cache), query)
	srv := newCoreDagqlServerForTest(t, query)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Container]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Directory]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*File]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*EnvFile]{}))
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*Service]{}))
	ctx = dagql.ContextWithServer(ctx, srv)
	e := settleEngine{name: name, ctx: ctx, cache: cache, srv: srv, store: store, known: dagql.NewKnownRows()}
	e.base = attachTransferObject(t, ctx, cache, srv, name, "container", NewContainer(Platform{OS: "linux", Architecture: "amd64"}))
	e.envFile = attachTransferObject(t, ctx, cache, srv, name, "envFile", &EnvFile{Environ: []string{"VAR=$HOST_VAR"}, Expand: true})
	return e
}

func (e settleEngine) frame(t *testing.T, field string, receiver dagql.AnyResult, follows bool) *dagql.ResultCall {
	t.Helper()
	id, err := e.cache.PersistedResultID(receiver)
	require.NoError(t, err)
	return &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: field, Receiver: &dagql.ResultCallRef{ResultID: id}, Type: dagql.NewResultCallType((&Container{}).Type()), FollowsFromInputs: follows}
}

// call makes e's call of field on receiver, answered by ctr where the cache
// holds no answer.
func (e settleEngine) call(t *testing.T, field string, receiver dagql.AnyResult, follows bool, ctr *Container) dagql.ObjectResult[*Container] {
	t.Helper()
	frame := e.frame(t, field, receiver, follows)
	res, err := e.cache.GetOrInitCall(e.ctx, e.name, e.srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(ctr, e.srv, frame)
	})
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Container])
}

// held returns what the cache holds for e's call of field on receiver, and
// false where it holds no answer.
func (e settleEngine) held(t *testing.T, field string, receiver dagql.AnyResult, follows bool) (dagql.ObjectResult[*Container], bool) {
	t.Helper()
	var none dagql.ObjectResult[*Container]
	res, err := e.cache.GetOrInitCall(e.ctx, e.name, e.srv, &dagql.CallRequest{ResultCall: e.frame(t, field, receiver, follows)}, func(context.Context) (dagql.AnyResult, error) {
		return nil, errNotServed
	})
	if errors.Is(err, errNotServed) {
		return none, false
	}
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Container]), true
}

func (e settleEngine) x(t *testing.T) (dagql.ObjectResult[*Container], *containerExecTestRun) {
	t.Helper()
	child := newExecPartsTestChild(t, e.base, e.base.Self())
	child.Platform = e.base.Self().Platform
	fs, _ := e.store.Build(t, nil, "out", e.name)
	meta, _ := e.store.Build(t, nil, "stdout", e.name)
	op := &containerExecTestRun{ContainerExecLazy: child.Lazy.(*ContainerExecLazy), fs: fs, meta: meta}
	child.Lazy = op
	return e.call(t, "withExec", e.base, false, child), op
}

// withEnvFile is x.withEnvFileVariables(e.envFile), a step that can differ.
func (e settleEngine) withEnvFile(t *testing.T, x dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container] {
	t.Helper()
	ctr := NewContainer(x.Self().Platform)
	ctr.Services = slices.Clone(x.Self().Services)
	ctr.Lazy = &ContainerWithEnvFileVariablesLazy{LazyState: NewLazyState(), Parent: x, Source: e.envFile}
	return e.call(t, "withEnvFileVariables", x, false, ctr)
}

// withEnv is parent.withEnvVariable("A", "1"), a step that follows.
func (e settleEngine) withEnv(t *testing.T, parent dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container] {
	t.Helper()
	ctr := NewContainer(parent.Self().Platform)
	ctr.Lazy = &ContainerWithEnvVariableLazy{LazyState: NewLazyState(), Parent: parent, Name: "A", Value: "1"}
	return e.call(t, "withEnvVariable", parent, true, ctr)
}

// asService is ctr.asService() with a hostname, or with the one that the service
// gets of itself for "". It runs none of ctr.
func (e settleEngine) asService(t *testing.T, ctr dagql.ObjectResult[*Container], hostname string) dagql.ObjectResult[*Service] {
	t.Helper()
	svc := &Service{Container: ctr, Args: []string{"serve"}, CustomHostname: hostname}
	frame := e.frame(t, "asService", ctr, true)
	frame.Type = dagql.NewResultCallType(svc.Type())
	res, err := e.cache.GetOrInitCall(e.ctx, e.name, e.srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(svc, e.srv, frame)
	})
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Service])
}

// withService is e.base.withServiceBinding(svc), which starts no service.
func (e settleEngine) withService(t *testing.T, svc dagql.ObjectResult[*Service]) dagql.ObjectResult[*Container] {
	t.Helper()
	ctr := NewContainer(e.base.Self().Platform)
	_, err := ctr.WithServiceBinding(e.ctx, svc, "db")
	require.NoError(t, err)
	ctr.Lazy = &ContainerWithServiceBindingLazy{LazyState: NewLazyState(), Parent: e.base, Service: svc, Alias: "db"}
	id, err := e.cache.PersistedResultID(svc)
	require.NoError(t, err)
	frame := e.frame(t, "withServiceBinding", e.base, true)
	frame.Args = []*dagql.ResultCallArg{{Name: "service", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{ResultID: id}}}}
	res, err := e.cache.GetOrInitCall(e.ctx, e.name, e.srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (dagql.AnyResult, error) {
		return dagql.NewObjectResultForCall(ctr, e.srv, frame)
	})
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Container])
}

// execOver is parent.withExec, which carries parent's services.
func (e settleEngine) execOver(t *testing.T, parent dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container] {
	t.Helper()
	child := newExecPartsTestChild(t, parent, parent.Self())
	child.Platform = parent.Self().Platform
	child.Services = slices.Clone(parent.Self().Services)
	fs, _ := e.store.Build(t, nil, "out", "over")
	meta, _ := e.store.Build(t, nil, "stdout", "over")
	child.Lazy = &containerExecTestRun{ContainerExecLazy: child.Lazy.(*ContainerExecLazy), fs: fs, meta: meta}
	return e.call(t, "withExec", parent, false, child)
}

// holdingType is the type of an object that holds one result.
type holdingType struct {
	ModType
	held dagql.AnyResult
}

func (typ holdingType) CollectContent(ctx context.Context, _ dagql.AnyResult, content *CollectedContent) error {
	id, err := typ.held.ID()
	if err != nil {
		return err
	}
	return content.CollectID(ctx, id, false)
}

// returned is an object that a function of a module, called on receiver, makes
// and returns: it holds ctr, and is named as such an object is
// (ModuleFunction.withContentName).
func (e settleEngine) returned(t *testing.T, receiver dagql.AnyResult, ctr dagql.ObjectResult[*Container]) dagql.ObjectResult[*Service] {
	t.Helper()
	fn := &ModuleFunction{returnType: holdingType{held: ctr}}
	obj := &Service{Container: ctr}
	frame := e.frame(t, "function", receiver, false)
	frame.Type = dagql.NewResultCallType(obj.Type())
	res, err := e.cache.GetOrInitCall(e.ctx, e.name, e.srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (dagql.AnyResult, error) {
		res, err := dagql.NewObjectResultForCall(obj, e.srv, frame)
		if err != nil {
			return nil, err
		}
		return fn.withContentName(ctx, res, false)
	})
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Service])
}

// env reads ctr's environment.
func (e settleEngine) env(t *testing.T, ctr dagql.ObjectResult[*Container]) []string {
	t.Helper()
	require.NoError(t, e.cache.EvaluateParts(e.ctx, ctr, ContainerPartMetadata))
	return ctr.Self().Config.Env
}

// export is what e sends a store of roots, but for what known says that the store has.
func (e settleEngine) export(t *testing.T, known *dagql.KnownRows, roots ...dagql.AnyResult) (dagql.ValueBundle, dagql.ExportedRows) {
	t.Helper()
	var bundle dagql.ValueBundle
	var rows dagql.ExportedRows
	require.NoError(t, e.cache.WithExportedValues(e.ctx, dagql.ValueSelection{Roots: roots, Known: known, ForStore: true}, config.RefConfig{Compression: compression.New(compression.Uncompressed)}, func(_ context.Context, values *dagql.ExportedValues) error {
		bundle, rows = values.Bundle, values.Rows
		return nil
	}))
	return bundle, rows
}

// upload has e send roots over its connection, on which a store gets no row that it has
// again, and returns what it sent.
func (e settleEngine) upload(t *testing.T, roots ...dagql.AnyResult) dagql.ValueBundle {
	t.Helper()
	bundle, rows := e.export(t, e.known, roots...)
	e.known.Merged(rows)
	return bundle
}

// receive has e merge what a store holds of roots, all of which from sent it, with what
// its execs made, and returns e's entry of the first.
func (e settleEngine) receive(t *testing.T, from settleEngine, roots ...dagql.AnyResult) dagql.ObjectResult[*Container] {
	t.Helper()
	bundle, _ := from.export(t, nil, roots...)
	return e.merge(t, downloadWithExecs(bundle))
}

// merge has e merge a store's bundle, and returns e's entry of its first root.
func (e settleEngine) merge(t *testing.T, bundle dagql.ValueBundle) dagql.ObjectResult[*Container] {
	t.Helper()
	reply, err := e.cache.MergeValues(e.ctx, dagql.CloudCacheID, bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	res, err := e.cache.LoadResultByResultID(e.ctx, e.name, e.srv, reply.Roots[0].Number)
	require.NoError(t, err)
	return res.(dagql.ObjectResult[*Container])
}

// run names the run that e made of res.
func (e settleEngine) run(t *testing.T, res dagql.AnyResult) dagql.RunName {
	t.Helper()
	number, err := e.cache.PersistedResultID(res)
	require.NoError(t, err)
	return dagql.RunName{Cache: dagql.CacheID(e.cache.ReportedIdentity().ID), Number: number}
}

// namesRun reports whether a row of bundle names the run.
func namesRun(bundle dagql.ValueBundle, run dagql.RunName) bool {
	return slices.ContainsFunc(bundle.Rows, func(row dagql.TransferredValue) bool { return row.Run != nil && *row.Run == run })
}

// A step that can differ and copies its parent's filesystem has an unbound
// parent run before it runs, so that its own run names one filesystem and one
// environment. An engine with a run of its own of the parent then answers
// nothing over its own with another's value.
func TestContainerStepStandsOnASettledParent(t *testing.T) {
	t.Parallel()

	// d reads the environment of y, which is all of y's step, before x runs.
	// a has run x, and so has no y of d's to answer its own y with.
	t.Run("a metadata read runs the parent first", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		ax, _ := a.x(t)
		require.NoError(t, a.cache.EvaluateParts(a.ctx, ax, ContainerPartFS, ContainerPartExecMeta))

		dx, dRun := d.x(t)
		dy := d.withEnvFile(t, dx)
		require.Contains(t, d.env(t, dy), "VAR=d")
		require.EqualValues(t, 1, dRun.runs.Load(), "x runs before y's step")

		a.receive(t, d, dy)
		_, answered := a.held(t, "withEnvFileVariables", ax, false)
		require.False(t, answered, "d's y stands on d's run of x, not a's")
	})

	// a reads the environment of its y, and d reads it of its own and then
	// uploads a step over that y. a's y keeps a's environment, and what a
	// holds over it isn't d's.
	t.Run("two engines that read the metadata", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		ax, aRun := a.x(t)
		ay := a.withEnvFile(t, ax)
		require.Contains(t, a.env(t, ay), "VAR=a")
		require.EqualValues(t, 1, aRun.runs.Load())

		dx, _ := d.x(t)
		dw := d.withEnv(t, d.withEnvFile(t, dx))
		require.Contains(t, d.env(t, dw), "VAR=d")

		a.receive(t, d, dw)
		_, answered := a.held(t, "withEnvVariable", ay, true)
		require.False(t, answered, "d's step over its y isn't one over a's")
		require.Contains(t, a.env(t, a.withEnv(t, ay)), "VAR=a")
	})

	// d uploads y before anything runs, then runs x, reads the environment of
	// a step over y and uploads that step. That upload names the runs of x and y,
	// though the store has both rows, so that d's step over y doesn't land over a's
	// own y.
	t.Run("a step uploaded before it ran", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		dx, _ := d.x(t)
		dy := d.withEnvFile(t, dx)
		unrun := d.upload(t, dy)
		require.False(t, namesRun(unrun, d.run(t, dx)))
		require.False(t, namesRun(unrun, d.run(t, dy)))
		require.NoError(t, d.cache.Evaluate(d.ctx, dx))
		dw := d.withEnv(t, dy)
		require.Contains(t, d.env(t, dw), "VAR=d")
		ran := d.upload(t, dw)
		require.True(t, namesRun(ran, d.run(t, dx)))
		require.True(t, namesRun(ran, d.run(t, dy)))

		ax, _ := a.x(t)
		ay := a.withEnvFile(t, ax)
		require.Contains(t, a.env(t, ay), "VAR=a")
		a.receive(t, d, dw)
		_, answered := a.held(t, "withEnvVariable", ay, true)
		require.False(t, answered, "d's step over its y isn't one over a's")
		require.Contains(t, a.env(t, a.withEnv(t, ay)), "VAR=a")
	})

	// The write of a Dockerfile compat mount is its step, and runs after the
	// parent too.
	t.Run("a mount written over an unrun parent", func(t *testing.T) {
		t.Parallel()
		d := newSettleEngine(t, "d")
		dx, dRun := d.x(t)
		snapshot, _ := d.store.Build(t, nil, "mounted", "source")
		source := attachTransferObject(t, d.ctx, d.cache, d.srv, d.name, "directory", partTestDirectory(snapshot, "/"))
		ctr := NewContainer(dx.Self().Platform)
		ctr.Lazy = &ContainerWithMountedPathDockerfileCompatLazy{LazyState: NewLazyState(), Parent: dx, Target: "/src", Source: source, SourcePath: "/"}
		y := d.call(t, "__withMountedPathDockerfileCompat", dx, false, ctr)
		require.NoError(t, d.cache.EvaluateParts(d.ctx, y, ContainerPartMount("/src")))
		require.EqualValues(t, 1, dRun.runs.Load())
	})

	// The write also runs by its saved operation, on an engine that took y's
	// record with an offer of a mount y copied from x. x runs before it there
	// too, so that the run r then names of y is over a run of x that r names.
	t.Run("a mount written by its saved operation", func(t *testing.T) {
		t.Parallel()
		d, r := newSettleEngine(t, "d"), newSettleEngine(t, "r")
		directory := func(e settleEngine) dagql.ObjectResult[*Directory] {
			snapshot, _ := e.store.Build(t, nil, "mounted", "source")
			return attachTransferObject(t, e.ctx, e.cache, e.srv, e.name, "directory", partTestDirectory(snapshot, "/"))
		}
		source := directory(d)
		directory(r)

		withRO := NewContainer(d.base.Self().Platform)
		withRO.Lazy = &ContainerWithMountedDirectoryLazy{LazyState: NewLazyState(), Parent: d.base, Target: "/ro", Source: source, Readonly: true}
		mounted := d.call(t, "withMountedDirectory", d.base, true, withRO)
		write := func(parent dagql.ObjectResult[*Container], target string) dagql.ObjectResult[*Container] {
			ctr := NewContainer(parent.Self().Platform)
			ctr.Lazy = &ContainerWithMountedPathDockerfileCompatLazy{LazyState: NewLazyState(), Parent: parent, Target: target, Source: source, SourcePath: "/"}
			return d.call(t, "__withMountedPathDockerfileCompat", parent, false, ctr)
		}
		x := write(mounted, "/x")
		y := write(x, "/src")
		require.NoError(t, d.cache.EvaluateParts(d.ctx, y, ContainerPartMount("/ro")))
		exported, _ := d.export(t, nil, y)
		row := slices.IndexFunc(exported.Rows, func(row dagql.TransferredValue) bool { return row.Ordinal == exported.Roots[0].Ordinal })
		ry := r.merge(t, downloadWithOffers(exported, row, dagql.PersistedPartOffer{
			Address: dagql.PersistedPartAddress{Part: ContainerPartMount("/ro")},
			Value:   dagql.SnapshotValue{Kind: "directory", Path: "/"},
		}))
		require.NoError(t, r.cache.EvaluateParts(r.ctx, ry, ContainerPartMount("/src")))

		var writes int
		again, _ := r.export(t, nil, ry)
		for _, row := range again.Rows {
			if row.About.Field == "__withMountedPathDockerfileCompat" {
				writes++
				require.NotNil(t, row.Run, "x and y are both named by a run")
			}
		}
		require.Equal(t, 2, writes)
	})

	// The schema keys a Dockerfile compat mount on its parent's V and what it
	// mounts (withMountedPathDockerfileCompat). d uploads y before x runs, and a
	// holds it over its own run of x. d then runs x and y and uploads y again,
	// with the same digest: a's two y's stay apart, so what a made over the
	// first answers nothing over the second.
	t.Run("a content digest over an unrun parent", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		ax, _ := a.x(t)
		require.NoError(t, a.cache.EvaluateParts(a.ctx, ax, ContainerPartFS, ContainerPartExecMeta))

		dx, _ := d.x(t)
		parent := d.withEnv(t, dx)
		snapshot, _ := d.store.Build(t, nil, "mounted", "source")
		source := attachTransferObject(t, d.ctx, d.cache, d.srv, d.name, "directory", partTestDirectory(snapshot, "/"))
		ctr := NewContainer(dx.Self().Platform)
		ctr.Lazy = &ContainerWithMountedPathDockerfileCompatLazy{LazyState: NewLazyState(), Parent: parent, Target: "/src", Source: source, SourcePath: "/"}
		frame := d.frame(t, "__withMountedPathDockerfileCompat", parent, false)
		res, err := d.cache.GetOrInitCall(d.ctx, d.name, d.srv, &dagql.CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (dagql.AnyResult, error) {
			res, err := dagql.NewObjectResultForCall(ctr, d.srv, frame)
			if err != nil {
				return nil, err
			}
			parentDgst, err := dagql.HeldDigest(d.ctx, parent)
			if err != nil {
				return nil, err
			}
			return res.WithContentDigest(d.ctx, hashutil.HashStrings("__withMountedPathDockerfileCompat", string(parentDgst), "/src"))
		})
		require.NoError(t, err)
		y := res.(dagql.ObjectResult[*Container])

		first := a.receive(t, d, y)
		require.Contains(t, a.env(t, a.withEnv(t, first)), "A=1")

		require.NoError(t, d.cache.EvaluateParts(d.ctx, y, ContainerPartMount("/src")))
		require.NoError(t, d.cache.EvaluateParts(d.ctx, dx, ContainerPartFS, ContainerPartExecMeta))
		second := a.receive(t, d, y)
		_, answered := a.held(t, "withEnvVariable", second, true)
		require.False(t, answered, "what a made over the first y isn't over d's run of x")
	})

	// On d a function returns an object over z before x runs. z follows from y,
	// and y from x. a takes d's records of them. Each engine then runs x itself,
	// and a's function returns an object over a's z. What a makes over its object
	// answers nothing over d's.
	for name, object := range map[string]func(t *testing.T, e settleEngine, z dagql.ObjectResult[*Container]) dagql.ObjectResult[*Service]{
		"an object that holds what its function was given": func(t *testing.T, e settleEngine, z dagql.ObjectResult[*Container]) dagql.ObjectResult[*Service] {
			return e.returned(t, z, z)
		},
		"an object that holds what its function made": func(t *testing.T, e settleEngine, z dagql.ObjectResult[*Container]) dagql.ObjectResult[*Service] {
			return e.returned(t, e.base, z)
		},
		"an object that holds nothing of what its function was given": func(t *testing.T, e settleEngine, z dagql.ObjectResult[*Container]) dagql.ObjectResult[*Service] {
			return e.returned(t, z, e.base)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
			dx, dRun := d.x(t)
			dz := d.withEnv(t, d.withEnv(t, dx))
			dObject := object(t, d, dz)
			ax, aRun := a.x(t)
			az := a.receive(t, d, dz)

			require.NoError(t, d.cache.EvaluateParts(d.ctx, dx, ContainerPartFS, ContainerPartExecMeta))
			require.NoError(t, a.cache.EvaluateParts(a.ctx, ax, ContainerPartFS, ContainerPartExecMeta))
			require.EqualValues(t, 1, dRun.runs.Load())
			require.EqualValues(t, 1, aRun.runs.Load())
			over := a.call(t, "container", object(t, a, az), true, NewContainer(a.base.Self().Platform))
			d.receive(t, a, over)
			_, answered := d.held(t, "container", dObject, true)
			require.False(t, answered, "a's object is of a's run of x, and d's of d's")
		})
	}

	// d uploads y, bound, over a service whose command hasn't run, and then
	// runs something that starts the service. The store has y at the next upload,
	// which still says that the service's command ran.
	serviceRunsAfterAnUpload := func(t *testing.T, step func(*testing.T, settleEngine, dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container]) {
		t.Parallel()
		d := newSettleEngine(t, "d")
		dExec, dRun := d.x(t)
		dy := d.withEnvFile(t, d.withService(t, d.asService(t, dExec, "db")))
		require.Contains(t, d.env(t, dy), "VAR=d")
		require.Zero(t, dRun.runs.Load(), "reading y starts no service")
		require.False(t, namesRun(d.upload(t, dy), d.run(t, dExec)))

		over := step(t, d, dy)
		// Starting the service runs its command.
		require.NoError(t, d.cache.EvaluateParts(d.ctx, dExec, ContainerPartFS, ContainerPartExecMeta))
		require.NoError(t, d.cache.EvaluateParts(d.ctx, over, ContainerPartFS, ContainerPartExecMeta))

		require.True(t, namesRun(d.upload(t, over), d.run(t, dExec)), "the store hears that the service's command ran")
	}

	// The step holds the service as y does, so the upload reaches the service
	// without going through y.
	t.Run("a service that runs for a step over an uploaded one", func(t *testing.T) {
		serviceRunsAfterAnUpload(t, func(t *testing.T, d settleEngine, dy dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container] {
			return d.execOver(t, dy)
		})
	})

	// A service made of y starts y's services, which what is bound to it
	// doesn't hold: the upload has only y to reach them through.
	t.Run("a service that runs for a service made of an uploaded step", func(t *testing.T) {
		serviceRunsAfterAnUpload(t, func(t *testing.T, d settleEngine, dy dagql.ObjectResult[*Container]) dagql.ObjectResult[*Container] {
			return d.execOver(t, d.withService(t, d.asService(t, dy, "db")))
		})
	})

	// d binds a service whose command hasn't run, and passes the service's
	// hostname on in a variable. a takes the record before the command has run,
	// and starts the service itself. The variable has to name what a starts.
	t.Run("a service keeps its hostname", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		dx, _ := d.x(t)
		svc := d.asService(t, dx, "")
		dig, err := svc.ContentPreferredDigest(d.ctx)
		require.NoError(t, err)
		host, err := svc.Self().Hostname(d.ctx, dig)
		require.NoError(t, err)

		a.x(t)
		bound := a.receive(t, d, d.withService(t, svc))
		a.env(t, bound)
		require.Len(t, bound.Self().Services, 1)
		received := bound.Self().Services[0]
		require.Equal(t, host, received.Hostname, "what the container's record says")
		dig, err = received.Service.ContentPreferredDigest(a.ctx)
		require.NoError(t, err)
		starts, err := received.Service.Self().Hostname(a.ctx, dig)
		require.NoError(t, err)
		require.Equal(t, host, starts, "what a starts the service as")
	})

	// Each engine runs the command below the service itself. A string that a caller
	// has put the hostname into has to name the service over either run. An object
	// of a module that holds the run names a socket or an endpoint in the same way.
	t.Run("a service has one hostname over every run of its command", func(t *testing.T) {
		t.Parallel()
		// over returns the held digests of e's run and of the object that holds it,
		// the hostname of the service over the run, and the object's name.
		over := func(e settleEngine) (run, object digest.Digest, host string, name digest.Digest) {
			x, _ := e.x(t)
			require.NoError(t, e.cache.EvaluateParts(e.ctx, x, ContainerPartFS, ContainerPartExecMeta))
			run, err := dagql.HeldDigest(e.ctx, x)
			require.NoError(t, err)
			svc := e.asService(t, x, "")
			dig, err := svc.ContentPreferredDigest(e.ctx)
			require.NoError(t, err)
			host, err = svc.Self().Hostname(e.ctx, dig)
			require.NoError(t, err)
			returned := e.returned(t, e.base, x)
			object, err = dagql.HeldDigest(e.ctx, returned)
			require.NoError(t, err)
			name, err = returned.ContentPreferredDigest(e.ctx)
			require.NoError(t, err)
			return run, object, host, name
		}
		aRun, aObject, aHost, aName := over(newSettleEngine(t, "a"))
		dRun, dObject, dHost, dName := over(newSettleEngine(t, "d"))
		require.NotEqual(t, aRun, dRun)
		require.NotEqual(t, aObject, dObject)
		require.Equal(t, aHost, dHost)
		require.Equal(t, aName, dName)
	})

	// Nothing runs or is downloaded over a parent that is bound, and a step that
	// follows its inputs runs none of them.
	t.Run("a bound parent is left as it is", func(t *testing.T) {
		t.Parallel()
		a, d := newSettleEngine(t, "a"), newSettleEngine(t, "d")
		dx, dRun := d.x(t)
		require.Contains(t, d.env(t, d.withEnv(t, dx)), "A=1")
		require.Zero(t, dRun.runs.Load(), "a step that follows runs none of its parent")

		require.NoError(t, d.cache.EvaluateParts(d.ctx, dx, ContainerPartFS, ContainerPartExecMeta))
		a.receive(t, d, dx)
		ax, answered := a.held(t, "withExec", a.base, false)
		require.True(t, answered, "a holds d's run of x, and has downloaded none of it")
		require.Contains(t, a.env(t, a.withEnvFile(t, ax)), "VAR=a")
		require.True(t, dagql.HasPendingLazyEvaluation(ax), "x's parts stay where they are")
	})
}
