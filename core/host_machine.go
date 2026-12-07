package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type HostMachine struct {
	Host             string                       `field:"true" doc:"Host that supplies this machine."`
	Provider         string                       `field:"true" doc:"Machine provider."`
	Name             string                       `field:"true" doc:"Machine name on the provider."`
	Mode             string                       `field:"true" doc:"Reservation mode."`
	State            string                       `field:"true" doc:"State of the reservation record."`
	ActiveOperations dagql.Nullable[dagql.Int]    `field:"true" doc:"Number of active operations, if known." doNotCache:"Reads the current snapshot."`
	IdleUntil        dagql.Nullable[dagql.String] `field:"true" doc:"Idle grace deadline in RFC 3339 format, if known." doNotCache:"Reads the current snapshot."`
	TraceIDs         []string                     `field:"true" name:"traceIDs" doc:"Trace IDs of the recorded operations." doNotCache:"Reads the current snapshot."`

	owner hostMachineSnapshotOwner
}

func (*HostMachine) Type() *ast.Type { return &ast.Type{NamedType: "HostMachine", NonNull: true} }
func (*HostMachine) TypeDescription() string {
	return "A machine reservation on the current client's host."
}

func (m *HostMachine) ValidateObjectAccess(ctx context.Context) error {
	return m.owner.validate(ctx)
}

type HostMachineInventory struct {
	Machines []*HostMachine `field:"true" doc:"Machine reservations in this snapshot."`
	Warnings []string       `field:"true" doc:"Problems that limited this snapshot." doNotCache:"Reads the current snapshot."`

	owner hostMachineSnapshotOwner
}

func (*HostMachineInventory) Type() *ast.Type {
	return &ast.Type{NamedType: "HostMachineInventory", NonNull: true}
}
func (*HostMachineInventory) TypeDescription() string {
	return "A snapshot of machine reservations on the current client's host."
}

func (i *HostMachineInventory) ValidateObjectAccess(ctx context.Context) error {
	return i.owner.validate(ctx)
}

type HostMachineCapacity struct {
	Host            string                    `field:"true" doc:"Host that supplies these machines."`
	Limit           dagql.Nullable[dagql.Int] `field:"true" doc:"Configured limit on running machines, if known." doNotCache:"Reads the current snapshot."`
	ObservedRunning dagql.Nullable[dagql.Int] `field:"true" doc:"Observed number of running machines, if known. More machines can be running." doNotCache:"Reads the current snapshot."`
	Waiting         dagql.Nullable[dagql.Int] `field:"true" doc:"Number of requests waiting for capacity, if known." doNotCache:"Reads the current snapshot."`
	Warnings        []string                  `field:"true" doc:"Problems that limited this snapshot." doNotCache:"Reads the current snapshot."`

	owner hostMachineSnapshotOwner
}

func (*HostMachineCapacity) Type() *ast.Type {
	return &ast.Type{NamedType: "HostMachineCapacity", NonNull: true}
}
func (*HostMachineCapacity) TypeDescription() string {
	return "A snapshot of machine capacity on the current client's host."
}

func (c *HostMachineCapacity) ValidateObjectAccess(ctx context.Context) error {
	return c.owner.validate(ctx)
}

type hostMachineSnapshotOwner struct {
	clientID  string
	sessionID string
}

func (owner hostMachineSnapshotOwner) validate(ctx context.Context) error {
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok || !scope.Lease().Held() || scope.ClientID() != owner.clientID || scope.SessionID() != owner.sessionID {
		return status.Error(codes.PermissionDenied, "access to the machine snapshot requires the client that read it")
	}
	return nil
}

func (*Host) MachineInventory(ctx context.Context) (*HostMachineInventory, error) {
	client, owner, err := hostMachineManagementClient(ctx)
	if err != nil {
		return nil, err
	}
	inventory, err := client.Inventory(ctx, &mac.MachineInventoryRequest{})
	if err != nil {
		return nil, hostMachineManagementError(err)
	}
	machines := make([]*HostMachine, 0, len(inventory.Machines))
	for _, info := range inventory.Machines {
		machine := &HostMachine{
			Host:             info.Host,
			Provider:         info.Provider,
			Name:             info.Name,
			Mode:             info.Mode,
			State:            info.State,
			ActiveOperations: hostMachineCount(info.ActiveOperations),
			TraceIDs:         info.TraceIds,
			owner:            owner,
		}
		if info.IdleUntil != "" {
			machine.IdleUntil = dagql.NonNull(dagql.String(info.IdleUntil))
		}
		machines = append(machines, machine)
	}
	return &HostMachineInventory{Machines: machines, Warnings: inventory.Warnings, owner: owner}, nil
}

func (h *Host) Machine(ctx context.Context, name string) (*HostMachine, error) {
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "machine name is required")
	}
	inventory, err := h.MachineInventory(ctx)
	if err != nil {
		return nil, err
	}
	var match *HostMachine
	for _, machine := range inventory.Machines {
		if machine.Name != name {
			continue
		}
		if match != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "machine name %q matches multiple reservations", name)
		}
		match = machine
	}
	if match == nil {
		return nil, status.Errorf(codes.NotFound, "machine %q was not found on the current client's host", name)
	}
	return match, nil
}

func (*Host) MachineCapacity(ctx context.Context) (*HostMachineCapacity, error) {
	client, owner, err := hostMachineManagementClient(ctx)
	if err != nil {
		return nil, err
	}
	capacity, err := client.Capacity(ctx, &mac.MachineCapacityRequest{})
	if err != nil {
		return nil, hostMachineManagementError(err)
	}
	return &HostMachineCapacity{
		Host:            capacity.Host,
		Limit:           hostMachineCount(capacity.Limit),
		ObservedRunning: hostMachineCount(capacity.ObservedRunning),
		Waiting:         hostMachineCount(capacity.Waiting),
		Warnings:        capacity.Warnings,
		owner:           owner,
	}, nil
}

func (*Host) StopMachine(ctx context.Context, name string, force bool) error {
	if name == "" {
		return status.Error(codes.InvalidArgument, "machine name is required")
	}
	client, _, err := hostMachineManagementClient(ctx)
	if err != nil {
		return err
	}
	_, err = client.StopMachine(ctx, &mac.StopMachineRequest{Name: name, Force: force})
	return hostMachineManagementError(err)
}

func hostMachineCount(count int32) dagql.Nullable[dagql.Int] {
	if count < 0 {
		return dagql.Null[dagql.Int]()
	}
	return dagql.NonNull(dagql.Int(count))
}

func hostMachineManagementClient(ctx context.Context) (mac.ManagementClient, hostMachineSnapshotOwner, error) {
	scope, ok := engine.ClientScopeFromContext(ctx)
	var owner hostMachineSnapshotOwner
	if !ok {
		return nil, owner, status.Error(codes.PermissionDenied, "machine management requires a current client scope")
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, owner, err
	}
	conn, available, err := query.SpecificClientAttachableConn(ctx, scope.ClientID(), SpecificClientAttachableConnOpts{CurrentClientOnly: true})
	if err != nil {
		return nil, owner, err
	}
	if !available || conn == nil {
		return nil, owner, status.Error(codes.Unavailable, "machine management requires an attached client")
	}
	owner = hostMachineSnapshotOwner{clientID: scope.ClientID(), sessionID: scope.SessionID()}
	return mac.NewManagementClient(conn), owner, nil
}

func hostMachineManagementError(err error) error {
	if status.Code(err) == codes.Unimplemented {
		return fmt.Errorf("the current client must support machine management: %w", err)
	}
	return err
}
