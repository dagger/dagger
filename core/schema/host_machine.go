package schema

import (
	"context"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

const hostMachineSnapshot = "Reads live machine state from the current client's host."

func installHostMachineSchema(srv *dagql.Server) {
	view := AfterVersion(macAPIViewVersion)
	srv.InstallObject(dagql.NewClass[*core.HostMachine](srv).View(view))
	srv.InstallObject(dagql.NewClass[*core.HostMachineCapacity](srv).View(view))
	srv.InstallObject(dagql.NewClass[*core.HostMachineInventory](srv).View(view))

	dagql.Fields[*core.Host]{
		dagql.Func("machineInventory", func(ctx context.Context, host *core.Host, _ struct{}) (*core.HostMachineInventory, error) {
			return host.MachineInventory(ctx)
		}).View(view).WithInput(dagql.PerCallInput).NotReplayable(hostMachineSnapshot).
			Doc("List machine reservations on the current client's host and report any inventory warnings."),
		dagql.Func("machine", func(ctx context.Context, host *core.Host, args struct{ Name string }) (*core.HostMachine, error) {
			return host.Machine(ctx, args.Name)
		}).View(view).WithInput(dagql.PerCallInput).NotReplayable(hostMachineSnapshot).
			Doc("Inspect a machine reservation on the current client's host.").
			Args(dagql.Arg("name").Doc("Exact name as reported by the machine inventory.")),
		dagql.Func("machineCapacity", func(ctx context.Context, host *core.Host, _ struct{}) (*core.HostMachineCapacity, error) {
			return host.MachineCapacity(ctx)
		}).View(view).WithInput(dagql.PerCallInput).NotReplayable(hostMachineSnapshot).
			Doc("Read machine capacity from the current client's host."),
		dagql.Func("stopMachine", func(ctx context.Context, host *core.Host, args struct {
			Name  string
			Force bool `default:"false"`
		}) (dagql.Nullable[core.Void], error) {
			return dagql.Null[core.Void](), host.StopMachine(ctx, args.Name, args.Force)
		}).View(view).DoNotCache("Stops a machine on the current client's host.").Reevaluate().
			NotReplayable("Stops a machine on the current client's host.").
			Doc("Stop a machine reservation on the current client's host.").
			Args(
				dagql.Arg("name").Doc("Exact name as reported by the machine inventory."),
				dagql.Arg("force").Doc("Permit stopping a machine with active operations."),
			),
	}.Install(srv)
	dagql.Fields[*core.HostMachine]{}.Install(srv)
	dagql.Fields[*core.HostMachineCapacity]{}.Install(srv)
	dagql.Fields[*core.HostMachineInventory]{}.Install(srv)
}
