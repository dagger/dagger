# RFC: Native macOS execution in Dagger

Status: Design proposal for prototyping — December 4, 2026

## 1. Objective

Add native macOS execution to Dagger Core. Support local VMs, managed cloud Macs and customer-owned physical machines through the same API.

Preserve lazy evaluation, immutable objects, incremental execution and unified traces. Keep infrastructure configuration out of application pipelines. Support Xcode, Swift, Electron and tests that require a desktop or physical hardware.

The design introduces two Core types: `Mac` for machine state and `MacTenant` for workspace state. Buildbarn implements native workspace execution. SSH implements system preparation.

Windows can follow the same model. Linux keeps its existing `Container` API and BuildKit execution backend.

This RFC also specifies two infrastructure extensions: a CLI gateway for private client resources and host services for BYOC Engine hosts.

Out of scope: a public VM orchestration API, a common VM image format, and a separate Mac execution module.

## 2. Architecture

### 2.1 Terms

| Term | Definition |
|---|---|
| Machine | A logical Core object that describes an OS, hardware requirements and immutable system state. |
| Tenant | A logical execution workspace on a machine. |
| Provider | An infrastructure component that supplies compatible machines. |
| Lease | A temporary right to use an allocated machine. The lease is not a Core object. |
| Snapshot | A provider-managed representation of system state from which the provider can restore or create a machine. |
| Flavor | A user-defined hardware or environment requirement. |
| Trust domain | A set of workloads whose owners accept the risks of sharing infrastructure. |

A logical machine is not a live host. A lease identifies an actual allocation. The same logical machine can have multiple leases at different times.

### 2.2 Core types

| OS | Machine type | Tenant type | Tenant backend |
|---|---|---|---|
| macOS | `Mac` | `MacTenant` | Buildbarn |
| Windows | `Windows` | `WindowsTenant` | Buildbarn |
| Linux | `Linux` | `Container` | BuildKit |

Only macOS is in scope for the first prototype. The Windows and Linux machine types describe the intended architecture, not existing APIs.

For Linux, a machine supplies a host for containers. It does not replace OCI images or `Container.from()`.

### 2.3 Responsibilities

```mermaid
flowchart TD
    M[Xcode and other modules] --> Q[Core: Mac and MacTenant]
    Q --> E[Engine: DAG, cache and scheduling]
    E --> A[Machine provider interface]
    A --> P[Engine-native providers]
    A --> S[Client session attachable]
    S --> C[CLI or Cloud virtual client]
    C --> G[Local provider, managed allocator or gateway]
    P --> H[Allocated Mac]
    G --> H
    E <-->|SSH system commands| H
    E <-->|REAPI workspace actions and CAS| H
```

| Component | Responsibility |
|---|---|
| Modules | Interpret native project configuration and compose Core objects. |
| Engine | Evaluate the DAG. Resolve state identity. Select providers. Schedule work. Manage caching and traces. |
| Buildbarn | Execute native workspace actions through the Remote Execution API (REAPI). |
| Provider | Resolve environments. Acquire machines. Enforce lease rights. Restore state. Release capacity. |
| Session attachable | Supply provider operations and network access through the attached client. |
| Cloud | Manage fleet capacity, client contexts, authorization and gateway routes. |

Core owns the execution contract. Providers do not evaluate the DAG. Modules do not call providers directly.

## 3. Core API

### 3.1 DagQL schema

The following is the proposed macOS schema. Names and optional arguments are subject to prototype results.

```graphql
extend type Query {
  mac(
    arch: String
    flavor: String
    macOSVersion: String
    xcodeVersion: String
  ): Mac!
}

type Mac {
  withDirectory(path: String!, directory: DirectoryID!): Mac!
  withFile(path: String!, file: FileID!): Mac!
  withSystemExec(
    args: [String!]!
    asRoot: Boolean = false
  ): Mac!

  tenant(exclusive: Boolean = false): MacTenant!
}

type MacTenant {
  withDirectory(path: String!, directory: DirectoryID!): MacTenant!
  withFile(path: String!, file: FileID!): MacTenant!
  withWorkdir(path: String!): MacTenant!
  withEnvVariable(name: String!, value: String!): MacTenant!
  withSecretVariable(name: String!, secret: SecretID!): MacTenant!
  withExec(args: [String!]!, outputPaths: [String!]!): MacTenant!
  directory(path: String!): Directory!
  file(path: String!): File!
  stdout: String!
}
```

`mac()` returns a machine, not a tenant. Neither `mac()` nor `tenant()` acquires a machine at construction time.

