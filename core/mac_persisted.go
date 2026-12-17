package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
)

func attachMacInput[T interface {
	dagql.Typed
	comparable
}](input *dagql.ObjectResult[T], deps *[]dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) error {
	var zero T
	if input.Self() == zero {
		return nil
	}
	result, err := attach(*input)
	if err != nil {
		return err
	}
	typed, ok := result.(dagql.ObjectResult[T])
	if !ok {
		return fmt.Errorf("attach Mac input: unexpected result %T", result)
	}
	*input = typed
	*deps = append(*deps, result)
	return nil
}

var _ dagql.HasDependencyResults = (*Mac)(nil)

func (m *Mac) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var deps []dagql.AnyResult
	if err := attachMacInput(&m.Provider, &deps, attach); err != nil {
		return nil, err
	}
	m.SystemCopies = slices.Clone(m.SystemCopies)
	for i := range m.SystemCopies {
		if err := attachMacInput(&m.SystemCopies[i].Overlay, &deps, attach); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

type persistedMac struct {
	Provider     uint64 `json:",omitempty"`
	Requirements mac.Requirements
	System       []*mac.Command
	SystemCopies []persistedMacSystemCopy `json:",omitempty"`
}

type persistedMacSystemCopy struct {
	AfterCommands int
	Home          bool
	Overlay       uint64
}

func (p *persistedMac) visit(w *persistedRefWalker) error {
	if err := w.child("Provider", &p.Provider); err != nil {
		return err
	}
	for i := range p.SystemCopies {
		if err := w.at("SystemCopies").index(i).child("Overlay", &p.SystemCopies[i].Overlay); err != nil {
			return err
		}
	}
	return nil
}

var persistedMacVisitor = persistedStructVisitor("", (*persistedMac).visit)

func (m *Mac) persisted(enc *dagql.PersistEncodeContext) (persistedMac, error) {
	p := persistedMac{Requirements: m.Requirements, System: m.System}
	if m.Provider.Self() != nil {
		id, err := encodePersistedObjectRef(enc, m.Provider, "Mac provider")
		if err != nil {
			return persistedMac{}, err
		}
		p.Provider = id
	}
	for _, group := range m.SystemCopies {
		overlay, err := encodePersistedObjectRef(enc, group.Overlay, "Mac filesystem copy overlay")
		if err != nil {
			return persistedMac{}, err
		}
		p.SystemCopies = append(p.SystemCopies, persistedMacSystemCopy{AfterCommands: group.AfterCommands, Home: group.Home, Overlay: overlay})
	}
	return p, nil
}

func (m *Mac) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	p, err := m.persisted(enc)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(p)
}

func (*Mac) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	var p persistedMac
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	m, err := p.decode(ctx, dec)
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (p *persistedMac) decode(ctx context.Context, dec *dagql.PersistDecodeContext) (*Mac, error) {
	m := &Mac{Requirements: p.Requirements, System: p.System}
	if p.Provider != 0 {
		provider, err := loadPersistedObjectResultByResultID[*MacProvider](ctx, dec, p.Provider, "Mac provider")
		if err != nil {
			return nil, err
		}
		m.Provider = provider
	}
	for _, group := range p.SystemCopies {
		overlay, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, group.Overlay, "Mac filesystem copy overlay")
		if err != nil {
			return nil, err
		}
		m.SystemCopies = append(m.SystemCopies, MacSystemCopy{AfterCommands: group.AfterCommands, Home: group.Home, Overlay: overlay})
	}
	return m, nil
}

var _ dagql.HasDependencyResults = (*MacTenant)(nil)

func (t *MacTenant) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var deps []dagql.AnyResult
	if err := attachMacInput(&t.Machine, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&t.Workspace, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&t.LastAction, &deps, attach); err != nil {
		return nil, err
	}
	t.Secrets = maps.Clone(t.Secrets)
	for _, name := range slices.Sorted(maps.Keys(t.Secrets)) {
		secret := t.Secrets[name]
		if err := attachMacInput(&secret, &deps, attach); err != nil {
			return nil, err
		}
		t.Secrets[name] = secret
	}
	return deps, nil
}

type persistedMacTenant struct {
	Services         []persistedServiceBinding          `json:",omitempty"`
	ServiceEndpoints map[string]macexec.ServiceEndpoint `json:",omitempty"`
	Machine          uint64
	Workspace        uint64
	Last             uint64
	Exclusive        bool
	Affinity         string `json:",omitempty"`
	Workdir          string
	Env              map[string]string
	Secrets          map[string]uint64
	Root             string `json:",omitempty"`
	SystemState      uint64 `json:",omitempty"`
}

