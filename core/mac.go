package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/layercopy"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Mac and MacTenant describe work. Live machines and worker connections are
// owned by a lease and never stored in these objects.
type Mac struct {
	Requirements   mac.Requirements
	System         []*mac.Command
	SystemCopies   []MacSystemCopy
	capturedState  *macCapturedState
	privateMachine bool
}

// MacSystemCopy is the overlay of consecutive copies to the same VM root.
type MacSystemCopy struct {
	AfterCommands int
	Home          bool
	Overlay       dagql.ObjectResult[*Directory]
}

func (m *Mac) HasSystemChanges() bool {
	return m.capturedState != nil || len(m.System) > 0 || len(m.SystemCopies) > 0
}

func (*Mac) Type() *ast.Type         { return &ast.Type{NamedType: "Mac", NonNull: true} }
func (*Mac) TypeDescription() string { return "An immutable native macOS VM configuration." }

func MacClient(ctx context.Context) (mac.Client, error) {
	return macClientForMethod(ctx, "/dagger.mac.Machines/Resolve")
}

func macClientForMethod(ctx context.Context, method string) (mac.Client, error) {
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	bk, err := q.Engine(ctx)
	if err != nil {
		return nil, err
	}
	if bk == nil || bk.GetMacProvisioningClient == nil {
		return nil, errors.New("Mac VMs require an attached client")
	}
	return bk.GetMacProvisioningClient(ctx, method)
}

// ResolveMacState resolves the caller's provider and prepares the required state.
func ResolveMacState(ctx context.Context, m *Mac) (mac.Client, *mac.LeaseRequest, error) {
	state, err := resolveMacState(ctx, m)
	if err == nil {
		err = state.stageCopies(ctx)
	}
	return state.client, state.lease, errors.Join(err, state.closeCopies())
}

type resolvedMacState struct {
	client       mac.Client
	lease        *mac.LeaseRequest
	environment  *mac.Environment
	requirements mac.Requirements
	recipe       *Mac
	persistent   bool
	copies       []packedMacSystemCopy
}

func resolveMacState(ctx context.Context, m *Mac) (state resolvedMacState, rerr error) {
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, state.closeCopies())
		}
	}()
	c, err := MacClient(ctx)
	if err != nil {
		return state, err
	}
	requirements := m.Requirements
	requirements.PrivateMachine = requirements.PrivateMachine || m.privateMachine
	env, err := c.Resolve(ctx, &requirements)
	if err != nil {
		return state, err
	}
	if env.GetId() == "" {
		return state, errors.New("Mac provider returned an empty environment ID")
	}
	if requirements.GetPrivateMachine() && !env.GetPrivateMachine() {
		return state, errors.New("the Mac provider does not support private VMs")
	}
	state = resolvedMacState{client: c, lease: &mac.LeaseRequest{Environment: env.Id}, environment: env, requirements: requirements, recipe: m}
	if m.capturedState != nil {
		if m.capturedState.Environment != env.Id || m.capturedState.Scope != "" && m.capturedState.Scope != env.GetActionStateScope() {
			return state, errors.New("the retained Mac VM state belongs to a different provider environment")
		}
		state.lease.State = m.capturedState.ID
	}
	recipe := *m
	if m.capturedState != nil {
		recipe.System = recipe.System[m.capturedState.AppliedCommands:]
		recipe.SystemCopies = slices.Clone(recipe.SystemCopies[m.capturedState.AppliedCopies:])
		for i := range recipe.SystemCopies {
			recipe.SystemCopies[i].AfterCommands -= m.capturedState.AppliedCommands
		}
	}
	commands, err := recipe.packSystemCommands(ctx, &state)
	if err != nil {
		return state, err
	}
	if m.privateMachine || m.capturedState != nil || !env.Snapshot || (len(recipe.System) == 0 && len(recipe.SystemCopies) > 0) {
		state.lease.Replay = commands
		return state, nil
	}
	if err := state.stageCopies(ctx); err != nil {
		return state, err
	}
	err = state.prepare(ctx, commands)
	if isUnavailableMacSnapshot(err) {
		// A parent snapshot can disappear after resolving a preceding step.
		err = state.prepare(ctx, commands)
	}
	return state, err
}

