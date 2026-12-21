package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/session/windowsvm"
	"github.com/dagger/dagger/engine/session/windowsvm/workspace"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type WindowsProvider struct{ ProviderSocket }

func (*WindowsProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "WindowsProvider", NonNull: true}
}
func (*WindowsProvider) TypeDescription() string {
	return "A server that supplies Windows virtual machines."
}
func (*WindowsProvider) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	sock, err := decodeProviderSocket(ctx, dec, payload)
	if err != nil {
		return nil, err
	}
	return &WindowsProvider{sock}, nil
}

// Each command captures only the changes since the previous command.
// Secret values are resolved just before the provider call.
type windowsInputs struct {
	Services  ServiceBindings
	Endpoints map[string]WindowsEndpoint
	Workdir   string
	Env       map[string]string
	Secrets   map[string]dagql.ObjectResult[*Secret]
	Overlay   dagql.ObjectResult[*Directory]
}
type windowsStep struct {
	nested bool
	windowsInputs
	args    []string
	system  bool
	timeout int
}
type WindowsContainer struct {
	windowsInputs
	Provider  dagql.ObjectResult[*WindowsProvider]
	Exclusive bool
	Version   string
	steps     []windowsStep
}

func (*WindowsContainer) Type() *ast.Type {
	return &ast.Type{NamedType: "WindowsContainer", NonNull: true}
}
func (*WindowsContainer) TypeDescription() string {
	return "A Windows workspace for trusted commands. Each sequence runs in a fresh user account."
}
func (c *WindowsContainer) HasCommands() bool { return len(c.steps) > 0 }