var persistedMacTenantVisitor = persistedStructVisitor("", func(p *persistedMacTenant, w *persistedRefWalker) error {
	if err := w.child("Machine", &p.Machine); err != nil {
		return err
	}
	if err := w.child("Workspace", &p.Workspace); err != nil {
		return err
	}
	if err := w.child("Last", &p.Last); err != nil {
		return err
	}
	if err := w.child("SystemState", &p.SystemState); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(p.Secrets)) {
		id := p.Secrets[name]
		if err := w.at("Secrets").child(name, &id); err != nil {
			return err
		}
		p.Secrets[name] = id
	}
	return w.services("Services", p.Services)
})

func (t *MacTenant) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload, err := t.persisted(enc)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (t *MacTenant) persisted(enc *dagql.PersistEncodeContext) (persistedMacTenant, error) {
	payload := persistedMacTenant{Exclusive: t.Exclusive, Affinity: t.Affinity, Workdir: t.Workdir, Env: t.Env, Secrets: make(map[string]uint64, len(t.Secrets))}
	var err error
	payload.Machine, err = encodePersistedObjectRef(enc, t.Machine, "Mac tenant VM")
	if err != nil {
		return persistedMacTenant{}, err
	}
	payload.Workspace, err = encodePersistedObjectRef(enc, t.Workspace, "Mac tenant workspace")
	if err != nil {
		return persistedMacTenant{}, err
	}
	if t.LastAction.Self() != nil {
		payload.Last, err = encodePersistedObjectRef(enc, t.LastAction, "Mac tenant last action")
		if err != nil {
			return persistedMacTenant{}, err
		}
	}
	for name, secret := range t.Secrets {
		payload.Secrets[name], err = encodePersistedObjectRef(enc, secret, "Mac tenant secret")
		if err != nil {
			return persistedMacTenant{}, err
		}
	}
	return payload, nil
}

func (*MacTenant) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	var p persistedMacTenant
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	return p.decode(ctx, dec)
}

func (p *persistedMacTenant) decode(ctx context.Context, dec *dagql.PersistDecodeContext) (*MacTenant, error) {
	t := &MacTenant{Exclusive: p.Exclusive, Affinity: p.Affinity, Workdir: p.Workdir, Env: p.Env, Secrets: make(map[string]dagql.ObjectResult[*Secret], len(p.Secrets))}
	var err error
	t.Machine, err = loadPersistedObjectResultByResultID[*Mac](ctx, dec, p.Machine, "Mac tenant VM")
	if err != nil {
		return nil, err
	}
	t.Workspace, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.Workspace, "Mac tenant workspace")
	if err != nil {
		return nil, err
	}
	t.LastAction, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.Last, "Mac tenant last action")
	if err != nil {
		return nil, err
	}
	for name, id := range p.Secrets {
		t.Secrets[name], err = loadPersistedObjectResultByResultID[*Secret](ctx, dec, id, "Mac tenant secret")
		if err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (c *MacContainer) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	t := &MacTenant{Machine: c.Machine, Workspace: c.Workspace, LastAction: c.LastAction, Workdir: c.Workdir, Env: c.Env, Secrets: c.Secrets}
	payload, err := t.persisted(enc)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	payload.Services, err = encodePersistedServiceBindings(enc, "Mac container", c.Services)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	payload.Root = c.Root
	payload.ServiceEndpoints = c.ServiceEndpoints
	if c.SystemState.Self() != nil {
		payload.SystemState, err = encodePersistedObjectRef(enc, c.SystemState, "Mac container system state")
		if err != nil {
			return dagql.PersistedObjectEncoding{}, err
		}
	}
	return encodePersistedObjectPayload(payload)
}

func (*MacContainer) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	var p persistedMacTenant
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if !mac.ValidContainerRoot(p.Root) {
		return nil, fmt.Errorf("invalid persisted Mac container workspace root")
	}
	t, err := p.decode(ctx, dec)
	if err != nil {
		return nil, err
	}
	state, err := loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.SystemState, "Mac container system state")
	if err != nil {
		return nil, err
	}
	bindings, err := decodePersistedServiceBindings(ctx, dec, "Mac container", p.Services)
	if err != nil {
		return nil, err
	}
	return &MacContainer{Services: bindings, ServiceEndpoints: p.ServiceEndpoints,
		Machine: t.Machine, Workspace: t.Workspace, LastAction: t.LastAction, SystemState: state,
		Workdir: t.Workdir, Root: p.Root, Env: t.Env, Secrets: t.Secrets,
	}, nil
}

func (lazy *MacWorkspaceLazy) AttachDependencies(_ context.Context, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var deps []dagql.AnyResult
	if err := attachMacInput(&lazy.Parent, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&lazy.Output, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&lazy.Machine, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&lazy.SystemState, &deps, attach); err != nil {
		return nil, err
	}
	if err := attachMacInput(&lazy.PreviousAction, &deps, attach); err != nil {
		return nil, err
	}
	lazy.Services = slices.Clone(lazy.Services)
	for i := range lazy.Services {
		if err := attachMacInput(&lazy.Services[i].Service, &deps, attach); err != nil {
			return nil, err
		}
	}
	for i := range lazy.Secrets {
		if err := attachMacInput(&lazy.Secrets[i], &deps, attach); err != nil {
			return nil, err
		}
	}
	return deps, nil
}