func (s *resolvedMacState) prepare(ctx context.Context, commands []*mac.Command) error {
	s.lease.State, s.persistent = "", false
	for _, cmd := range commands {
		state, err := s.client.Prepare(ctx, &mac.Preparation{Environment: s.environment.Id, Parent: s.lease.State, Command: cmd})
		if err != nil {
			return err
		}
		if state.GetId() == "" {
			return errors.New("Mac provider returned an empty state ID")
		}
		s.lease.State, s.persistent = state.Id, state.Persistent
	}
	return nil
}

func isUnavailableMacSnapshot(err error) bool {
	code := status.Code(err)
	return code == codes.NotFound || code == codes.FailedPrecondition
}

type MacTenant struct {
	Machine    dagql.ObjectResult[*Mac]
	Workspace  dagql.ObjectResult[*Directory]
	LastAction dagql.ObjectResult[*Directory]
	Exclusive  bool
	Affinity   string
	Workdir    string
	Env        map[string]string
	Secrets    map[string]dagql.ObjectResult[*Secret]
}

func (*MacTenant) Type() *ast.Type { return &ast.Type{NamedType: "MacTenant", NonNull: true} }
func (*MacTenant) TypeDescription() string {
	return "A native macOS workspace with declared inputs and outputs."
}

type MacActionSpec struct {
	NestedSession      bool `json:",omitempty"`
	Action             macexec.Action
	Environment        string
	State              string             `json:",omitempty"`
	CopyReplay         []macCopyReplayKey `json:",omitempty"`
	StateScope         string             `json:",omitempty"`
	ReplayDigest       string             `json:",omitempty"`
	AppliedCopies      int                `json:",omitempty"`
	AppliedCommands    int                `json:",omitempty"`
	CaptureMachine     bool               `json:",omitempty"`
	Root               bool               `json:",omitempty"`
	Workspace          string
	Persist            bool
	PrivateMachine     bool `json:",omitempty"`
	AllowSharedMachine bool `json:",omitempty"`
}

type MacWorkspaceSpec struct {
	NestedSession      bool     `json:",omitempty"`
	ServiceAliases     []string `json:",omitempty"`
	Action             macexec.Action
	Exclusive          bool
	Affinity           string
	Nonce              string
	SecretNames        []string
	PrivateMachine     bool `json:",omitempty"`
	CaptureMachine     bool `json:",omitempty"`
	AsRoot             bool `json:",omitempty"`
	AllowSharedMachine bool `json:",omitempty"`
}

// MacWorkspaceLazy represents either one client-bound action or the overlay
// that applies its declared outputs to the input workspace.
type MacWorkspaceLazy struct {
	Services ServiceBindings
	LazyState
	Parent             dagql.ObjectResult[*Directory]
	Machine            dagql.ObjectResult[*Mac]
	Spec               MacWorkspaceSpec
	Secrets            []dagql.ObjectResult[*Secret]
	Output             dagql.ObjectResult[*Directory]
	Paths              []string
	SystemState        dagql.ObjectResult[*Directory]
	PreviousAction     dagql.ObjectResult[*Directory]
	ReplaceWorkspace   bool
	actionObservations atomic.Pointer[[]dagql.ObservedInput]
}

func (lazy *MacWorkspaceLazy) Evaluate(ctx context.Context, dir *Directory) error {
	return dir.evaluateLazy(ctx, &lazy.LazyState, "Mac workspace", func(ctx context.Context) error {
		if lazy.Output.Self() != nil {
			if lazy.ReplaceWorkspace {
				return dir.replaceMacWorkspace(ctx, lazy.Output)
			}
			return dir.withMacOutputs(ctx, lazy.Parent, lazy.Output, lazy.Paths)
		}
		return lazy.evaluateAction(ctx, dir)
	})
}