Use `Mac.withFile` or `Mac.withDirectory` to put an artifact on the guest filesystem. An absolute path names its exact location on the guest. A relative path starts in the SSH login user's home directory. For example, `mac.withFile("Desktop/hello.txt", hello).desktop()` puts the file on that user's Desktop. System commands, terminals, desktop apps, and tenants derived from the Mac see the files at their guest paths. The guest user's filesystem permissions apply. Use the methods on `MacTenant` for inputs that belong in one tenant's build workspace.

`withSystemExec()` changes system state. `MacTenant.withExec()` changes workspace state. The two operations use different execution backends and have different cache rules.

The workspace API is a sketch. Prototype REAPI input and output semantics before finalizing the tenant methods.

### 3.2 Example

```typescript
const base = dag.mac({
  arch: "arm64",
  macOSVersion: "15.6",
  xcodeVersion: "16.4",
})

const prepared = base.withSystemExec(["brew", "install", "cmake"])

const build = prepared.tenant()
  .withDirectory("src", source)
  .withWorkdir("src")
  .withExec(
    ["cmake", "--build", "build"],
    { outputPaths: ["build"] },
  )

const desktopTest = prepared.tenant({ exclusive: true })
```

The example assumes that the base environment supplies Homebrew and that the source contains a configured CMake build. Version selectors and commands are illustrative.

The two tenants depend on the same prepared machine state. They do not depend on each other's workspace or lease.

### 3.3 Requirements

| Argument | Meaning |
|---|---|
| `macOSVersion` | Required macOS version. |
| `xcodeVersion` | Required preinstalled Xcode version. |
| `arch` | Required CPU architecture. |
| `flavor` | Required hardware or environment specialization. |

`arch` and `flavor` are independent. If the caller supplies both, the provider must satisfy both. If the caller supplies only a flavor, the provider determines a compatible architecture.

A flavor is not a provider name or a hostname. An administrator maps a flavor to infrastructure. For example, `drone-model-5` can select a Mac with a specific test device.

Resolve the actual architecture before any architecture-dependent input or cache lookup. Never relax explicit requirements to obtain capacity.

## 4. Machine state

### 4.1 System commands

`Mac.withSystemExec()` runs a system command through SSH. The command can install software or change OS settings. Root access requires an explicit request and infrastructure authorization.

Each call returns a new immutable `Mac`. It does not mutate its parent. The Engine captures the resulting system state implicitly. There is no public `snapshot()` operation.

On a cache miss, the Engine performs these steps:

1. Resolve the parent machine state and independent command inputs.
2. Acquire an exclusive lease for system preparation.
3. Restore or reconstruct the parent state on the allocated machine.
4. Execute the command through SSH.
5. Stop transient processes and prepare the machine for a consistent snapshot.
6. Capture and publish the new system state, if the provider supports snapshots.
7. Release the lease when the state no longer requires that machine.

If a command or snapshot fails, the Engine does not publish a successful state. The provider must clean or quarantine the machine before reuse.

System preparation uses an exclusive lease regardless of the eventual tenant's isolation mode. After preparation, compatible shared tenants can use machines that contain the new state.

File copies are lazy. Group consecutive copies that use the same path base. A system command separates groups, so it sees exactly the preceding copies. For a recipe that contains only copies, replay them when a lease needs the guest. This requires no VM snapshots. On a pinned base, a native action cache key includes the ordered content digests and path bases. A hit skips upload and guest allocation. A recipe that also contains system commands follows normal snapshot or replay rules. On an SSH pool, apply copies under an exclusive reservation. Restore replaced files and remove added files before the next reservation.

### 4.2 Snapshots and replay

Snapshots are an implementation detail. They are not mandatory provider capabilities.

| Provider capability | Engine behavior |
|---|---|
| Snapshot and restore | Capture each successful system state. Cache its snapshot reference. Restore or clone it when necessary. |
| No snapshot support, but reliable reset and replay | Retain the lease for dependent work or reconstruct the state from the base. Do not claim a persistent machine-state cache hit. |
| Neither reliable restore nor reset | Reject system-state operations that require immutable semantics. Do not silently reuse dirty state. |

The Engine owns the graph of system commands and the state cache. The provider owns snapshot storage, restoration and capacity. Snapshot references are valid only in compatible provider environments.

If a snapshot disappears or becomes incompatible, reconstruct its state. Pin snapshots while the Engine requires them. Release obsolete references through normal cache garbage collection.

A provider snapshot must preserve the persistent OS state that the command changes. Do not assume that it captures running processes, RAM, external devices or remote services. Reject or explicitly exclude changes that cannot satisfy the state contract.

### 4.3 Branches

```mermaid
flowchart LR
    B[Base Mac] --> A[Install tool A]
    B --> C[Install tool B]
    A --> T1[Tenant 1]
    A --> T2[Tenant 2]
    C --> T3[Tenant 3]
```

