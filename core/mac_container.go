package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/vektah/gqlparser/v2/ast"
)

// MacContainer is an immutable combination of a Mac system and workspace.
type MacContainer struct {
	Services         ServiceBindings
	ServiceEndpoints map[string]macexec.ServiceEndpoint
	Machine          dagql.ObjectResult[*Mac]
	Workspace        dagql.ObjectResult[*Directory]
	LastAction       dagql.ObjectResult[*Directory]
	SystemState      dagql.ObjectResult[*Directory]
	Workdir          string
	Root             string
	Env              map[string]string
	Secrets          map[string]dagql.ObjectResult[*Secret]
}

func (*MacContainer) Type() *ast.Type {
	return &ast.Type{NamedType: "MacContainer", NonNull: true}
}

func (*MacContainer) TypeDescription() string {
	return `An immutable workspace for trusted native macOS builds. Changes return a new MacContainer. The workspace tracks inputs and outputs.

Use withExec for unprivileged commands that keep workspace changes. Eligible commands can share a VM. In a shared VM, each command can write only in its workspace and in its own temporary directory. Use TMPDIR for temporary files.

Use withSystemExec to run as root in a private VM and keep both workspace and VM filesystem changes.

A service binding gives a command an endpoint in the VM. Any process in the VM that knows the address and port can connect.`
}

func NewMacContainer(machine dagql.ObjectResult[*Mac], workspace dagql.ObjectResult[*Directory]) *MacContainer {
	// Equal selectors can share action results across sessions. The logical
	// root also classifies absolute paths in recipes before a VM exists.
	requirements := machine.Self().Requirements
	encoded, _ := json.Marshal([]string{
		requirements.GetArch(), requirements.GetFlavor(), requirements.GetMacosVersion(), requirements.GetXcodeVersion(),
	})
	digest := sha256.Sum256(encoded)
	return &MacContainer{
		Machine: machine, Workspace: workspace, Workdir: ".",
		Root: fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", digest[:16]),
		Env:  map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin"},
	}
}

func (c *MacContainer) WithServiceBinding(ctx context.Context, service dagql.ObjectResult[*Service], alias string) (*MacContainer, error) {
	if alias != "" && !mac.ValidServiceAlias(alias) {
		return nil, fmt.Errorf("invalid Mac service alias %q", alias)
	}
	if err := validateMacServiceTarget(service); err != nil {
		return nil, err
	}
	alias = strings.ToLower(alias)
	binding, digest, err := newServiceBinding(ctx, service, alias)
	if err != nil {
		return nil, err
	}
	cp := *c
	// Keep one entry per caller alias so replacing an alias does not replace
	// the other aliases for that service. The action groups entries by service.
	cp.Services = slices.Clone(c.Services)
	for i, existing := range cp.Services {
		if alias != "" && slices.Contains(existing.Aliases, alias) {
			cp.Services[i] = binding
			return &cp, nil
		}
		if alias == "" && len(existing.Aliases) == 0 {
			existingDigest, err := existing.Service.ContentPreferredDigest(ctx)
			if err != nil {
				return nil, err
			}
			if existingDigest == digest {
				return &cp, nil
			}
		}
	}
	cp.Services = append(cp.Services, binding)
	return &cp, nil
}