func (lazy *MacWorkspaceLazy) evaluateAction(ctx context.Context, dir *Directory) (rerr error) {
	defer func() {
		if rerr != nil {
			if err := ObservePrivateMac(ctx); err != nil {
				rerr = errors.Join(rerr, err)
			}
		}
	}()
	// Materialize independent inputs before reserving a Mac or preparing state.
	if _, err := lazy.Parent.Self().Snapshot.GetOrEval(ctx, lazy.Parent.Result); err != nil {
		return err
	}
	values := make(map[string]string, len(lazy.Secrets))
	for i, secret := range lazy.Secrets {
		value, err := secret.Self().Plaintext(ctx)
		if err != nil {
			return err
		}
		if slices.Contains(value, byte(0)) {
			return fmt.Errorf("Mac secret variable %q contains NUL", lazy.Spec.SecretNames[i])
		}
		values[lazy.Spec.SecretNames[i]] = string(value)
	}
	if lazy.Spec.PrivateMachine {
		machine, err := macWithCapturedState(ctx, lazy.Machine.Self(), lazy.SystemState)
		if err != nil {
			return err
		}
		if err := observeMacActionResults(ctx, lazy.PreviousAction, lazy.SystemState); err != nil {
			return err
		}
		recorder := &functionCallMacObservations{}
		runCtx := context.WithValue(ctx, macObservationRecorderKey{}, recorder)
		err = lazy.runMacContainerAction(runCtx, dir, machine, values)
		inputs := recorder.snapshot()
		if err == nil {
			lazy.actionObservations.Store(&inputs)
		}
		return errors.Join(err, noteMacObservations(ctx, inputs))
	}
	state, err := resolveMacState(ctx, lazy.Machine.Self())
	if err != nil {
		return err
	}
	err = lazy.runResolvedAction(ctx, dir, &state, values)
	var acquireErr *macexec.AcquireError
	if state.lease.State == "" || !errors.As(err, &acquireErr) || !isUnavailableMacSnapshot(acquireErr) {
		return err
	}
	// Recheck state and compute a new action key when a snapshot disappears
	// between preparation and acquisition.
	state, err = resolveMacState(ctx, lazy.Machine.Self())
	if err != nil {
		return err
	}
	return lazy.runResolvedAction(ctx, dir, &state, values)
}

func (lazy *MacWorkspaceLazy) runResolvedAction(ctx context.Context, dir *Directory, state *resolvedMacState, values map[string]string) (rerr error) {
	defer func() { rerr = errors.Join(rerr, state.closeCopies()) }()
	action := lazy.Spec.Action
	lease := state.lease
	machine := lazy.Machine.Self()
	// Copy recipes already receive the private workspace handle when selected.
	if len(machine.System) > 0 && !state.persistent {
		if err := dir.requirePrivateMacWorkspace(ctx); err != nil {
			return err
		}
	}
	copyOnlyReplay := len(lease.Replay) > 0 && len(machine.System) == 0 && state.environment.GetRevision() != ""
	if !action.SkipCache && !lazy.Spec.Exclusive && len(values) == 0 && (lease.State == "" || state.persistent) && (len(lease.Replay) == 0 || copyOnlyReplay) {
		private, err := macInputIsPrivate(ctx, lazy.Parent)
		if err != nil {
			return err
		}
		for _, group := range machine.SystemCopies {
			if private {
				break
			}
			private, err = macInputIsPrivate(ctx, group.Overlay)
			if err != nil {
				return err
			}
		}
		if !private {
			if err := observeResolvedMacBase(ctx, machine, *state); err != nil {
				return err
			}
			return dir.cachedMacAction(ctx, lazy.Parent, state, MacActionSpec{Action: action})
		}
	}

	if err := ObservePrivateMac(ctx); err != nil {
		return err
	}
	if err := state.stageCopies(ctx); err != nil {
		return err
	}
	action.SkipCache = true
	lease.Exclusive = lazy.Spec.Exclusive
	lease.Affinity = lazy.Spec.Affinity
	lease.Secrets = values
	return dir.RunMacAction(ctx, lazy.Parent, state.client, lease, action)
}

type macActionInputKey struct{}

type macActionInput struct {
	workspace dagql.ObjectResult[*Directory]
	packed    *macexec.WorkspaceInput
	state     *resolvedMacState
	spec      string
}

type MacActionArgs struct {
	Spec string `internal:"true"`
}

// MacExecutionParentInput scopes construction of a Mac command to the client
// that can delegate its nested session. Effective metadata may instead name
// a shared workspace owner.
var MacExecutionParentInput = dagql.ImplicitInput{
	Name: "cacheMacExecutionParent",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		return dagql.String(macExecutionParentKey(ctx)), nil
	},
}