func (c *WindowsContainer) WithCommand(args []string, system bool, timeout int, nested bool) (*WindowsContainer, error) {
	if len(args) == 0 || args[0] == "" {
		return nil, errors.New("specify a Windows executable")
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return nil, errors.New("arguments on Windows cannot contain NUL")
		}
	}
	if timeout < 0 || timeout > 7200 {
		return nil, errors.New("the Windows timeout must be between 0 and 7200 seconds")
	}
	next := *c
	next.Exclusive = c.Exclusive || system || nested || len(c.Services) > 0
	next.steps = append(slices.Clip(c.steps), windowsStep{nested: nested, windowsInputs: c.windowsInputs, args: slices.Clone(args), system: system, timeout: timeout})
	next.Overlay = dagql.ObjectResult[*Directory]{}
	return &next, nil
}
func (c *WindowsContainer) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var deps []dagql.AnyResult
	if err := attachMacInput(&c.Provider, &deps, attach); err != nil {
		return nil, err
	}
	inputs := func(i *windowsInputs) error {
		if err := attachMacInput(&i.Overlay, &deps, attach); err != nil {
			return err
		}
		i.Services = slices.Clone(i.Services)
		for idx := range i.Services {
			if err := attachMacInput(&i.Services[idx].Service, &deps, attach); err != nil {
				return err
			}
		}
		i.Secrets = maps.Clone(i.Secrets)
		for _, name := range slices.Sorted(maps.Keys(i.Secrets)) {
			s := i.Secrets[name]
			if err := attachMacInput(&s, &deps, attach); err != nil {
				return err
			}
			i.Secrets[name] = s
		}
		return nil
	}
	if err := inputs(&c.windowsInputs); err != nil {
		return nil, err
	}
	c.steps = slices.Clone(c.steps)
	for i := range c.steps {
		if err := inputs(&c.steps[i].windowsInputs); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

// The engine chooses the typed route from its held client scope. Supplying an
// explicit provider replaces only this call's route.
func (c *WindowsContainer) withProvider(ctx context.Context, fn func(context.Context, windowsvm.ProviderClient) error) error {
	ctx, cancel := context.WithCancel(metadata.NewOutgoingContext(ctx, nil))
	defer cancel()
	if p := c.Provider.Self(); p != nil {
		return lookupOnSocket(ctx, p.Socket.Self(), func(ctx context.Context, cc grpc.ClientConnInterface) error {
			return fn(ctx, windowsvm.NewProviderClient(cc))
		})
	}
	q, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	bk, err := q.Engine(ctx)
	if err != nil {
		return err
	}
	if bk == nil || bk.GetWindowsProvisioningClient == nil {
		return errors.New("running Windows requires an attached client")
	}
	provider, err := bk.GetWindowsProvisioningClient(ctx, c.Exclusive)
	if err != nil {
		return err
	}
	return fn(ctx, provider)
}

type windowsUpload struct {
	stream windowsvm.Provider_RunClient
	step   uint32
}

func (w windowsUpload) Write(b []byte) (int, error) {
	sent := 0
	for len(b) > 0 {
		n := min(len(b), 128<<10)
		if err := w.stream.Send(&windowsvm.Input{Step: w.step, Data: slices.Clone(b[:n])}); err != nil {
			return sent, err
		}
		sent += n
		b = b[n:]
	}
	return sent, nil
}

func (c *WindowsContainer) execute(ctx context.Context, client windowsvm.ProviderClient, root string, term *engineutil.TerminalClient) (rerr error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer func() {
		if cause := context.Cause(ctx); cause != nil {
			rerr = cause
		}
	}()
	plan := &windowsvm.Plan{Exclusive: c.Exclusive, ExportWorkspace: term == nil, WindowsVersion: c.Version}
	var secrets []string
	live := false
	relays := make([]windowsRelay, len(c.steps))
	for idx, step := range c.steps {
		cmd := &windowsvm.Command{Args: step.args, System: step.system, Workdir: step.Workdir, TimeoutSeconds: int32(step.timeout), Overlay: step.Overlay.Self() != nil, Env: maps.Clone(step.Env)}
		for name, secret := range step.Secrets {
			value, err := secret.Self().Plaintext(ctx)
			if err != nil {
				return err
			}
			if strings.IndexByte(string(value), 0) >= 0 {
				return errors.New("secret variables on Windows cannot contain NUL")
			}
			if cmd.Env == nil {
				cmd.Env = map[string]string{}
			}
			cmd.Env[name] = string(value)
			if len(value) > 0 {
				secrets = append(secrets, string(value))
			}
		}
		detach, err := step.startServices(ctx, cmd, &relays[idx], cancel)
		if err != nil {
			return err
		}
		defer detach()
		if term != nil {
			cmd.Terminal = true
			relays[idx].terminal = term
		}
		if step.nested {
			dial, session, err := startNativeSession(ctx, "windows")
			if err != nil {
				return err
			}
			defer session.close()
			cmd.NestedClientId = session.clientID
			cmd.NestedToken = session.token
			secrets = append(secrets, session.token)
			relays[idx].routes = append(relays[idx].routes, dial)
			live = true
		}
		live = live || cmd.Terminal || len(cmd.Listeners) > 0
		plan.Commands = append(plan.Commands, cmd)
	}
	if len(secrets) > 0 {
		defer func() {
			if rerr != nil {
				rerr = errors.New("the Windows command with secret variables failed")
			}
		}()
	}
	stream, err := client.Run(ctx)
	if err != nil {
		return err
	}
	if err := c.sendWindowsPlan(ctx, stream, plan, live, relays); err != nil {
		return err
	}
	return receiveWindowsResult(ctx, stream, root, term != nil, secrets)
}

func (c *WindowsContainer) sendWindowsPlan(ctx context.Context, stream windowsvm.Provider_RunClient, plan *windowsvm.Plan, live bool, relays []windowsRelay) error {
	if err := stream.Send(&windowsvm.Input{Plan: plan}); err != nil {
		return err
	}
	for i, step := range c.steps {
		if step.Overlay.Self() == nil {
			continue
		}
		if err := step.Overlay.Self().Mount(ctx, step.Overlay, func(dir string) error {
			return workspace.Pack(ctx, dir, windowsUpload{stream: stream, step: uint32(i)})
		}); err != nil {
			return err
		}
	}
	if live {
		if err := stream.Send(&windowsvm.Input{Uploaded: true}); err != nil {
			return err
		}
		for idx, cmd := range plan.Commands {
			if !cmd.Terminal && cmd.NestedClientId == "" && len(cmd.Listeners) == 0 {
				continue
			}
			frame, err := stream.Recv()
			if err != nil {
				return err
			}
			if frame.Bridge == nil || int(frame.Bridge.Step) != idx {
				return errors.New("the Windows provider does not support this live command")
			}
			if err := windowsvm.ServeCommand(ctx, stream, uint32(idx), relays[idx]); err != nil {
				return err
			}
		}
	}
	return stream.CloseSend()
}

func receiveWindowsResult(ctx context.Context, stream windowsvm.Provider_RunClient, root string, terminal bool, secrets []string) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.Result == nil || len(first.Data) > 0 {
		return errors.New("missing Windows result")
	}
	if terminal {
		_, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		return err
	}
	stdout := redactWindowsOutput(string(first.Result.Stdout), secrets)
	if err := os.WriteFile(filepath.Join(root, "stdout"), []byte(stdout), 0600); err != nil {
		return err
	}
	dir := filepath.Join(root, "workspace")
	if err := os.Mkdir(dir, 0755); err != nil {
		return err
	}
	var total int64
	archive, err := os.CreateTemp("", "windows-output-")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	for {
		frame, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		total += int64(len(frame.Data))
		if frame.Result != nil || len(frame.Data) == 0 || total > workspace.MaxBytes {
			return errors.New("invalid Windows workspace response")
		}
		if _, err := archive.Write(frame.Data); err != nil {
			return err
		}
	}
	if total < 1024 {
		return errors.New("missing Windows workspace archive")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return workspace.Extract(ctx, dir, archive)
}

// Publish stdout and the workspace together. All projections of one action
// see the same files, account and command output.
func (c *WindowsContainer) Run(ctx context.Context) (*Directory, error) {
	if !c.HasCommands() {
		return nil, errors.New("run a Windows command first")
	}
	dagql.DeclinePersistence(ctx)
	q, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := q.SnapshotManager().New(ctx, nil, bkcache.WithDescription("Windows command sequence"))
	if err != nil {
		return nil, err
	}
	defer ref.Release(context.WithoutCancel(ctx))
	err = MountRef(ctx, ref, func(root string, _ *mount.Mount) error {
		return c.withProvider(ctx, func(ctx context.Context, client windowsvm.ProviderClient) error {
			return c.execute(ctx, client, root, nil)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("run Windows sequence: %w", err)
	}
	snap, err := ref.Commit(ctx)
	if err != nil {
		return nil, err
	}
	dir := &Directory{Platform: q.Platform(), Dir: new(LazyAccessor[string, *Directory]), Snapshot: new(LazyAccessor[bkcache.ImmutableRef, *Directory])}
	dir.SetPath("/")
	dir.SetSnapshot(snap)
	return dir, nil
}

// Mark every match against the original bytes, including overlapping matches.
func redactWindowsOutput(s string, secrets []string) string {
	if len(secrets) == 0 {
		return s
	}
	marks := make([]int, len(s)+1)
	for _, value := range secrets {
		if value == "" {
			continue
		}
		for offset := 0; offset < len(s); {
			pos := strings.Index(s[offset:], value)
			if pos < 0 {
				break
			}
			pos += offset
			marks[pos]++
			marks[pos+len(value)]--
			offset = pos + 1
		}
	}
	var out strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		if depth == 0 && marks[i] > 0 {
			out.WriteString("***")
		}
		depth += marks[i]
		if depth == 0 {
			out.WriteByte(s[i])
		}
	}
	return out.String()
}
