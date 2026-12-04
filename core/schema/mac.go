package schema

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
)

type macSchema struct{}

const macAPIViewVersion = "v1.0.0-beta.32"

func (s macSchema) Install(srv *dagql.Server) {
	view := AfterVersion(macAPIViewVersion)
	srv.InstallObject(dagql.NewClass[*core.Mac](srv).View(view))
	srv.InstallObject(dagql.NewClass[*core.MacTenant](srv).View(view))
	dagql.Fields[*core.Query]{
		dagql.FuncWithDynamicInputs("__macAction", core.RunCachedMacAction, core.ValidateMacActionInput).IsPersistable().NotReplayable("Mac actions require a resolved provider"),
		dagql.NodeFunc("__macPrivateWorkspace", core.MacPrivateWorkspaceMarker).WithInput(dagql.PerClientInput),
		dagql.FuncWithDynamicInputs("mac", s.machine, s.observeMachine).View(view).WithInput(dagql.PerClientInput).Doc("Describe a Mac. Acquire capacity when a tenant action is evaluated."),
	}.Install(srv)
	dagql.Fields[*core.Mac]{
		dagql.Func("withDirectory", s.machineWithDirectory).Doc("Copy a Dagger directory into the guest filesystem. Relative paths start in the login user's home directory."),
		dagql.Func("withFile", s.machineWithFile).Doc("Copy a Dagger file into the guest filesystem. Relative paths start in the login user's home directory."),
		dagql.FuncWithDynamicInputs("withSystemExec", s.systemExec, observePrivateMac[*core.Mac]).Doc("Prepare a new machine state with an SSH command.").
			Args(
				dagql.Arg("args"),
				dagql.Arg("asRoot"),
				dagql.Arg("cacheKey").Doc("Identify pinned external inputs for reusing the prepared state across sessions. An empty key keeps it local to the session."),
			),
		dagql.NodeFuncWithDynamicInputs("tenant", s.tenant, s.observeTenant).WithInput(dagql.PerCallWhen("exclusive", dagql.PerClientInput)).
			Doc("Create an empty workspace on this machine state. An exclusive tenant keeps its machine until release or session end.").
			Args(dagql.Arg("exclusive").Doc("Keep one Mac for this tenant's actions, terminal, and desktop.")),
		dagql.NodeFuncWithDynamicInputs("desktop", macDesktop, observePrivateMac[*core.Mac]).WithInput(dagql.PerClientInput).Doc("Expose the Mac desktop as a VNC service on TCP port 5900."),
		dagql.NodeFunc("terminal", s.machineTerminal).
			DoNotCache("Opens an interactive terminal.").Reevaluate().NotReplayable("Requires an interactive client.").
			Doc("Open a native terminal on a temporary Mac. Return this Mac when the terminal exits.").
			Args(dagql.Arg("cmd").Doc("Run these arguments instead of the default macOS shell.")),
	}.Install(srv)
	dagql.Fields[*core.MacTenant]{
		dagql.Func("withDirectory", s.withDirectory).Doc("Copy a Dagger directory into the workspace."),
		dagql.Func("withFile", s.withFile).Doc("Copy a Dagger file into the workspace."),
		dagql.Func("withWorkdir", s.workdir).Doc("Set the workspace directory for subsequent operations."),
		dagql.Func("withEnvVariable", s.env).Doc("Set an environment variable for subsequent actions."),
		dagql.FuncWithDynamicInputs("withSecretVariable", s.secret, observePrivateMac[*core.MacTenant]).Doc("Supply a secret to subsequent actions through the leased Mac."),
		dagql.FuncWithDynamicInputs("withExec", s.exec, s.observeExec).WithInput(dagql.PerCallWhen("noCache", dagql.PerClientInput)).
			Doc("Run a native command and replace the declared paths with its outputs. Paths are relative to the working directory.").
			Args(
				dagql.Arg("args"),
				dagql.Arg("outputPaths"),
				dagql.Arg("noCache"),
				dagql.Arg("timeoutSeconds").Doc("Maximum command duration in seconds. Zero uses the default of 1800 seconds."),
			),
		dagql.NodeFunc("terminal", s.tenantTerminal).
			DoNotCache("Opens an interactive terminal.").Reevaluate().NotReplayable("Requires an interactive client.").
			Doc("Open a native terminal in a copy of the current workspace. Discard changes to the copy on exit. Secret variables are excluded.").
			Args(dagql.Arg("cmd").Doc("Run these arguments instead of the default macOS shell.")),
		dagql.NodeFuncWithDynamicInputs("desktop", tenantDesktop, observePrivateMac[*core.MacTenant]).WithInput(dagql.PerClientInput).NotReplayable("Requires the original exclusive tenant.").
			Doc("Expose the desktop of this exclusive tenant as a VNC service on TCP port 5900."),
		dagql.NodeFunc("release", s.release).
			DoNotCache("Releases a live Mac lease.").Reevaluate().NotReplayable("Requires the original exclusive tenant.").
			Doc("Release the Mac held by this exclusive tenant after its pending actions finish."),
		dagql.Func("directory", s.directory).Doc("Return a Dagger directory from the workspace."),
		dagql.Func("file", s.file).Doc("Return a Dagger file from the workspace."),
		dagql.Func("stdout", s.stdout).Doc("Return standard output from the last action."),
	}.Install(srv)
	dagql.Fields[*core.Directory]{
		dagql.NodeFunc("__macDeferredAction", s.deferredAction).WithInput(dagql.PerClientInput),
		dagql.NodeFunc("__macApply", s.applyOutputs).WithInput(dagql.PerClientInput),
	}.Install(srv)
}