func macExecutionParentKey(ctx context.Context) string {
	if scope, ok := engine.ClientScopeFromContext(ctx); ok {
		return scope.SessionID() + "\x00" + scope.ClientID()
	}
	return ""
}

// ValidateMacActionInput runs before a cache lookup. A caller cannot replay an
// action solely from an environment ID and workspace digest.
func ValidateMacActionInput(ctx context.Context, _ dagql.ObjectResult[*Query], a MacActionArgs, req *dagql.CallRequest) error {
	request, spec, err := cachedMacActionInput(ctx, a)
	if err != nil {
		return err
	}
	if spec.NestedSession || spec.StateScope != "" {
		// Validate any saved checkpoint with the current caller. A miss can
		// also discover caller-specific inputs through the nested API.
		req.ResolveObservedInputs = ResolveObservedMacInputs
		if parent := macExecutionParentKey(ctx); parent != "" && req.ConcurrencyKey != "" {
			req.ConcurrencyKey += "\x00" + parent
		}
	}
	if spec.StateScope != "" {
		req.OnObservedInputs = noteMacObservations
		if spec.Root || spec.State != "" {
			if err := request.state.pinActionState(ctx, spec.State, spec.Root); err != nil {
				return err
			}
		}
	}
	return nil
}

func cachedMacActionInput(ctx context.Context, a MacActionArgs) (request macActionInput, spec MacActionSpec, _ error) {
	request, ok := ctx.Value(macActionInputKey{}).(macActionInput)
	if !ok || request.spec != a.Spec || request.state == nil || request.state.lease == nil {
		return request, spec, errors.New("cached Mac action requires a materialized workspace")
	}
	if err := json.Unmarshal([]byte(a.Spec), &spec); err != nil {
		return request, spec, err
	}
	lease := request.state.lease
	if spec.Environment != lease.Environment || spec.State != lease.State ||
		lease.Exclusive || lease.Affinity != "" || len(lease.Secrets) > 0 ||
		len(lease.ServiceEndpoints) > 0 || len(lease.ServiceBindings) > 0 ||
		lease.CaptureMachine != spec.CaptureMachine || lease.Root != spec.Root ||
		lease.PrivateMachine != spec.PrivateMachine || spec.NestedSession && !spec.PrivateMachine ||
		spec.Action.SkipCache || len(spec.Action.ServiceEndpoints) > 0 {
		return request, spec, errors.New("cached Mac action requires a matching shareable lease")
	}
	if spec.AllowSharedMachine && (!lease.PrivateMachine || (lease.State != "" && spec.StateScope == "") || len(lease.Replay) != 0 || !mac.ValidContainerRoot(spec.Action.Root) || spec.Root || spec.CaptureMachine) {
		return request, spec, errors.New("shared Mac execution requires a base image or a scoped snapshot")
	}
	if err := request.state.validateActionRecipe(spec); err != nil {
		return request, spec, err
	}
	return request, spec, nil
}

func (state *resolvedMacState) validateActionRecipe(spec MacActionSpec) error {
	if spec.StateScope == "" {
		if spec.Root || spec.CaptureMachine || spec.ReplayDigest != "" || spec.AppliedCopies != 0 || spec.AppliedCommands != 0 {
			return errors.New("cached Mac action requires a provider scope for VM changes")
		}
		keys, err := macCopyReplayKeys(state.lease.Replay)
		if err != nil {
			return err
		}
		if !slices.Equal(spec.CopyReplay, keys) {
			return errors.New("cached Mac action requires matching filesystem replay")
		}
		return nil
	}
	if !spec.PrivateMachine || (spec.AllowSharedMachine && spec.State == "") || state.recipe == nil ||
		spec.StateScope != state.environment.GetActionStateScope() || state.environment.GetRevision() == "" || !spec.Persist ||
		len(spec.CopyReplay) != 0 || spec.ReplayDigest != macActionReplayDigest(state.lease.Replay) ||
		spec.AppliedCopies != len(state.recipe.SystemCopies) || spec.AppliedCommands != len(state.recipe.System) ||
		spec.CaptureMachine && !state.environment.GetCaptureMachine() {
		return errors.New("cached Mac action requires a matching provider and VM recipe")
	}
	if spec.Root && !state.environment.GetRootAllowed() {
		return status.Error(codes.PermissionDenied, "enable allowRoot in the trusted Mac configuration to run this action as root")
	}
	return nil
}