const persistedDirectoryLazyKindMacWorkspace = "mac.workspace"

type persistedMacWorkspaceLazy struct {
	Services       []persistedServiceBinding `json:",omitempty"`
	Parent         uint64
	Output         uint64
	Machine        uint64
	Spec           MacWorkspaceSpec
	Secrets        []uint64
	SystemState    uint64 `json:",omitempty"`
	PreviousAction uint64 `json:",omitempty"`
	ProjectionPath string `json:",omitempty"`
	ProjectFile    bool   `json:",omitempty"`
}

var persistedMacWorkspaceVisitor = persistedLazyStructVisitor(func(p *persistedMacWorkspaceLazy, w *persistedRefWalker) error {
	if err := w.child("Parent", &p.Parent); err != nil {
		return err
	}
	if err := w.child("Output", &p.Output); err != nil {
		return err
	}
	if err := w.child("Machine", &p.Machine); err != nil {
		return err
	}
	if err := w.child("SystemState", &p.SystemState); err != nil {
		return err
	}
	if err := w.child("PreviousAction", &p.PreviousAction); err != nil {
		return err
	}
	if err := w.services("Services", p.Services); err != nil {
		return err
	}
	return w.children("Secrets", p.Secrets)
})

func (lazy *MacWorkspaceLazy) EncodePersisted(_ context.Context, enc *dagql.PersistEncodeContext) (json.RawMessage, error) {
	p := persistedMacWorkspaceLazy{Spec: lazy.Spec, ProjectionPath: lazy.ProjectionPath, ProjectFile: lazy.ProjectFile}
	var err error
	p.Services, err = encodePersistedServiceBindings(enc, "Mac workspace", lazy.Services)
	if err != nil {
		return nil, err
	}
	p.Parent, err = encodePersistedObjectRef(enc, lazy.Parent, "Mac workspace parent")
	if err != nil {
		return nil, err
	}
	if lazy.Output.Self() != nil {
		p.Output, err = encodePersistedObjectRef(enc, lazy.Output, "Mac workspace output")
		if err != nil {
			return nil, err
		}
	}
	if lazy.Machine.Self() != nil {
		p.Machine, err = encodePersistedObjectRef(enc, lazy.Machine, "Mac workspace VM")
		if err != nil {
			return nil, err
		}
	}
	if lazy.SystemState.Self() != nil {
		p.SystemState, err = encodePersistedObjectRef(enc, lazy.SystemState, "Mac workspace system state")
		if err != nil {
			return nil, err
		}
	}
	if lazy.PreviousAction.Self() != nil {
		p.PreviousAction, err = encodePersistedObjectRef(enc, lazy.PreviousAction, "Mac workspace previous action")
		if err != nil {
			return nil, err
		}
	}
	for _, secret := range lazy.Secrets {
		id, err := encodePersistedObjectRef(enc, secret, "Mac workspace secret")
		if err != nil {
			return nil, err
		}
		p.Secrets = append(p.Secrets, id)
	}
	return json.Marshal(p)
}

func decodeMacWorkspaceLazy(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (*MacWorkspaceLazy, error) {
	var p persistedMacWorkspaceLazy
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	lazy := &MacWorkspaceLazy{LazyState: NewLazyState(), Spec: p.Spec, ProjectionPath: p.ProjectionPath, ProjectFile: p.ProjectFile}
	var err error
	lazy.Services, err = decodePersistedServiceBindings(ctx, dec, "Mac workspace", p.Services)
	if err != nil {
		return nil, err
	}
	lazy.Parent, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.Parent, "Mac workspace parent")
	if err != nil {
		return nil, err
	}
	lazy.Output, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.Output, "Mac workspace output")
	if err != nil {
		return nil, err
	}
	lazy.Machine, err = loadPersistedObjectResultByResultID[*Mac](ctx, dec, p.Machine, "Mac workspace VM")
	if err != nil {
		return nil, err
	}
	lazy.SystemState, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.SystemState, "Mac workspace system state")
	if err != nil {
		return nil, err
	}
	lazy.PreviousAction, err = loadPersistedObjectResultByResultID[*Directory](ctx, dec, p.PreviousAction, "Mac workspace previous action")
	if err != nil {
		return nil, err
	}
	for _, id := range p.Secrets {
		secret, err := loadPersistedObjectResultByResultID[*Secret](ctx, dec, id, "Mac workspace secret")
		if err != nil {
			return nil, err
		}
		lazy.Secrets = append(lazy.Secrets, secret)
	}
	return lazy, nil
}
