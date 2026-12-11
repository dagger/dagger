package mac

const (
	// LeaseHeader selects a lease on the Mac Connect stream.
	LeaseHeader = "dagger-mac-lease"
	// DesktopStreamHeader negotiates VNC bytes over Connect instead of a TCP port.
	DesktopStreamHeader = "dagger-mac-desktop-stream"
	// SafeReuseHeader indicates that the engine signals a clean completion
	// by closing the send side only after a verified shared action.
	SafeReuseHeader = "dagger-mac-safe-reuse"
	// SharedLeaseHeader identifies an allocation that uses that protocol.
	SharedLeaseHeader = "dagger-mac-shared-lease"
	// MacVMHeader and MacVMDispatchHeader describe the VM assigned to the lease.
	// The provider sends a VM name and either "new" or "reused" when known.
	MacVMHeader         = "dagger-mac-vm"
	MacVMDispatchHeader = "dagger-mac-vm-dispatch"
	// SharedContainerHeader negotiates a shared VM with a separate user
	// and workspace for each public container command. The engine sends the
	// workspace root and the provider acknowledges it with "1".
	SharedContainerHeader = "dagger-mac-shared-container"
	// SharedWorkerSlotHeader requests VM-local worker reuse. The provider
	// replies with the decimal runner slot reserved for this command.
	SharedWorkerSlotHeader   = "dagger-mac-worker-slot"
	SharedWorkerSlotProperty = "dagger.mac.slot"
	SharedWorkerLeaseEnv     = "_DAGGER_MAC_RUNNER_LEASE"
	// SharedWorkerSlotsHeader gives the total number of slots on that VM.
	SharedWorkerSlotsHeader = "dagger-mac-worker-slots"
	// HostBlobsHeader negotiates copies of Engine-verified inputs between a
	// private Mac host cache and this lease's VM cache.
	HostBlobsHeader = "dagger-mac-host-blobs"
	// HostBlobHeader selects a seed or retain operation on Connect.
	HostBlobHeader = "dagger-mac-host-blob"
	// HostBlobDigestHeader is the lowercase SHA-256 digest of the blob.
	HostBlobDigestHeader = "dagger-mac-host-blob-digest"
	// HostBlobSizeHeader is the exact decimal byte count of the blob.
	HostBlobSizeHeader = "dagger-mac-host-blob-size"
	// NestedMacAncestorHeader marks an action started through a running Mac action's nested client.
	NestedMacAncestorHeader = "dagger-mac-nested-ancestor"
	// CaptureMachineHeader confirms the provider requires an explicit capture commit.
	CaptureMachineHeader = "dagger-mac-capture-machine"
	// RootLeaseHeader confirms that the allocated VM allows noninteractive sudo.
	RootLeaseHeader = "dagger-mac-root"
	// PrivateMachineHeader confirms that the action owns a disposable VM.
	PrivateMachineHeader = "dagger-mac-private-machine"
	// DebugWorkspaceHeader requests a held terminal for this workspace, then
	// acknowledges the workspace root if the provider can offer it.
	DebugWorkspaceHeader = "dagger-mac-debug-workspace"
	// DebugLeaseHeader selects the live failed lease on the terminal RPC.
	DebugLeaseHeader = "dagger-mac-debug-lease"
	// LiveOutputHeader confirms that a per-lease worker can stream command logs.
	LiveOutputHeader = "dagger-mac-live-output"
	// LiveCPUHeader confirms that the provider can stream per-command CPU samples.
	LiveCPUHeader = "dagger-mac-live-cpu"
	// OutputChannelHeader selects stdout, stderr or cpu on a lease Connect stream.
	OutputChannelHeader = "dagger-mac-output-channel"
	// ServiceBindingHeader confirms service binding support. For a terminal, the
	// subsequent ready message reports when its listeners are ready.
	ServiceBindingHeader = "dagger-mac-service-bindings"
	// ServiceBindingNamesHeader confirms support for several names per endpoint.
	ServiceBindingNamesHeader = "dagger-mac-service-binding-names"
	// ServiceLeaseHeader selects the private lease for a service stream.
	ServiceLeaseHeader = "dagger-mac-service-lease"
	// ServiceConnectionHeader selects one pending TCP connection from that lease.
	ServiceConnectionHeader = "dagger-mac-service-connection"
	// NestedSessionRoute is a relay destination reserved for the action's Engine API.
	NestedSessionRoute = "dagger:nested-session"
	// NestedSessionLeaseHeader identifies an interactive nested session's private lease.
	NestedSessionLeaseHeader = "dagger-mac-nested-lease"
	// NestedSessionPortHeader contains that lease's VM loopback port.
	NestedSessionPortHeader = "dagger-mac-nested-port"
	// TerminalProgressHeader acknowledges progress support requested in TerminalStart.
	TerminalProgressHeader = "dagger-mac-terminal-progress"
)