func macActionReplayDigest(replay []*mac.Command) string {
	if len(replay) == 0 {
		return ""
	}
	data, _ := json.Marshal(replay)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (state *resolvedMacState) pinActionState(ctx context.Context, id string, root bool) error {
	_, err := state.client.PinActionState(ctx, &mac.ActionStatePinRequest{Environment: state.environment.GetId(), State: id, Root: root})
	if err != nil {
		return fmt.Errorf("validate retained Mac action state: %w", err)
	}
	return nil
}

func (dir *Directory) cachedMacAction(ctx context.Context, input dagql.ObjectResult[*Directory], state *resolvedMacState, spec MacActionSpec) error {
	packed, err := packMacWorkspace(ctx, input)
	if err != nil {
		return err
	}
	defer packed.Close()
	spec.Environment = state.environment.Id
	spec.State = state.lease.State
	if spec.StateScope == "" {
		spec.CopyReplay, err = macCopyReplayKeys(state.lease.Replay)
		if err != nil {
			return err
		}
	} else {
		spec.ReplayDigest = macActionReplayDigest(state.lease.Replay)
		spec.AppliedCopies = len(state.recipe.SystemCopies)
		spec.AppliedCommands = len(state.recipe.System)
	}
	spec.Workspace = packed.Digest
	spec.Persist = state.environment.Revision != ""
	spec.PrivateMachine = state.lease.PrivateMachine
	result, err := selectMacAction(ctx, input, packed, state, spec)
	if err != nil {
		return err
	}
	if spec.NestedSession {
		private, err := macInputIsPrivate(ctx, result)
		if err != nil {
			return err
		}
		if private {
			if err := ObservePrivateMac(ctx); err != nil {
				return err
			}
			if err := dir.requirePrivateMacWorkspace(ctx); err != nil {
				return err
			}
		}
	}
	return dir.copyMacSnapshot(ctx, result)
}

func selectMacAction(ctx context.Context, input dagql.ObjectResult[*Directory], packed *macexec.WorkspaceInput, state *resolvedMacState, spec MacActionSpec) (result dagql.ObjectResult[*Directory], _ error) {
	config, err := json.Marshal(spec)
	if err != nil {
		return result, err
	}
	// The packed workspace is a live input on a cache miss. The call key
	// and persisted result depend on its content, without the client's graph.
	request := macActionInput{workspace: input, packed: packed, state: state, spec: string(config)}
	ctx = context.WithValue(ctx, macActionInputKey{}, request)
	srv := dagql.CurrentDagqlServer(ctx)
	err = srv.Select(ctx, srv.Root(), &result, dagql.Selector{Field: "__macAction", Args: []dagql.NamedInput{{Name: "spec", Value: dagql.String(config)}}})
	return result, err
}

// RunCachedMacAction executes a cache miss for a verified workspace digest.
func RunCachedMacAction(ctx context.Context, _ *Query, a MacActionArgs) (res dagql.ObjectResult[*Directory], rerr error) {
	request, spec, err := cachedMacActionInput(ctx, a)
	if err != nil {
		return res, err
	}
	if request.packed == nil || request.packed.Digest != spec.Workspace {
		return res, errors.New("cached Mac action requires the matching workspace contents")
	}
	if !spec.Persist {
		dagql.DeclinePersistence(ctx)
	}
	if err := request.state.stageCopies(ctx); err != nil {
		return res, err
	}
	if len(request.state.lease.Replay) > 0 {
		// The Engine key covers the replay steps. The worker's key covers only
		// the base environment and workspace, so do not use its action cache.
		spec.Action.SkipCache = true
	}
	var nested *macNestedSession
	lease := *request.state.lease
	if spec.NestedSession {
		ctx, nested, err = startMacNestedSession(ctx)
		if err != nil {
			return res, err
		}
		defer nested.close()
		lease.NestedSessionToken = nested.token
		lease.NestedSessionClientId = nested.clientID
	}
	if spec.AllowSharedMachine {
		ctx = macexec.WithSharedContainer(ctx)
		if spec.Persist {
			ctx = macexec.WithVerifiedHostBlobInputs(ctx)
		}
	}
	dir := NewMacDirectory(request.workspace, nil)
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, dir.OnRelease(context.WithoutCancel(ctx)))
		}
	}()
	captured, actionErr := dir.runPackedMacActionWithCapture(ctx, request.packed, request.state.client, &lease, spec.Action, request.state.captureMetadata())
	if nested != nil {
		// Stop accepting requests before deciding whether this result can be shared.
		nested.close()
	}
	usedNested := nested != nil && nested.used.Load()
	res, err = cachedMacActionResult(ctx, dir, usedNested, actionErr)
	if err != nil || usedNested || spec.StateScope == "" {
		return res, err
	}
	if err := request.state.recordActionState(ctx, spec, captured); err != nil {
		return dagql.ObjectResult[*Directory]{}, err
	}
	return res, nil
}