The two branches must remain independent. Installing tool A must not change the state of the branch that installs tool B.

The Engine can restore separate snapshots, reconstruct each branch, or use leases that already contain the correct state. It must not apply both commands to one shared mutable machine and treat the results as independent.

### 4.4 State identity and cache rules

The Engine must identify the resolved base state and each derived state. Base identity includes the relevant OS build, Xcode build, architecture and environment revision. Include hardware and firmware properties if they affect results.

The system command cache key includes the parent state identity, command, execution options and declared inputs. A mutable package name, URL or external service is not an immutable input. Pin such dependencies or bypass persistent cache reuse when their identity is unknown.

A graph key alone is not proof that two executions produced identical system state. For replay, reuse downstream cache entries only if the Engine can establish equivalent state. Otherwise assign a new state identity or bypass the affected cache entries.

A cache hit must not require a new lease if the Engine can validate the state and return the requested result without one.

Machine preparation must not embed live credentials in reusable snapshots. The prototype must define the permitted secret mechanism and cache scope before it supports secret-dependent system commands.

## 5. Tenant execution

### 5.1 Workspace contract

`MacTenant` owns a managed workspace. Its filesystem inputs and outputs are explicit. Buildbarn executes its commands against this workspace and the required machine state.

Each successful action produces a new logical workspace state. The Engine preserves unchanged inputs and composes the declared outputs into that state. It must define deletion and replacement semantics for output paths. The prototype must verify that the backend supplies sufficient information for this composition.

A tenant must not rely on files outside its managed workspace unless the machine state or action inputs describe them. It must not modify shared system state through a workspace action. Use `Mac.withSystemExec()` for persistent system changes.

Live processes and desktop state are not normal workspace outputs. If a desktop test needs an application to run during the test, start the application and run the test in the same action. Other stateful execution features are outside the initial workspace contract.

### 5.2 Exclusive tenants

| API | Guarantee |
|---|---|
| `mac.tenant()` | May share a machine with compatible tenants in the same trust domain. |
| `mac.tenant(exclusive: true)` | Has one dedicated machine lease. No other Buildbarn tenant can use that machine during the lease. |

A module can expose either a Mac or a Mac tenant as a shell artifact. An artifact address selects the same object as a direct API call, including its session-bound state. Use `dagger mac status` on the provider host to inspect allocations across CLI sessions. When the provider records the owning trace, the status view links a busy machine to its Dagger call through the trace ID.

An exclusive tenant holds its Mac from the first live operation until the owning Dagger session ends. The provider returns the machine to the pool or stops the managed VM during session cleanup.

An exclusive tenant starts from the requested, known machine state. The provider can supply a new VM, restore an existing VM, or reset a physical machine. A provider that cannot establish the requested state must reject the request.

Exclusive occupancy applies to the tenant, not to every tenant derived from the same `Mac`. Two exclusive tenants cannot share the same live machine concurrently.

Use exclusive tenants for desktop access, physical devices, simulator conflicts or other workloads that require sole use of the machine.

Exclusivity does not extend the workspace cache contract. System mutations made outside the managed workspace do not become immutable `Mac` state. If a later action must observe live machine-local state, the Engine must retain the lease and apply an appropriate cache policy. Such affinity semantics require a separate prototype decision.

### 5.3 Security

Exclusive occupancy is not a security guarantee. A physical machine can retain malicious state after an exclusive lease. A VM can expose sensitive host or network services if its configuration permits this access.

Do not share a machine between mutually untrusted workloads. Buildbarn alone does not establish an OS security boundary.

Before claiming secure isolation, validate all of these properties:

- A trusted initial state with no residue from prior workloads.
- No concurrent workloads from another trust domain.
- Isolation from host infrastructure, credentials and other workloads.
- Secure disposal or a verified reset before reassignment.

Cloud policy must enforce the required security level independently of pipeline code. A provider can supply exclusive occupancy without qualifying for secure isolation. Do not add a public secure-isolation option until the provider contract and tests support it.

## 6. Machine acquisition

### 6.1 Lease lifecycle

Acquire capacity rather than provision VMs. A provider can boot a VM, reserve a physical Mac or call an external allocator. A pool can contain one machine.

The Engine selects a compatible provider and requests a lease. The provider controls availability, reservations, reset and capacity release. The Engine controls the lease lifetime and machine-state dependencies.

On evaluation, the Engine performs these steps:

1. Resolve environment identity without a reservation, if possible.
2. Check the applicable caches.
3. Resolve independent inputs before requesting scarce capacity.
4. Acquire capacity only for work that requires a machine.
5. Execute the work and collect outputs.
6. Release the lease when no remaining consumer requires its live state.

