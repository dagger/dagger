package mac

import (
	"context"
	"os"
	"time"
)

func (p *Provider) Inventory(ctx context.Context, _ *MachineInventoryRequest) (*MachineInventoryResponse, error) {
	inventory, err := p.localAllocations(ctx)
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	result := &MachineInventoryResponse{Warnings: inventory.Warnings}
	for _, row := range inventory.Allocations {
		entry := &MachineInfo{
			Host: host, Name: row.Name, Provider: row.Provider, Mode: row.Mode,
			State: row.State, TraceIds: row.TraceIDs, ActiveOperations: -1,
		}
		if row.ActiveOperations != nil {
			entry.ActiveOperations = int32(*row.ActiveOperations)
		}
		if row.IdleUntil != nil {
			entry.IdleUntil = row.IdleUntil.UTC().Format(time.RFC3339Nano)
		}
		result.Machines = append(result.Machines, entry)
	}
	return result, nil
}

func (p *Provider) StopMachine(ctx context.Context, req *StopMachineRequest) (*StopMachineResponse, error) {
	if err := stopLocalMachine(ctx, req.Name, req.Force); err != nil {
		return nil, macVMError(err)
	}
	return &StopMachineResponse{}, nil
}

func (p *remoteVMHost) Inventory(ctx context.Context, req *MachineInventoryRequest) (*MachineInventoryResponse, error) {
	return NewManagementClient(p.conn).Inventory(macForwardContext(ctx), req)
}

func (p *remoteVMHost) Capacity(ctx context.Context, req *MachineCapacityRequest) (*MachineCapacity, error) {
	return NewManagementClient(p.conn).Capacity(macForwardContext(ctx), req)
}

func (p *remoteVMHost) StopMachine(ctx context.Context, req *StopMachineRequest) (*StopMachineResponse, error) {
	return NewManagementClient(p.conn).StopMachine(macForwardContext(ctx), req)
}