func (state *resolvedMacState) recordActionState(ctx context.Context, spec MacActionSpec, captured *mac.State) error {
	id := spec.State
	if spec.CaptureMachine {
		if !captured.GetPersistent() || captured.GetId() == "" {
			return errors.New("the Mac provider did not return a durable VM state")
		}
		id = captured.GetId()
		if err := state.pinActionState(ctx, id, spec.Root); err != nil {
			return err
		}
	}
	observation, err := macStateObservation(&state.requirements, state.environment, id, spec.Root)
	if err != nil {
		return err
	}
	dagql.RecordObservedInputs(ctx, observation)
	if spec.State != "" && spec.State != id {
		parent, err := macStateObservation(&state.requirements, state.environment, spec.State, spec.Root)
		if err != nil {
			return err
		}
		dagql.RecordObservedInputs(ctx, parent)
	}
	return nil
}

func cachedMacActionResult(ctx context.Context, dir *Directory, usedNestedSession bool, actionErr error) (res dagql.ObjectResult[*Directory], _ error) {
	if usedNestedSession {
		dagql.RecordObservedInputs(ctx, dagql.ObservedInput{Selector: privateMacCacheSelector})
		dagql.DeclinePersistence(ctx)
	}
	if actionErr != nil {
		return res, actionErr
	}
	res, err := dagql.NewObjectResultForCurrentCall(ctx, dagql.CurrentDagqlServer(ctx), dir)
	if err != nil || !usedNestedSession {
		return res, err
	}
	return BindMacSession(ctx, res, true)
}

func NewMacDirectory(input dagql.ObjectResult[*Directory], lazy Lazy[*Directory]) *Directory {
	dir := &Directory{
		Platform: input.Self().Platform,
		Dir:      new(LazyAccessor[string, *Directory]),
		Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory]),
		Lazy:     lazy,
	}
	dir.SetPath("/")
	return dir
}

func packMacWorkspace(ctx context.Context, src dagql.ObjectResult[*Directory]) (packed *macexec.WorkspaceInput, _ error) {
	ctx, step := dagql.BeginStep(ctx, "pack Mac workspace")
	err := src.Self().Mount(ctx, src, func(input string) (err error) {
		packed, err = macexec.PrepareWorkspace(ctx, input)
		return err
	})
	step.End(err)
	return packed, err
}

func (dir *Directory) RunMacAction(ctx context.Context, src dagql.ObjectResult[*Directory], client mac.MachinesClient, lease *mac.LeaseRequest, action macexec.Action) error {
	packed, err := packMacWorkspace(ctx, src)
	if err != nil {
		return err
	}
	defer packed.Close()
	return dir.runPackedMacAction(ctx, packed, client, lease, action)
}

func (dir *Directory) runPackedMacAction(ctx context.Context, input *macexec.WorkspaceInput, client mac.MachinesClient, lease *mac.LeaseRequest, action macexec.Action) error {
	_, err := dir.runPackedMacActionWithCapture(ctx, input, client, lease, action, nil)
	return err
}