type macArgs struct {
	Arch         string `default:""`
	Flavor       string `default:""`
	MacOSVersion string `name:"macOSVersion" default:""`
	XcodeVersion string `default:""`
}

func (a macArgs) requirements() mac.Requirements {
	return mac.Requirements{Arch: a.Arch, Flavor: a.Flavor, MacosVersion: a.MacOSVersion, XcodeVersion: a.XcodeVersion}
}

func (macSchema) machine(_ context.Context, _ *core.Query, a macArgs) (*core.Mac, error) {
	return &core.Mac{Requirements: a.requirements()}, nil
}

func (macSchema) observeMachine(ctx context.Context, _ dagql.ObjectResult[*core.Query], a macArgs, _ *dagql.CallRequest) error {
	requirements := a.requirements()
	return core.ObserveMacBase(ctx, &requirements)
}

func observePrivateMac[T dagql.Typed, A any](ctx context.Context, _ dagql.ObjectResult[T], _ A, _ *dagql.CallRequest) error {
	return core.ObservePrivateMac(ctx)
}
func (macSchema) systemExec(_ context.Context, m *core.Mac, a struct {
	Args     []string
	AsRoot   bool   `default:"false"`
	CacheKey string `default:""`
}) (*core.Mac, error) {
	if len(a.Args) == 0 || a.Args[0] == "" {
		return nil, errors.New("system command requires an executable")
	}
	for _, arg := range a.Args {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("system command arguments cannot contain NUL")
		}
	}
	cp := *m
	cp.System = append(slices.Clip(m.System), &mac.Command{Args: slices.Clone(a.Args), Root: a.AsRoot, CacheKey: a.CacheKey})
	return &cp, nil
}

type macTenantArgs struct {
	Exclusive bool `default:"false"`
}

func (macSchema) observeTenant(ctx context.Context, m dagql.ObjectResult[*core.Mac], a macTenantArgs, _ *dagql.CallRequest) error {
	if a.Exclusive || m.Self().HasSystemChanges() {
		return core.ObservePrivateMac(ctx)
	}
	return core.ObserveMacBase(ctx, &m.Self().Requirements)
}

func (macSchema) tenant(ctx context.Context, m dagql.ObjectResult[*core.Mac], a macTenantArgs) (res dagql.ObjectResult[*core.MacTenant], _ error) {
	workspace, err := macSelectDirectory(ctx, dagql.CurrentDagqlServer(ctx).Root(), "directory")
	if err != nil {
		return res, err
	}
	tenant := &core.MacTenant{
		Machine: m, Workspace: workspace, Exclusive: a.Exclusive, Workdir: ".",
		Env: map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin"},
	}
	if a.Exclusive {
		tenant.Affinity = rand.Text()
	}
	res, err = dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), tenant)
	if err != nil || !a.Exclusive {
		return res, err
	}
	return core.BindMacTenantSession(ctx, res)
}

func (macSchema) machineTerminal(ctx context.Context, m dagql.ObjectResult[*core.Mac], args core.ExecTerminalArgs) (dagql.ObjectResult[*core.Mac], error) {
	if err := core.ObservePrivateMac(ctx); err != nil {
		return m, err
	}
	id, err := m.ID()
	if err != nil {
		return m, err
	}
	return m, core.MacTerminal(ctx, id, m.Self(), nil, args.Cmd)
}