Do not acquire capacity for unused branches or valid result cache hits. If a provider cannot resolve identity without an allocation, the Engine must obtain or conservatively bypass that identity-dependent cache entry.

### 6.2 Provider interface

Use an OS-specific acquisition protocol. Share implementation code between operating systems where practical. The following messages and operations describe the Mac contract, not a final protobuf definition.

```text
MacRequirements {
  macos_version?, xcode_version?, arch?, flavor?
  cpu?, memory?, disk?
}
ResolvedEnvironment {
  environment_id, actual_arch, macos_build, xcode_build
  capabilities
}
MachineLease {
  lease_id, machine_identity, environment_id
  connectivity_handle, expiration_or_renewal_policy
}
```

| Operation | Contract |
|---|---|
| `ResolveEnvironment(requirements)` | Return a compatible base identity and capabilities without a lease when possible. |
| `Acquire(environment, mode, state, requestID)` | Allocate a compatible machine for shared use, exclusive tenant use or exclusive system preparation. Restore or reset to the requested state as applicable. |
| `Connect(lease, endpoint)` | Open an authorized stream to a machine endpoint. |
| `Forward(lease, serviceHandle)` | Expose a specific authorized Engine service to the machine. |
| `Renew(lease)` | Extend or confirm a lease if the provider requires renewal. |
| `Release(lease)` | Clean up the allocation and return capacity. |

`Acquire` must support cancellation and idempotent retries. `Release` must be idempotent. A lease must identify the allocation, not only the physical machine.

Providers can add snapshot operations to create, inspect, retain and release references. `Acquire` can accept a snapshot reference as the requested state. The Engine, not the provider, controls replay of system commands.

Use the same contract for Engine-native providers and the Mac session attachable. The attachable supplies allocation and connectivity, not arbitrary commands on the provider host. The Engine runs SSH commands on the allocated guest or physical machine through the authorized connection.

### 6.3 Physical pools

The built-in SSH provider must coordinate allocations across independent Engines, clients and gateways. Use a machine-local atomic lock or a reservation service. Custom allocators can supply their own equivalent mechanism.

The provider must prevent stale lease holders from continuing work after reassignment. An SSH disconnect does not prove that child processes stopped. Retain or fence the reservation until cleanup and health checks succeed.

If the provider cannot establish safe reuse, quarantine the machine. A timeout alone is not a safe reset policy.

A provider must also coordinate shared and exclusive leases. Exclusive acquisition cannot succeed while unrelated tenants still use the machine.

## 7. Providers and configuration

### 7.1 Providers

| Provider | Location of provider code | Purpose |
|---|---|---|
| Cua (Lume on macOS) | Client | Local VM allocation or control of an authorized remote Mac host. |
| SSH pool | Client or trusted Engine infrastructure | Reserve existing physical or virtual machines. |
| Custom allocator | Client or trusted Engine infrastructure | Integrate an existing reservation service. |
| Namespace | Engine | Select and allocate cloud Mac environments. |
| AWS / MacStadium | Engine | Provider-specific Mac allocation. |
| Dagger Cloud | Cloud virtual client or internal adapter | Supply managed capacity to Cloud sessions. |

Cua is the default local VM provider on supported Apple silicon hosts. The prototype must validate their APIs, image selectors, licensing, snapshot support and connectivity. Do not assume that Namespace supports custom snapshots or that Cua exposes every required operation.

A provider maps macOS and Xcode selectors to available images. A provider-specific image override is infrastructure configuration, not a portable application input. Other providers can use their own image formats and catalogs.

### 7.2 Local Mac first use

On a supported Apple silicon host, a Dagger installation is sufficient to request a local Mac. The user can run `dagger -m core api call mac terminal` without provider configuration, a separate runtime installation, or a prepared VM.