func (c *MacContainer) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var deps []dagql.AnyResult
	if err := attachMacInput(&c.Machine, &deps, attach); err != nil {
		return nil, err
	}
	for _, input := range []*dagql.ObjectResult[*Directory]{&c.Workspace, &c.LastAction, &c.SystemState} {
		if err := attachMacInput(input, &deps, attach); err != nil {
			return nil, err
		}
	}
	c.Secrets = maps.Clone(c.Secrets)
	for _, name := range slices.Sorted(maps.Keys(c.Secrets)) {
		secret := c.Secrets[name]
		if err := attachMacInput(&secret, &deps, attach); err != nil {
			return nil, err
		}
		c.Secrets[name] = secret
	}
	c.Services = slices.Clone(c.Services)
	for i := range c.Services {
		if err := attachMacInput(&c.Services[i].Service, &deps, attach); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

type MacContainerExecArgs struct {
	Args                  []string
	NoCache               bool
	TimeoutSeconds        int
	DisableDaggerInDagger bool
}

// ObserveMacContainerExec qualifies module cache reuse with the selected VM.
func ObserveMacContainerExec(ctx context.Context, c *MacContainer, a MacContainerExecArgs, system bool) error {
	if err := ObserveMacContainerOutputs(ctx, c); err != nil {
		return err
	}
	if c.Machine.Self().Provider.Self() != nil || a.NoCache || len(c.Secrets) != 0 || len(c.Services) != 0 {
		return ObservePrivateMac(ctx)
	}
	machine := c.Machine.Self()
	requirements := machine.Requirements
	requirements.PrivateMachine = true
	if system || c.SystemState.Self() != nil || machine.HasSystemChanges() {
		return ObserveMacStatePolicy(ctx, &requirements, system)
	}
	return ObserveMacBase(ctx, &requirements)
}

// ObserveMacContainerOutputs forwards observations when a caller reads an
// action that had already evaluated before the caller started.
func ObserveMacContainerOutputs(ctx context.Context, c *MacContainer) error {
	if c.LastAction.Self() == nil && c.SystemState.Self() == nil {
		return nil
	}
	return observeMacActionResults(ctx, c.LastAction, c.SystemState)
}

func observeMacActionResults(ctx context.Context, actions ...dagql.ObjectResult[*Directory]) error {
	recorder, err := macObservationRecorder(ctx)
	if err != nil {
		return err
	}
	seen := make(map[*MacWorkspaceLazy]bool)
	for len(actions) > 0 {
		last := len(actions) - 1
		dir := actions[last].Self()
		actions = actions[:last]
		if dir == nil {
			continue
		}
		lazy, ok := dir.Lazy.(*MacWorkspaceLazy)
		if !ok {
			return errors.New("rebuild the Mac container to use action results from an earlier engine session")
		}
		if seen[lazy] {
			continue
		}
		seen[lazy] = true
		if inputs := lazy.actionObservations.Load(); recorder != nil && inputs != nil {
			recorder.record(*inputs...)
		}
		actions = append(actions, lazy.PreviousAction, lazy.SystemState)
	}
	return nil
}

type macContainerExecMode int

const (
	macExecWorkspace macContainerExecMode = iota
	macExecSystem
	macExecCopy
)

func MacContainerExec(ctx context.Context, c *MacContainer, a MacContainerExecArgs) (*MacContainer, error) {
	return macContainerExec(ctx, c, a, macExecWorkspace)
}

func MacContainerSystemExec(ctx context.Context, c *MacContainer, a MacContainerExecArgs) (*MacContainer, error) {
	return macContainerExec(ctx, c, a, macExecSystem)
}

func macContainerExec(ctx context.Context, c *MacContainer, a MacContainerExecArgs, mode macContainerExecMode) (*MacContainer, error) {
	if len(c.ServiceEndpoints) > 0 && len(c.Services) == 0 {
		return nil, errors.New("Mac service endpoint variables require a service binding")
	}
	action := macexec.Action{
		Args: slices.Clone(a.Args), Workdir: c.Workdir, Env: maps.Clone(c.Env),
		ServiceEndpoints: maps.Clone(c.ServiceEndpoints),
		Root:             c.Root, SkipCache: a.NoCache || len(c.Services) != 0, TimeoutSeconds: a.TimeoutSeconds,
	}
	system := mode == macExecSystem
	if system && len(c.Secrets) != 0 {
		return nil, errors.New("withSystemExec cannot use secret variables. Use withExec for commands with secrets")
	}
	if err := action.Validate(); err != nil {
		return nil, err
	}
	spec := MacWorkspaceSpec{
		Action: action, SecretNames: slices.Sorted(maps.Keys(c.Secrets)), PrivateMachine: true,
		CaptureMachine: system, AsRoot: system, NestedSession: !a.DisableDaggerInDagger, GuestCopy: mode == macExecCopy,
	}
	spec.AllowSharedMachine = mode == macExecWorkspace && spec.canShareMacContainerMachine(c.Machine.Self(), c.SystemState.Self() != nil)
	for _, binding := range c.Services {
		// The spec keeps the caller aliases aligned with the service IDs. The
		// loader derives the canonical name from each service, including when
		// replaying specs from before canonical names were supported.
		alias := ""
		if len(binding.Aliases) != 0 {
			alias = binding.Aliases[0]
		}
		spec.ServiceAliases = append(spec.ServiceAliases, alias)
	}
	if spec.AllowSharedMachine && c.LastAction.Self() == nil {
		// Keep the first action's path in descendants. Files may contain
		// absolute paths. The execution nonce must not affect this path.
		root, err := c.sharedWorkspaceRoot(ctx, spec)
		if err != nil {
			return nil, err
		}
		spec.Action.Root = root
	}
	if action.SkipCache || len(spec.SecretNames) > 0 {
		spec.Nonce = rand.Text()
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	machineID, err := c.Machine.ID()
	if err != nil {
		return nil, err
	}
	args := []dagql.NamedInput{
		{Name: "spec", Value: dagql.String(payload)},
		{Name: "machine", Value: dagql.NewID[*Mac](machineID)},
	}
	if c.SystemState.Self() != nil {
		id, err := c.SystemState.ID()
		if err != nil {
			return nil, err
		}
		args = append(args, dagql.NamedInput{Name: "systemState", Value: dagql.Opt(dagql.NewID[*Directory](id))})
	}
	if c.LastAction.Self() != nil {
		id, err := c.LastAction.ID()
		if err != nil {
			return nil, err
		}
		args = append(args, dagql.NamedInput{Name: "previousAction", Value: dagql.Opt(dagql.NewID[*Directory](id))})
	}
	secrets := make(dagql.ArrayInput[SecretID], 0, len(spec.SecretNames))
	for _, name := range spec.SecretNames {
		id, err := c.Secrets[name].ID()
		if err != nil {
			return nil, err
		}
		secrets = append(secrets, dagql.NewID[*Secret](id))
	}
	args = append(args, dagql.NamedInput{Name: "secrets", Value: secrets})
	if len(c.Services) > 0 {
		services := make(dagql.ArrayInput[ServiceID], 0, len(c.Services))
		for _, binding := range c.Services {
			id, err := binding.Service.ID()
			if err != nil {
				return nil, err
			}
			services = append(services, dagql.NewID[*Service](id))
		}
		args = append(args, dagql.NamedInput{Name: "services", Value: services})
	}
	srv := dagql.CurrentDagqlServer(ctx)
	cp := *c
	cp.Root = spec.Action.Root
	if err := srv.Select(ctx, c.Workspace, &cp.LastAction, dagql.Selector{Field: "__macContainerAction", Args: args}); err != nil {
		return nil, err
	}
	id, err := cp.LastAction.ID()
	if err != nil {
		return nil, err
	}
	if err := srv.Select(ctx, c.Workspace, &cp.Workspace, dagql.Selector{Field: "__macContainerWorkspace", Args: []dagql.NamedInput{
		{Name: "action", Value: dagql.NewID[*Directory](id)},
	}}); err != nil {
		return nil, err
	}
	if spec.CaptureMachine {
		cp.SystemState = cp.LastAction
	}
	return &cp, nil
}

func (c *MacContainer) sharedWorkspaceRoot(ctx context.Context, spec MacWorkspaceSpec) (string, error) {
	workspace, err := c.Workspace.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	recipe, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	rootKey := sha256.New()
	_, _ = io.WriteString(rootKey, string(workspace))
	_, _ = rootKey.Write(recipe)
	for _, binding := range c.Services {
		serviceDigest, err := binding.Service.ContentPreferredDigest(ctx)
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(rootKey, "\x00"+string(serviceDigest))
	}
	return fmt.Sprintf("/private/tmp/dagger-mac-container-%x/container", rootKey.Sum(nil)[:16]), nil
}

func (spec MacWorkspaceSpec) canShareMacContainerMachine(machine *Mac, hasSystemState bool) bool {
	// A lazy checkpoint can cover the VM recipe. Only the resolved lease can
	// confirm that no changes remain to replay.
	// Only an explicit exclusive request sets this on the original recipe.
	// Resolution also requires private VM support for shared candidates.
	return !machine.Requirements.PrivateMachine && !spec.CaptureMachine && !spec.AsRoot && len(spec.SecretNames) == 0 &&
		(hasSystemState || !machine.HasSystemChanges()) && !path.IsAbs(spec.Action.Workdir)
}

type macContainerActionArgs struct {
	Services       []ServiceID                 `internal:"true" default:"[]"`
	Spec           string                      `internal:"true"`
	Machine        dagql.ID[*Mac]              `internal:"true"`
	SystemState    dagql.Optional[DirectoryID] `internal:"true"`
	PreviousAction dagql.Optional[DirectoryID] `internal:"true"`
	Secrets        []SecretID                  `internal:"true"`
}

func MacContainerAction(ctx context.Context, parent dagql.ObjectResult[*Directory], a macContainerActionArgs) (res dagql.ObjectResult[*Directory], _ error) {
	var spec MacWorkspaceSpec
	if err := json.Unmarshal([]byte(a.Spec), &spec); err != nil {
		return res, err
	}
	if err := spec.Action.Validate(); err != nil {
		return res, err
	}
	if !spec.PrivateMachine || !mac.ValidContainerRoot(spec.Action.Root) || spec.Exclusive || spec.Affinity != "" || len(spec.SecretNames) != len(a.Secrets) || len(spec.ServiceAliases) != len(a.Services) || (len(spec.Action.ServiceEndpoints) > 0 && len(a.Services) == 0) {
		return res, errors.New("invalid Mac container action")
	}
	srv := dagql.CurrentDagqlServer(ctx)
	machine, err := a.Machine.Load(ctx, srv)
	if err != nil {
		return res, err
	}
	if spec.AllowSharedMachine && !spec.canShareMacContainerMachine(machine.Self(), a.SystemState.Valid) {
		return res, errors.New("invalid shared Mac container action")
	}
	// The default provider's cache probes cannot validate a socket provider.
	// Keep its actions private even if both report the same environment ID.
	if machine.Self().Provider.Self() != nil {
		spec.Action.SkipCache = true
	}
	lazy := &MacWorkspaceLazy{LazyState: NewLazyState(), Parent: parent, Machine: machine, Spec: spec}
	if a.SystemState.Valid {
		lazy.SystemState, err = a.SystemState.Value.Load(ctx, srv)
		if err != nil {
			return res, err
		}
	}
	if a.PreviousAction.Valid {
		lazy.PreviousAction, err = a.PreviousAction.Value.Load(ctx, srv)
		if err != nil {
			return res, err
		}
	}
	lazy.Services, err = loadMacServiceBindings(ctx, srv, a.Services, spec.ServiceAliases)
	if err != nil {
		return res, err
	}
	for _, id := range a.Secrets {
		secret, err := id.Load(ctx, srv)
		if err != nil {
			return res, err
		}
		lazy.Secrets = append(lazy.Secrets, secret)
	}
	dagql.DeclinePersistence(ctx)
	res, err = dagql.NewObjectResultForCurrentCall(ctx, srv, NewMacDirectory(parent, lazy))
	if err != nil {
		return res, err
	}
	return BindMacSession(ctx, res, !lazy.mayPersistMacContainerAction())
}

type macContainerWorkspaceArgs struct {
	Action DirectoryID `internal:"true"`
	Path   string      `internal:"true" default:""`
	File   bool        `internal:"true" default:"false"`
}

func MacContainerWorkspace(ctx context.Context, parent dagql.ObjectResult[*Directory], a macContainerWorkspaceArgs) (*Directory, error) {
	action, err := a.Action.Load(ctx, dagql.CurrentDagqlServer(ctx))
	if err != nil {
		return nil, err
	}
	lazy, ok := action.Self().Lazy.(*MacWorkspaceLazy)
	if !ok || lazy.Output.Self() != nil || !lazy.Spec.PrivateMachine {
		return nil, errors.New("invalid Mac container action")
	}
	if a.File && a.Path == "" {
		return nil, errors.New("invalid Mac workspace projection")
	}
	if a.Path != "" {
		if err := macexec.LocalPath(a.Path, false); err != nil {
			return nil, err
		}
	}
	dagql.DeclinePersistence(ctx)
	return NewMacDirectory(parent, &MacWorkspaceLazy{
		LazyState: NewLazyState(), Parent: parent, Output: action,
		ProjectionPath: a.Path, ProjectFile: a.File,
	}), nil
}

// ProjectMacWorkspace selects a path directly from a captured action.
func ProjectMacWorkspace(ctx context.Context, workspace dagql.ObjectResult[*Directory], name string, file bool) (result dagql.ObjectResult[*Directory], ok bool, err error) {
	lazy, ok := workspace.Self().Lazy.(*MacWorkspaceLazy)
	if !ok || lazy.Output.Self() == nil || lazy.ProjectFile {
		return result, false, nil
	}
	// Keep nested selections relative to the original capture so a symlink
	// can refer to a sibling outside an intermediate directory.
	err = macexec.LocalPath(name, false)
	if err != nil {
		return result, true, err
	}
	name = path.Join(lazy.ProjectionPath, name)
	id, err := lazy.Output.ID()
	if err != nil {
		return result, true, err
	}
	err = dagql.CurrentDagqlServer(ctx).Select(ctx, lazy.Parent, &result, dagql.Selector{
		Field: "__macContainerWorkspace",
		Args: []dagql.NamedInput{
			{Name: "action", Value: dagql.NewID[*Directory](id)},
			{Name: "path", Value: dagql.String(name)},
			{Name: "file", Value: dagql.Boolean(file)},
		},
	})
	return result, true, err
}

// EvaluateMacContainer evaluates pending commands and staged changes.
// An unmodified capture needs no filesystem extraction here.
func EvaluateMacContainer(ctx context.Context, c *MacContainer) error {
	if err := ObserveMacContainerOutputs(ctx, c); err != nil {
		return err
	}
	workspace := c.Workspace
	if lazy, ok := workspace.Self().Lazy.(*MacWorkspaceLazy); ok && lazy.Output.Self() != nil && lazy.ProjectionPath == "" {
		workspace = lazy.Output
	}
	_, err := workspace.Self().Snapshot.GetOrEval(ctx, workspace.Result)
	return err
}

// SyncMacContainer evaluates the container and validates machine inputs without
// booting a VM just to apply pending file copies.
func SyncMacContainer(ctx context.Context, c *MacContainer) error {
	if err := EvaluateMacContainer(ctx, c); err != nil {
		return err
	}
	machine, err := MacContainerMachine(ctx, c)
	if err != nil {
		return err
	}
	firstCopy := 0
	if machine.capturedState != nil {
		firstCopy = machine.capturedState.AppliedCopies
	}
	for _, copy := range machine.SystemCopies[firstCopy:] {
		if copy.Overlay.Self() == nil {
			return errors.New("invalid Mac filesystem copy recipe")
		}
		if err := copy.Overlay.Self().Mount(ctx, copy.Overlay, func(root string) error {
			return macexec.WriteInputArchive(ctx, root, io.Discard)
		}); err != nil {
			return fmt.Errorf("validate Mac filesystem copy: %w", err)
		}
	}
	return nil
}

// MacContainerMachine returns the system descriptor for an interactive operation.
func MacContainerMachine(ctx context.Context, c *MacContainer) (*Mac, error) {
	if err := ObserveMacContainerOutputs(ctx, c); err != nil {
		return nil, err
	}
	machine := *c.Machine.Self()
	machine.privateMachine = true
	return macWithCapturedState(ctx, &machine, c.SystemState)
}

const macCapturedStateFilename = "machine-state.json"

type macCapturedState struct {
	Environment     string
	Scope           string `json:",omitempty"`
	ID              string
	AppliedCopies   int
	AppliedCommands int
}

func macWithCapturedState(ctx context.Context, machine *Mac, action dagql.ObjectResult[*Directory]) (*Mac, error) {
	if action.Self() == nil {
		return machine, nil
	}
	state := new(macCapturedState)
	if err := action.Self().Mount(ctx, action, func(root string) error {
		data, err := os.ReadFile(filepath.Join(root, macCapturedStateFilename))
		if err != nil {
			return err
		}
		return json.Unmarshal(data, state)
	}); err != nil {
		return nil, fmt.Errorf("read retained Mac VM state: %w", err)
	}
	if state.ID == "" || state.Environment == "" {
		return nil, errors.New("the Mac action returned an invalid retained system state")
	}
	cp := *machine
	if state.AppliedCopies < 0 || state.AppliedCopies > len(machine.SystemCopies) || state.AppliedCommands < 0 || state.AppliedCommands > len(machine.System) {
		return nil, errors.New("the retained Mac state does not match its system recipe")
	}
	cp.capturedState = state
	return &cp, nil
}

// MacContainerGuestPath copies an absolute VM path into a separate workspace.
func MacContainerGuestPath(ctx context.Context, c *MacContainer, name string) (out dagql.ObjectResult[*Directory], _ error) {
	if !path.IsAbs(name) || path.Clean(name) != name {
		return out, errors.New("expected a clean absolute path in the Mac VM")
	}
	if name == "/" || name == c.Root || strings.HasPrefix(c.Root, name+"/") {
		return out, errors.New("cannot copy a directory in the Mac VM that contains the container workspace")
	}
	srv := dagql.CurrentDagqlServer(ctx)
	branch := *c
	branch.Workdir, branch.Secrets, branch.Services, branch.ServiceEndpoints = ".", nil, nil, nil
	if err := srv.Select(ctx, srv.Root(), &branch.Workspace, dagql.Selector{Field: "directory"}); err != nil {
		return out, err
	}
	result, err := macContainerExec(ctx, &branch, MacContainerExecArgs{
		Args: []string{"/bin/cp", "-pRH", name, "result"}, NoCache: true, DisableDaggerInDagger: true,
	}, macExecCopy)
	if err != nil {
		return out, err
	}
	return result.Workspace, nil
}

func (lazy *MacWorkspaceLazy) mayPersistMacContainerAction() bool {
	return !lazy.Spec.Action.SkipCache && len(lazy.Services) == 0 && len(lazy.Spec.SecretNames) == 0
}

func (lazy *MacWorkspaceLazy) macContainerInputsArePrivate(ctx context.Context, machine *Mac) (bool, error) {
	inputs := []dagql.ObjectResult[*Directory]{lazy.Parent}
	if lazy.SystemState.Self() != nil {
		inputs = append(inputs, lazy.SystemState)
	}
	if lazy.PreviousAction.Self() != nil {
		inputs = append(inputs, lazy.PreviousAction)
	}
	for _, copy := range machine.SystemCopies {
		inputs = append(inputs, copy.Overlay)
	}
	for _, input := range inputs {
		private, err := macInputIsPrivate(ctx, input)
		if private || err != nil {
			return private, err
		}
	}
	return false, nil
}

func (lazy *MacWorkspaceLazy) runMacContainerAction(ctx context.Context, dir *Directory, machine *Mac, values map[string]string) (rerr error) {
	ctx = withMacActionTelemetry(ctx)
	private := *machine
	private.privateMachine = true
	state, err := resolveMacState(ctx, &private)
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, state.close()) }()
	if lazy.Spec.CaptureMachine && !state.environment.GetCaptureMachine() {
		return errors.New("the Mac provider cannot retain VM changes. Use withExec to keep only workspace changes")
	}
	lease := state.lease
	// Ask for a disposable VM by default. The execution protocol can accept
	// a shared VM only if both the engine and the provider approve it.
	lease.PrivateMachine = true
	lease.CaptureMachine = lazy.Spec.CaptureMachine
	lease.Root = lazy.Spec.AsRoot
	lease.Secrets = values
	needsScope := lazy.Spec.CaptureMachine || lazy.Spec.AsRoot || machine.HasSystemChanges() || lease.State != ""
	var scope string
	if needsScope {
		scope = state.environment.GetActionStateScope()
	}
	allowShared := lazy.Spec.AllowSharedMachine && len(lease.Replay) == 0 && (!needsScope || (lease.State != "" && scope != ""))
	if lazy.mayPersistMacContainerAction() && state.environment.GetRevision() != "" && (!needsScope || scope != "") {
		privateInput, err := lazy.macContainerInputsArePrivate(ctx, machine)
		if err != nil {
			return err
		}
		if !privateInput {
			if scope == "" {
				if err := observeMacBase(ctx, &state.requirements, state.environment.GetId()); err != nil {
					return err
				}
			}
			return dir.cachedMacAction(ctx, lazy.Parent, &state, MacActionSpec{
				Action: lazy.Spec.Action, NestedSession: lazy.Spec.NestedSession,
				AllowSharedMachine: allowShared, StateScope: scope,
				CaptureMachine: lease.CaptureMachine, Root: lease.Root,
			})
		}
	}
	if err := ObservePrivateMac(ctx); err != nil {
		return err
	}
	if err := dir.requirePrivateMacWorkspace(ctx); err != nil {
		return err
	}
	if err := state.stageCopies(ctx); err != nil {
		return err
	}
	return withMacActionWorkspace(ctx, lazy.Parent, allowShared, func(packed *macexec.WorkspaceInput) error {
		return lazy.runPreparedMacContainerAction(ctx, dir, &state, packed, allowShared)
	})
}