func (dir *Directory) runPackedMacActionWithCapture(ctx context.Context, input *macexec.WorkspaceInput, client mac.MachinesClient, lease *mac.LeaseRequest, action macexec.Action, capture *macCapturedState) (*mac.State, error) {
	if call := dagql.CurrentCall(ctx); call != nil && !macexec.PublicCallSpan(ctx).IsValid() {
		if digest, err := call.RecipeDigest(ctx); err == nil {
			ctx = macexec.WithCallDigest(ctx, string(digest))
		}
	}
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	if lease.GetPrivateMachine() {
		if engineClient, err := q.Engine(ctx); err == nil && engineClient.Interactive {
			args := slices.Clone(engineClient.InteractiveCommand)
			ctx = macexec.WithFailureShell(ctx, func(ctx context.Context, client mac.InteractiveClient, leaseID string, action macexec.Action, execErr error) error {
				return macFailureShell(ctx, client, leaseID, action, execErr, args)
			})
		}
	}
	ref, err := q.SnapshotManager().New(ctx, nil, bkcache.WithDescription("Mac workspace action"))
	if err != nil {
		return nil, err
	}
	defer ref.Release(context.WithoutCancel(ctx))
	var captured *mac.State
	err = MountRef(ctx, ref, func(output string, _ *mount.Mount) error {
		var err error
		captured, err = macexec.RunWithState(ctx, client, lease, action, input, output)
		if err != nil {
			return err
		}
		return saveMacCapturedState(output, captured, capture)
	})
	if err != nil {
		return nil, err
	}
	commitCtx, commit := dagql.BeginStep(ctx, "commit Mac action outputs")
	snap, err := ref.Commit(commitCtx)
	commit.End(err)
	if err != nil {
		return nil, err
	}
	dir.SetSnapshot(snap)
	return captured, nil
}

// BindMacSession scopes the deferred result and its dependents to the session
// that constructed it. An enclosing module cache hit cannot reuse private Mac
// results from another session, even if its recipe matches.
func BindMacSession[T dagql.Typed](ctx context.Context, res dagql.ObjectResult[T], private bool) (dagql.ObjectResult[T], error) {
	if private {
		if err := ObservePrivateMac(ctx); err != nil {
			return res, err
		}
	}
	handle, err := bindMacWorkspaceHandle(ctx, private)
	if err != nil {
		return res, err
	}
	return res.WithSessionResourceHandle(ctx, handle)
}

// Action wrappers use live evaluation metadata. A new engine cannot bind
// their handles even if a client reconnects with the same session ID.
var macWorkspaceHandleEpoch = rand.Text()

func MacProvisioningResourceMarker(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.Result[dagql.Boolean], error) {
	res, err := dagql.NewResultForCurrentCall(ctx, dagql.Boolean(true))
	if err != nil {
		return res, err
	}
	handle, err := dagql.MacProvisioningResourceHandle(ctx)
	if err != nil {
		return res, err
	}
	return res.WithSessionResourceHandle(ctx, handle)
}

func bindMacWorkspaceHandle(ctx context.Context, private bool) (dagql.SessionResourceHandle, error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return "", err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return "", err
	}
	handle := macWorkspaceHandle(md.SessionID, private)
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, struct{}{}); err != nil {
		return "", err
	}
	return handle, nil
}

func BindMacTenantSession(ctx context.Context, res dagql.ObjectResult[*MacTenant]) (dagql.ObjectResult[*MacTenant], error) {
	return BindMacSession(ctx, res, true)
}

func MacPrivateWorkspaceMarker(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct {
	Marker bool `internal:"true"`
}) (dagql.Result[dagql.Boolean], error) {
	res, err := dagql.NewResultForCurrentCall(ctx, dagql.Boolean(true))
	if err != nil {
		return res, err
	}
	handle, err := bindMacWorkspaceHandle(ctx, true)
	if err != nil {
		return res, err
	}
	return res.WithSessionResourceHandle(ctx, handle)
}

// An explicitly pinned recipe can still resolve to SSH replay or session-only
// state. Mark that output private before it or its dependents can be retained.
func (dir *Directory) requirePrivateMacWorkspace(ctx context.Context) error {
	host := dir.PartHostBinding()
	if host == nil {
		return nil
	}
	srv := dagql.CurrentDagqlServer(ctx)
	var marker dagql.Result[dagql.Typed]
	if err := srv.Select(ctx, srv.Root(), &marker, dagql.Selector{Field: "__macPrivateWorkspace", Args: []dagql.NamedInput{{Name: "marker", Value: dagql.Boolean(true)}}}); err != nil {
		return err
	}
	return host.AddDependencies(ctx, []dagql.AnyResult{marker})
}