func (macSchema) tenantTerminal(ctx context.Context, t dagql.ObjectResult[*core.MacTenant], args core.ExecTerminalArgs) (dagql.ObjectResult[*core.MacTenant], error) {
	if err := core.ObservePrivateMac(ctx); err != nil {
		return t, err
	}
	id, err := t.ID()
	if err != nil {
		return t, err
	}
	return t, core.MacTerminal(ctx, id, t.Self().Machine.Self(), t.Self(), args.Cmd)
}

func (macSchema) release(ctx context.Context, t dagql.ObjectResult[*core.MacTenant], _ struct{}) (bool, error) {
	if err := core.ObservePrivateMac(ctx); err != nil {
		return false, err
	}
	err := core.ReleaseMacTenant(ctx, t.Self())
	return err == nil, err
}

func workspacePath(wd, p string) (string, error) {
	if strings.HasPrefix(p, "/") {
		wd = "."
		p = strings.TrimLeft(p, "/")
	}
	resolved := path.Join(wd, p)
	return resolved, macexec.LocalPath(resolved, true)
}

func macPathArg(p string) dagql.NamedInput {
	return dagql.NamedInput{Name: "path", Value: dagql.String(p)}
}

func macSelectDirectory(ctx context.Context, src dagql.AnyObjectResult, field string, args ...dagql.NamedInput) (dst dagql.ObjectResult[*core.Directory], err error) {
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, src, &dst, dagql.Selector{Field: field, Args: args})
	return
}

type macDirectoryArgs struct {
	Path      string
	Directory core.DirectoryID
}

func (a macDirectoryArgs) stage(ctx context.Context, workspace dagql.ObjectResult[*core.Directory], wd string) (dagql.ObjectResult[*core.Directory], error) {
	p, err := workspacePath(wd, a.Path)
	if err != nil {
		return workspace, err
	}
	return macSelectDirectory(ctx, workspace, "withDirectory", macPathArg(p), dagql.NamedInput{Name: "source", Value: a.Directory})
}

type macFileArgs struct {
	Path string
	File core.FileID
}

func (a macFileArgs) stage(ctx context.Context, workspace dagql.ObjectResult[*core.Directory], wd string) (dagql.ObjectResult[*core.Directory], error) {
	p, err := workspacePath(wd, a.Path)
	if err != nil {
		return workspace, err
	}
	if p == "." {
		return workspace, errors.New("file requires a destination name")
	}
	return macSelectDirectory(ctx, workspace, "withFile", macPathArg(p), dagql.NamedInput{Name: "source", Value: a.File})
}