Keep the Cua daemon for the prototype. Dagger selects the image, shares compatible VMs between tenants, and caches action results. When an action needs a VM, the CLI downloads and verifies a pinned Cua executable and starts it on a private Unix socket. Cua installs a pinned Lume release and calls Lume to pull the image, clone the base, and start the VM. Lume runs the guest using Apple’s Virtualization.framework. Concurrent callers share initialization. VM setup runs headlessly and reports progress in the Dagger trace. [Lume architecture](https://cua.ai/docs/lume)

The pinned Sequoia image transfers 19.78 GB (18.42 GiB) on first use. Lume verifies individual chunks and can reuse completed chunks across attempts. Cua 0.31.13 disables this cache in its private Lume configuration. The prototype reuses a completed base, but an interrupted first pull can download the entire image again. [Cua configuration](https://github.com/trycua/cua/blob/cua-sdk-v0.31.13/libs/cua/crates/cua-vmm/src/lume/builtin.rs#L609-L645) · [Lume chunk cache](https://github.com/trycua/cua/blob/lume-v0.7.0/libs/lume/src/ContainerRegistry/ImageContainerRegistry.swift#L888-L906)

Before shipping, show the compressed transfer size before the image pull starts. Enable persistent chunk caching in Dagger’s private runtime directory and report progress including bytes already available locally. Interrupt the CLI during a first pull, stop the transfer, and retry from a new CLI process. Verify from the requested chunk digests that the second pull fetches only missing chunks and boots the expected macOS build.

Reconsider direct Lume integration if Cua repeatedly prevents Dagger from controlling local VM behavior through its API or configuration. Dagger could still install Lume automatically. It would then own runtime installation, the image pull and clone sequence, progress reporting, and cleanup after a failed request. Both approaches need the same image bytes on an empty host.

The local provider uses public upstream macOS images. Dagger maintains a small manifest of supported images, immutable registry digests, verified macOS builds, architecture, host compatibility, and any verified Xcode version. An omitted version prefers a supported image in the host’s macOS major version, then another compatible default. A major version such as `15` selects a supported build in that series. A more specific request such as `15.2` must match the requested release. If no image satisfies all requirements, report the available versions before downloading a runtime or booting a VM. Cua currently documents public image tags for macOS 15 and 26. A major tag alone cannot establish a particular guest build. [Cua image catalog](https://cua.ai/docs/cua-sdk/reference/os-image-catalog)

Resolve the base from manifest metadata before the DagQL cache lookup. Include the immutable base digest and guest preparation revision in the environment identity. A cache hit can complete without starting Cua or downloading the image. On a miss, pull the pinned base, prepare the Dagger worker, and reuse the base on subsequent calls. Compatible ordinary tenants share one running VM. Exclusive leases retain their own machine. The SSH pool continues to serve existing Macs independently.

During preparation, give each guest its allocation hostname and the local account `dagger` with home `/Users/dagger`. Rotate the image password and pin SSH keys before the CLI opens a session. Enable Apple Screen Sharing with registered-user authentication. Keep the generated password in the allocation's private directory on the CLI host until the allocation is removed. A registered SSH Mac keeps its operator-selected account.

On macOS, `dagger mac desktop` opens the same loopback service tunnel as the Core API. Screen Sharing receives the username and prompts for the password. For a managed guest or a registration with a saved desktop password, the CLI copies the password to the host clipboard for up to 90 seconds. The password stays out of command arguments, GraphQL results, and traces. The host's Universal Clipboard settings apply.

Stop a Dagger-managed shared guest when its last active operation releases it. By default, the idle grace period is zero. A host user can set `[mac].idleGracePeriod` to keep a guest warm between operations while a participating CLI session is open. Reuse during that interval cancels shutdown. The last participating session to close releases the guest immediately. A request that reaches the host VM limit can reclaim an idle guest before its deadline. An active operation, open terminal, desktop service, or exclusive lease keeps its guest. Retain the cached base image on disk after stopping a guest.

If a CLI process dies during an operation, another participating client detects the abandoned operation and drains the guest after the other users finish. If every participating CLI process dies, the next local allocation recovers the abandoned guest from the provider's ownership records.

On an M3 Max, two headless Sequoia 15.3.1 guests took 26 and 29 seconds from lease request to worker ready. Both used a cached image, four virtual CPUs, and 8 GiB of memory. Reusing a running guest took 0.8 seconds. With zero grace, releasing the guest and deleting its clone took 6.0 seconds. With an eight-second grace period, release returned in 0.2 seconds and the clone was gone after 13.7 seconds. The provider stayed open for both checks.

Use the local provider on a trusted Mac. Cua exposes its control API through a private Unix socket. Its current Lume backend also exposes a host-local HTTP control port without authentication. Other accounts with access to that host must be trusted.

Verify first use with the release CLI on an Apple silicon Mac under a standard user account with Gatekeeper enabled and an empty runtime cache. The shell must open without an administrator password or a security override. Open a guest shell, run two concurrent ordinary tenants on one VM, and repeat after a CLI restart. Check a missing exact version and a remote cache hit with no local VM. Record the fetched image digest, actual guest build, and whether a host window opened.

### 7.3 Client configuration

Optional user `config.toml` entries describe machines available to the client. The client can supply this configuration to trusted Engine provider code as necessary.

```toml
[[machines]]
os = "macos"
arch = "arm64"
provider = "cua"
cpus = 8
memory = "16GiB"

[[machines]]
os = "macos"
arch = "arm64"
provider = "namespace"

[[machines]]
os = "macos"
arch = "arm64"
flavor = "lab-mac-with-usb-device"
provider = "ssh"
endpoints = ["builder@mac1.local", "builder@mac2.local"]

[[machines]]
os = "macos"
flavor = "company-test-rig"
provider = "custom"
endpoint = "https://allocator.example.com"
```

This is illustrative syntax. A single endpoint can describe a pool of one. Administrators bind flavors to providers and set permitted resources.

The Engine must select only providers that satisfy the explicit requirements. Provider precedence, queue policy and fallback among equivalent providers remain open decisions.

Keep credentials out of configuration files and logs. Use scoped credentials, agent delegation or short-lived authorization as applicable. Application modules and guest workloads must not receive cloud provider credentials.

Treat configuration supplied by untrusted repository code as a request, not as infrastructure authorization.

## 8. Buildbarn integration

Buildbarn implements native workspace execution in Core. It has the same architectural role as BuildKit for container execution, but the two backends have different semantics.

The Engine must perform these functions:

- Configure or connect to compatible schedulers, workers and content-addressable storage (CAS).
- Register each worker with the correct machine-state and tenant constraints.
- Translate workspace commands into REAPI actions with explicit inputs and outputs.
- Transfer outputs with the file metadata that native tools require.
- Handle cancellation, timeouts, failure and retries.
- Associate remote execution results and resource measurements with the original DagQL trace.

A worker must not accept an action that requires a different state or tenant. The scheduler must enforce these requirements, not merely prefer a matching worker. For an exclusive tenant, reserve both the machine and the worker access for that tenant.

Buildbarn bootstrap must be idempotent and versioned. Providers can optimize it with preinstalled workers. Correctness must not depend on a provider-specific bootstrap mechanism.

### 8.1 Cache and telemetry

The action identity must include the machine-state identity, workspace input identity, command, environment, output declarations and relevant execution constraints. Do not reuse cache results across environments until the Engine establishes equivalent semantics.

A module function can select one or more Macs in its body. The engine records each selector and the identity of the pinned environment that satisfied it. An enclosing module function inherits these observations, including when a child call hits the cache. Before reusing the module result, the engine asks the current client to resolve each selector from provider metadata. This check must not start a VM or contact an SSH guest. A different identity requires a new result. A change to an unselected machine does not affect the key.

If the client cannot verify a stable base, the module result is private to that execution. The same rule applies to prepared machine states, exclusive leases, secrets, and interactive or uncached work in the prototype. A cached tenant action can still supply the compiled output when the engine must recreate a session-bound file handle. Modules need no special function cache annotation or machine argument.

Hardware-dependent tests and commands that observe mutable external state need a conservative cache policy. Exclusive occupancy alone does not make these commands deterministic.

Record three distinct events: Dagger cache hits, REAPI action-cache hits and actual execution. Measure allocation wait, machine startup, worker setup, data transfer and execution separately.

Historical measurements from cache entries must not count as fresh work. Measure actual CPU and memory use, including subprocesses and simulators. Verify whether the backend can supply cumulative memory measurements. Avoid double counting shared host overhead.

The prototype must validate REAPI output capture, workspace metadata, worker isolation, cancellation and resource attribution on macOS.

## 9. Network access

The Engine needs SSH access to the allocated machine for system commands and worker setup. The worker needs authenticated access to the scheduler, CAS and authorized Dagger services.

A candidate path for local or remote Cua control is:

```text
Engine <-> session <-> CLI <-> SSH jump host <-> guest Mac
```

The CLI can forward the Cua control socket to a remote host. Use separate guest SSH connections and reverse tunnels for authorized Engine services. Prefer direct authenticated data connections when available, particularly for large artifacts.

The default local Cua guest can resolve public DNS names and make outbound HTTPS connections. Its gateway blocks access to private networks. A registered SSH Mac uses its existing network policy. The explicit Lume `gateway` mode is a restricted network for workloads that receive their inputs through Dagger.

Control access does not establish worker data access. NAT does not establish egress isolation. Test both directions through remote hosts and restrictive networks.

Restrict connections to authorized endpoints and services. Do not expose the Engine API, the provider host network or the customer's private network by default.

## 10. Dagger Cloud and client contexts

Cloud supports the same Core API for interactive sessions and unattended Cloud Checks. Managed execution does not require a connected developer CLI.

Cloud supplies a virtual client with normal session attachables. The virtual client can route allocation requests to managed capacity or to an authorized customer gateway. Engine-native providers remain available when infrastructure policy permits them.

A customer can bind a flavor to managed machines, BYOC capacity or a private hardware pool. Pipeline code does not select the allocator.

### 10.1 Gateway

Add a persistent CLI mode:

```shell
dagger gateway --context hardware-lab
```

The gateway connects outbound to Cloud. It supplies the same client attachables as an interactive CLI. It does not run the DAG and is not a remote Engine.

The gateway can expose authorized machine providers, secret stores, Git and registry access, private services, LLM endpoints and filesystem resources. Enable each capability explicitly. Do not expose the CLI host's full environment, SSH agent or network by default.

Use the same `[[machines]]` configuration for an interactive CLI and a gateway. A separate gateway allocation protocol is unnecessary.

The gateway needs a scoped, revocable enrollment credential. It reports its capabilities and health. It reconnects after interruption and supports graceful draining. Multiple equivalent gateways can serve one context. Providers still enforce shared reservations across all gateway and local clients.

### 10.2 Client context

A client context is a persistent, named Cloud resource. It defines the authorized client environment for a session. To the Engine, it is just the attached client.

Cloud owns the following operations:

| Operation | Purpose |
|---|---|
| Create | Define the context and its permitted capabilities. |
| List / get | Inspect configuration, authorization, capability and gateway status. |
| Update | Change authorized mappings and capabilities. |
| Delete / revoke | Block future access and revoke credentials. |
| Register / unregister gateway | Associate or remove a live connection. |

A context exists independently of its live gateway connections. Cloud binds one authorized context to a client when the session starts. For Cloud Checks, trusted organization, repository or check policy selects the context. Interactive and API clients can request a context if authorized.

```yaml
contexts:
  hardware-lab:
    capabilities: [machines]
  corporate:
    capabilities: [secrets, git]
clientBindings:
  - repository: acme/drone-firmware
    check: hardware-test
    context: hardware-lab
  - repository: acme/backend
    check: integration
    context: corporate
```

The selected context supplies the normal attachable operations. A machine flavor selects a compatible machine. A secret name selects a secret. The pipeline does not select a context or gateway.

Do not merge contexts implicitly. Untrusted PR changes must not grant additional capabilities. If a context is unavailable, wait or fail according to trusted policy. Never substitute a more privileged context.

The Engine needs no named-context API, context registry or cross-client access.

### 10.3 Execution flow

```mermaid
sequenceDiagram
    participant C as Cloud virtual client
    participant E as Engine
    participant A as Allocator or gateway
    participant W as Mac worker
    C->>C: Authorize and bind client context
    C->>E: Start session with normal attachables
    E->>E: Resolve state and check cache
    alt Execution necessary
        E->>C: Acquire
        C->>A: Acquire authorized capacity
        A-->>C: Lease and connection
        C-->>E: Lease and connection
        E->>W: Prepare machine or execute action
        W-->>E: Result and measurements
        E->>C: Release
        C->>A: Release
    end
    E-->>C: Check result
```

A gateway can resolve customer secrets on demand without storing them in Cloud configuration. Values still reach authorized execution when necessary. Protect them in transit and prevent logging or unintended persistence.

Measure allocated capacity and actual workload consumption separately. Mac pricing, fleet sizing and allocation minimums are Cloud operational decisions. They do not change the Core API.

## 11. BYOC Engine host services

Some customers require security or observability agents on every Engine host. Introduce generic host services to run approved OCI containers alongside the Engine.

Host services configure the Engine host. They are not tenants, pipeline steps or remote Mac workers. The gateway serves a different purpose: it exposes client resources.

Candidate customer agents include Wiz Runtime Sensor and CrowdStrike Falcon Sensor. Verify their supported installation methods with the customer and vendors. Do not assume that a privileged container is sufficient for every required feature.

### 11.1 Configuration and lifecycle

Configure host services in trusted BYOC cluster settings. Only authorized infrastructure administrators can change this configuration.

```yaml
hostServices:
  - name: security-sensor
    image: registry.customer.example/security/sensor@sha256:<digest>
    privileged: true
    restartPolicy: always
    required: true
    secretRefs:
      ENROLLMENT_TOKEN: security-sensor-token
  - name: telemetry-agent
    image: registry.customer.example/observability/agent@sha256:<digest>
    privileged: false
    restartPolicy: always
    required: false
```

The schema must support explicit capabilities, host mounts, process and network access, resource limits, health checks, registry authentication and secret references. Default to minimum privileges. Permit privileged containers only when authorized. Use approved, digest-pinned images.

The host provisioner or supervisor must:

1. Start the host service supervisor independently of the Engine process.
2. Pull approved images with infrastructure credentials.
3. Start the configured services.
4. Wait for required services to become healthy before admitting work.
5. Monitor services through Engine restarts.
6. Apply the configured drain, repair or recycle policy on failure.
7. Remove credentials and state during teardown according to policy.

A privileged agent can observe or control the host, including Dagger workloads. Do not treat it as isolated from workload secrets. Keep installation and policy outside untrusted pipeline control.

Use supported container installation where possible. If a required agent cannot use it, a different host installation mechanism may be necessary.

### 11.2 Resource use

Measure host service overhead separately from Engine and pipeline resource use. Reserve enough resources for mandatory agents. Treat customer-installed services as infrastructure overhead in the proposed commercial model. Confirm the metering policy before release.

Kernel-side security work can appear in workload resource measurements. Validate this effect instead of assuming all overhead appears in agent cgroups.

Benchmark representative CI jobs with no agents, each agent alone and both agents together. Measure CPU, memory, disk I/O, duration and throughput. Verify supported deployment and agent health before making performance commitments.

## 12. Xcode and Native-First Composition

The Xcode module consumes Core machine and tenant APIs directly. A separate public Mac module is not necessary.

Native-First Composition uses the native toolchain configuration as the source of truth. Xcode projects, workspaces, schemes and test plans define the build and test structure. Do not maintain a duplicate pipeline description.

The module must expose lazy build artifacts and checks. Separate test compilation from execution. Use native Xcode operations to enumerate tests and run selected batches. Validate compiled test artifact portability, simulator behavior and test result attribution.

Use a native configuration extension only for requirements that Xcode cannot express. Examples include exclusive machine access and a hardware flavor. Validate the extension point before standardizing its syntax.

DAG links let modules consume artifacts from other modules. Explicit contextual arguments carry the effective target platform where necessary. The module maps native configuration to Core requirements. The provider does not interpret Xcode configuration or DAG links.

Granular Swift Build integration is a later optimization. It is not a requirement for the initial Xcode module.

## 13. Prototype plan

Start with a known Mac and a small set of native commands. Prove the state and lease contracts before expanding the provider catalog.

| Stage | Deliverable | Acceptance test |
|---|---|---|
| 1. Workspace execution | Buildbarn worker and `MacTenant` | Execute a native command. Capture outputs and metadata. Compose two actions. Verify independent branches, cancellation and traces. |
| 2. Allocation | Mac provider and SSH pool | Two independent Engines cannot reserve the same exclusive capacity. Cancelled or disconnected clients cannot leave unsafe reusable machines. |
| 3. System state | `Mac.withSystemExec()` and Cua | Prepare a Mac, branch into two states, restore each state, and verify cache reuse. Repeat with reset and replay on a provider without snapshots. |
| 4. Tenant modes | Shared and exclusive execution | Two compatible tenants can share. An exclusive tenant starts at the requested state and admits no second tenant. Verify clean release. |
| 5. Network and managed provider | Mac attachable and Namespace candidate | Run through a remote CLI host. Validate worker data access, scoped credentials, and cloud environment selectors. |
| 6. Xcode | Native Xcode module | Compile once and execute selected test batches. Report individual test results. Run the same project on compatible local and managed Macs. |
| 7. Cloud | Managed allocator, virtual client, gateway and contexts | Run an unattended Check against a private hardware flavor. Retrieve an authorized private secret. Deny unauthorized access and release capacity after failure. |
| Parallel: BYOC | Host service supervisor | Start customer-approved agents on AWS Engine hosts. Preserve required services through Engine restarts. Measure workload overhead. |

Stages describe dependencies, not delivery dates. System snapshot and replay semantics belong in the core prototype. Advanced image preparation, additional providers and secure-isolation certification can follow.

## 14. Open decisions and verification

The machine and tenant split, implicit system snapshots, tenant exclusivity and lease abstraction are design decisions. The following items require prototype results before the team finalizes the implementation.

| Area | Decision or test |
|---|---|
| System state | Define snapshot consistency, persistent state boundaries, replay identity and cache scope for non-deterministic commands. |
| Tenant workspace | Finalize output path, deletion, metadata and action composition semantics. Decide whether to support live-state affinity across actions. |
| Leases | Specify fencing, renewal, cleanup, provider selection and shared/exclusive scheduling. |
| Security | Validate actual macOS isolation controls. Define a provider qualification policy for mutually untrusted workloads. |
| Provider support | Audit Cua/Lume APIs and licensing. Test snapshot and clone performance. Confirm Namespace selectors. Verify static machine reset support. |
| Buildbarn | Verify native worker and runner support, scheduler constraints, file metadata, cancellation and resource measurements. |
| Network | Prove local, remote-host and Cloud connections under failure and restrictive network policies. |
| Cloud | Specify context authorization, equivalent gateway failover, capability scopes and active-session revocation. |
| BYOC | Confirm supported vendor deployment, host privileges, readiness policy, upgrade ownership and metering. |
| Xcode | Confirm test compilation portability, native enumeration, simulator isolation and extension points. |

This RFC specifies intended behavior, not an implementation report. The named third-party products and API examples require verification. No integration test, benchmark, security audit or license audit forms part of this document.