func macWorkspaceHandle(sessionID string, private bool) dagql.SessionResourceHandle {
	prefix := "mac-workspace:"
	if private {
		prefix = "mac-private-workspace:"
	}
	return dagql.SessionResourceHandle(prefix + macWorkspaceHandleEpoch + ":" + sessionID)
}

func macInputIsPrivate(ctx context.Context, res dagql.ObjectResult[*Directory]) (bool, error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return false, err
	}
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return false, err
	}
	return cache.RequiresSessionResourcesExcept(res, macWorkspaceHandle(md.SessionID, false)), nil
}

// withMacOutputs replaces the declared paths with the captured nodes. A missing
// output removes its old node. Undeclared parents retain their original metadata.
func (dir *Directory) withMacOutputs(ctx context.Context, input, action dagql.ObjectResult[*Directory], paths []string) error {
	// Always evaluate action, including commands that declare no output paths.
	if _, err := action.Self().Snapshot.GetOrEval(ctx, action.Result); err != nil {
		return err
	}
	if len(paths) == 0 {
		return dir.copyMacSnapshot(ctx, input)
	}
	src, err := input.Self().Snapshot.GetOrEval(ctx, input.Result)
	if err != nil {
		return err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	ref, err := query.SnapshotManager().New(ctx, src, bkcache.WithDescription("Mac workspace outputs"))
	if err != nil {
		return err
	}
	defer ref.Release(context.WithoutCancel(ctx))
	applyCtx, apply := dagql.BeginStep(ctx, "apply Mac workspace outputs")
	err = action.Self().Mount(applyCtx, action, func(root string) error {
		return macexec.WithWorkspaceOutputs(applyCtx, root, paths, func(outputs string) error {
			return MountRef(applyCtx, ref, func(dest string, _ *mount.Mount) error {
				return replaceMacOutputs(applyCtx, outputs, dest, paths)
			})
		})
	})
	apply.End(err)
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

// copyMacSnapshot opens an independent reference for this directory result.
func (dir *Directory) copyMacSnapshot(ctx context.Context, source dagql.ObjectResult[*Directory]) error {
	snapshot, err := source.Self().Snapshot.GetOrEval(ctx, source.Result)
	if err != nil {
		return err
	}
	if snapshot != nil {
		query, err := CurrentQuery(ctx)
		if err != nil {
			return err
		}
		snapshot, err = query.SnapshotManager().GetBySnapshotID(ctx, snapshot.SnapshotID(), bkcache.NoUpdateLastUsed)
		if err != nil {
			return err
		}
	}
	dir.SetPath("/")
	dir.SetSnapshot(snapshot)
	return nil
}

func replaceMacOutputs(ctx context.Context, source, target string, paths []string) (rerr error) {
	if err := macexec.ValidateOutputPaths(paths); err != nil {
		return err
	}
	// Snapshot existing ancestors before any output changes them. Creating or
	// deleting a declared child must not change an undeclared directory's time.
	root, err := os.Lstat(target)
	if err != nil {
		return err
	}
	parents := map[string]time.Time{"": root.ModTime()}
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent := ""
		parts := strings.Split(name, "/")
		for _, part := range parts[:len(parts)-1] {
			parent = filepath.Join(parent, part)
			if _, ok := parents[parent]; ok {
				continue
			}
			info, err := os.Lstat(filepath.Join(target, parent))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("Mac output %q has a non-directory workspace ancestor %q", name, parent)
			}
			parents[parent] = info.ModTime()
		}
	}
	copier, err := layercopy.NewCopier(layercopy.Mount{Root: target})
	if err != nil {
		return err
	}
	defer func() {
		rerr = errors.Join(rerr, copier.Close())
		if rerr != nil {
			return
		}
		for name, mtime := range parents {
			p := filepath.Join(target, name)
			info, err := os.Lstat(p)
			if err == nil && !info.ModTime().Equal(mtime) {
				err = os.Chtimes(p, time.Time{}, mtime)
			}
			rerr = errors.Join(rerr, err)
		}
	}()
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(target, name)); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(source, name)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := copier.Copy(ctx, layercopy.Mount{Root: source}, name, name, layercopy.CopyOptions{ReplaceExisting: true, DisableSourceHardlinks: true}); err != nil {
			return err
		}
	}
	return nil
}