// A group uses one destination root. Keep distinct roots and commands in order.
func stageMacSystemCopy(ctx context.Context, m *core.Mac, dest string, stage func(context.Context, dagql.ObjectResult[*core.Directory], string) (dagql.ObjectResult[*core.Directory], error)) (*core.Mac, error) {
	cp := *m
	cp.SystemCopies = slices.Clone(m.SystemCopies)
	home := !path.IsAbs(dest)
	if n := len(cp.SystemCopies); n == 0 || cp.SystemCopies[n-1].AfterCommands != len(m.System) || cp.SystemCopies[n-1].Home != home {
		overlay, err := macSelectDirectory(ctx, dagql.CurrentDagqlServer(ctx).Root(), "directory")
		if err != nil {
			return nil, err
		}
		cp.SystemCopies = append(cp.SystemCopies, core.MacSystemCopy{AfterCommands: len(m.System), Home: home, Overlay: overlay})
	}
	group := &cp.SystemCopies[len(cp.SystemCopies)-1]
	var err error
	group.Overlay, err = stage(ctx, group.Overlay, ".")
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

func (macSchema) machineWithDirectory(ctx context.Context, m *core.Mac, a macDirectoryArgs) (*core.Mac, error) {
	return stageMacSystemCopy(ctx, m, a.Path, a.stage)
}

func (macSchema) machineWithFile(ctx context.Context, m *core.Mac, a macFileArgs) (*core.Mac, error) {
	return stageMacSystemCopy(ctx, m, a.Path, a.stage)
}

func (macSchema) withDirectory(ctx context.Context, t *core.MacTenant, a macDirectoryArgs) (*core.MacTenant, error) {
	cp := *t
	var err error
	cp.Workspace, err = a.stage(ctx, t.Workspace, t.Workdir)
	return &cp, err
}

func (macSchema) withFile(ctx context.Context, t *core.MacTenant, a macFileArgs) (*core.MacTenant, error) {
	cp := *t
	var err error
	cp.Workspace, err = a.stage(ctx, t.Workspace, t.Workdir)
	return &cp, err
}

func (macSchema) workdir(ctx context.Context, t *core.MacTenant, a struct{ Path string }) (*core.MacTenant, error) {
	p, err := workspacePath(t.Workdir, a.Path)
	if err != nil {
		return nil, err
	}
	cp := *t
	cp.Workdir = p
	if p != "." {
		cp.Workspace, err = macSelectDirectory(ctx, t.Workspace, "withNewDirectory", macPathArg(p), dagql.NamedInput{Name: "permissions", Value: dagql.Int(0755)})
	}
	return &cp, err
}

var macEnvName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func macWithEnv(t *core.MacTenant, name string) (*core.MacTenant, error) {
	if !macEnvName.MatchString(name) {
		return nil, fmt.Errorf("invalid environment variable name %q", name)
	}
	cp := *t
	cp.Env = maps.Clone(t.Env)
	cp.Secrets = maps.Clone(t.Secrets)
	delete(cp.Env, name)
	delete(cp.Secrets, name)
	return &cp, nil
}

func (macSchema) env(_ context.Context, t *core.MacTenant, a struct{ Name, Value string }) (*core.MacTenant, error) {
	if strings.ContainsRune(a.Value, 0) {
		return nil, errors.New("environment variable values cannot contain NUL")
	}
	cp, err := macWithEnv(t, a.Name)
	if err != nil {
		return nil, err
	}
	cp.Env[a.Name] = a.Value
	return cp, nil
}

func (macSchema) secret(ctx context.Context, t *core.MacTenant, a struct {
	Name   string
	Secret core.SecretID
}) (*core.MacTenant, error) {
	cp, err := macWithEnv(t, a.Name)
	if err != nil {
		return nil, err
	}
	secret, err := a.Secret.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	if cp.Secrets == nil {
		cp.Secrets = make(map[string]dagql.ObjectResult[*core.Secret])
	}
	cp.Secrets[a.Name] = secret
	return cp, nil
}

type macExecArgs struct {
	Args           []string
	OutputPaths    []string `default:"[]"`
	NoCache        bool     `default:"false"`
	TimeoutSeconds int      `default:"0"`
}

func (macSchema) observeExec(ctx context.Context, t dagql.ObjectResult[*core.MacTenant], a macExecArgs, _ *dagql.CallRequest) error {
	tenant := t.Self()
	machine := tenant.Machine.Self()
	if a.NoCache || tenant.Exclusive || len(tenant.Secrets) > 0 || machine.HasSystemChanges() {
		return core.ObservePrivateMac(ctx)
	}
	return core.ObserveMacBase(ctx, &machine.Requirements)
}

func (macSchema) exec(ctx context.Context, t *core.MacTenant, a macExecArgs) (*core.MacTenant, error) {
	outputs := slices.Clone(a.OutputPaths)
	slices.Sort(outputs)
	action := macexec.Action{
		Args: slices.Clone(a.Args), Outputs: outputs, Workdir: t.Workdir, Env: t.Env,
		SkipCache: a.NoCache || t.Exclusive || len(t.Secrets) > 0, TimeoutSeconds: a.TimeoutSeconds,
	}
	if err := action.Validate(); err != nil {
		return nil, err
	}
	spec := core.MacWorkspaceSpec{Action: action, Exclusive: t.Exclusive, Affinity: t.Affinity, SecretNames: slices.Sorted(maps.Keys(t.Secrets))}
	if action.SkipCache {
		spec.Nonce = rand.Text()
	}
	config, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	machineID, err := t.Machine.ID()
	if err != nil {
		return nil, err
	}
	secrets := make(dagql.ArrayInput[core.SecretID], 0, len(t.Secrets))
	for _, name := range spec.SecretNames {
		id, err := t.Secrets[name].ID()
		if err != nil {
			return nil, err
		}
		secrets = append(secrets, dagql.NewID[*core.Secret](id))
	}
	cp := *t
	cp.LastAction, err = macSelectDirectory(ctx, t.Workspace, "__macDeferredAction",
		dagql.NamedInput{Name: "spec", Value: dagql.String(config)},
		dagql.NamedInput{Name: "machine", Value: dagql.NewID[*core.Mac](machineID)},
		dagql.NamedInput{Name: "secrets", Value: secrets},
	)
	if err != nil {
		return nil, err
	}
	actionID, err := cp.LastAction.ID()
	if err != nil {
		return nil, err
	}
	paths := make(dagql.ArrayInput[dagql.String], 0, len(outputs))
	for _, p := range outputs {
		paths = append(paths, dagql.String(path.Join(action.Workdir, p)))
	}
	cp.Workspace, err = macSelectDirectory(ctx, t.Workspace, "__macApply",
		dagql.NamedInput{Name: "action", Value: dagql.NewID[*core.Directory](actionID)},
		dagql.NamedInput{Name: "paths", Value: paths},
	)
	return &cp, err
}

func (macSchema) applyOutputs(ctx context.Context, src dagql.ObjectResult[*core.Directory], a struct {
	Action core.DirectoryID `internal:"true"`
	Paths  []string         `internal:"true"`
}) (*core.Directory, error) {
	action, err := a.Action.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	dagql.DeclinePersistence(ctx)
	return core.NewMacDirectory(src, &core.MacWorkspaceLazy{
		LazyState: core.NewLazyState(),
		Parent:    src,
		Output:    action,
		Paths:     a.Paths,
	}), nil
}

func (macSchema) deferredAction(ctx context.Context, src dagql.ObjectResult[*core.Directory], a struct {
	Spec    string              `internal:"true"`
	Machine dagql.ID[*core.Mac] `internal:"true"`
	Secrets []core.SecretID     `internal:"true"`
}) (res dagql.ObjectResult[*core.Directory], _ error) {
	var spec core.MacWorkspaceSpec
	if err := json.Unmarshal([]byte(a.Spec), &spec); err != nil {
		return res, err
	}
	if err := spec.Action.Validate(); err != nil {
		return res, err
	}
	if spec.Exclusive != (spec.Affinity != "") {
		return res, errors.New("exclusive Mac action requires an exclusive tenant lease ID")
	}
	if len(spec.SecretNames) != len(a.Secrets) {
		return res, errors.New("provide a value for each Mac secret name")
	}
	srv := dagql.CurrentDagqlServer(ctx)
	machine, err := a.Machine.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	secrets := make([]dagql.ObjectResult[*core.Secret], 0, len(a.Secrets))
	for _, id := range a.Secrets {
		secret, err := id.Load(ctx, srv)
		if err != nil {
			return res, err
		}
		secrets = append(secrets, secret)
	}
	dagql.DeclinePersistence(ctx)
	dir := core.NewMacDirectory(src, &core.MacWorkspaceLazy{
		LazyState: core.NewLazyState(), Parent: src, Machine: machine, Spec: spec, Secrets: secrets,
	})
	res, err = dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
	if err != nil {
		return res, err
	}
	preparationHasUnpinnedInputs := len(machine.Self().SystemCopies) > 0 || slices.ContainsFunc(machine.Self().System, func(cmd *mac.Command) bool {
		return cmd.GetCacheKey() == ""
	})
	return core.BindMacSession(ctx, res, spec.Action.SkipCache || spec.Exclusive || len(secrets) > 0 || preparationHasUnpinnedInputs)
}

func (macSchema) directory(ctx context.Context, t *core.MacTenant, a struct{ Path string }) (dagql.ObjectResult[*core.Directory], error) {
	p, err := workspacePath(t.Workdir, a.Path)
	if err != nil || p == "." {
		return t.Workspace, err
	}
	return macSelectDirectory(ctx, t.Workspace, "directory", macPathArg(p))
}

func (macSchema) file(ctx context.Context, t *core.MacTenant, a struct{ Path string }) (f dagql.ObjectResult[*core.File], err error) {
	p, err := workspacePath(t.Workdir, a.Path)
	if err != nil {
		return f, err
	}
	if p == "." {
		return f, errors.New("file requires a name")
	}
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, t.Workspace, &f, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg(p)}})
	return
}

func (macSchema) stdout(ctx context.Context, t *core.MacTenant, _ struct{}) (out dagql.String, err error) {
	if t.LastAction.Self() == nil {
		return "", errors.New("no command output for the Mac tenant")
	}
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, t.LastAction, &out, dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("stdout")}}, dagql.Selector{Field: "contents"})
	return
}