func (lazy *MacWorkspaceLazy) runPreparedMacContainerAction(ctx context.Context, dir *Directory, state *resolvedMacState, packed *macexec.WorkspaceInput, allowShared bool) error {
	lease := state.lease
	ctx, bindings, detach, err := startMacServiceBindings(ctx, lazy.Services)
	if err != nil {
		return err
	}
	defer detach()
	lease.ServiceEndpoints = bindings
	if lazy.Spec.NestedSession {
		var nested *macNestedSession
		ctx, nested, err = startMacNestedSession(ctx)
		if err != nil {
			return err
		}
		defer nested.close()
		lease.NestedSessionToken = nested.token
		lease.NestedSessionClientId = nested.clientID
	}
	if allowShared {
		ctx = macexec.WithSharedContainer(ctx)
	}
	_, err = dir.runPackedMacActionWithCapture(ctx, packed, state.client, lease, lazy.Spec.Action, state.captureMetadata())
	return errors.Join(err, context.Cause(ctx))
}

func (dir *Directory) replaceMacWorkspace(ctx context.Context, action dagql.ObjectResult[*Directory], name string, file bool) error {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	if _, err := action.Self().Snapshot.GetOrEval(ctx, action.Result); err != nil {
		return err
	}
	ref, err := q.SnapshotManager().New(ctx, nil)
	if err != nil {
		return err
	}
	defer ref.Release(context.WithoutCancel(ctx))
	err = action.Self().Mount(ctx, action, func(root string) error {
		return MountRef(ctx, ref, func(dest string, _ *mount.Mount) error {
			tree, err := macexec.OpenWorkspaceTree(root)
			if err != nil {
				return err
			}
			if file {
				return tree.ExtractFile(ctx, name, filepath.Join(dest, path.Base(name)))
			}
			if name == "" {
				name = "."
			}
			return tree.Extract(ctx, name, dest)
		})
	})
	if err != nil {
		return err
	}
	snapshot, err := ref.Commit(ctx)
	if err != nil {
		return err
	}
	dir.SetPath("/")
	dir.SetSnapshot(snapshot)
	return nil
}

func (s *resolvedMacState) captureMetadata() *macCapturedState {
	if !s.lease.GetCaptureMachine() {
		return nil
	}
	return &macCapturedState{
		Environment: s.lease.GetEnvironment(), Scope: s.environment.GetActionStateScope(),
		AppliedCopies: len(s.recipe.SystemCopies), AppliedCommands: len(s.recipe.System),
	}
}

func saveMacCapturedState(root string, state *mac.State, recipe *macCapturedState) error {
	if state == nil {
		return nil
	}
	if recipe == nil {
		return errors.New("missing Mac VM recipe for captured state")
	}
	metadata := *recipe
	metadata.ID = state.GetId()
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, macCapturedStateFilename), data, 0600)
}
