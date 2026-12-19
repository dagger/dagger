# RFC: Native macOS execution in Dagger

Status: Design proposal for prototyping — December 4, 2026

## 1. Objective

Add native macOS execution to Dagger Core. Use the same API on a local VM host, a remote VM host or a managed allocator.

Preserve lazy evaluation, immutable objects, incremental execution and unified traces. Keep infrastructure configuration out of application pipelines. Support Xcode, Swift, Electron and tests that require a desktop or physical hardware.

The public Core type is `MacContainer`. A value describes persistent VM disk state and a managed container directory. Buildbarn runs commands on the VM. The provider owns the VM and its snapshots.

Windows can follow the same model. Linux keeps its existing `Container` API and BuildKit execution backend.

This RFC also specifies two infrastructure extensions: a CLI gateway for private client resources and host services for BYOC Engine hosts.

Out of scope: a public VM orchestration API, a common VM image format, and a separate Mac execution module.

## 2. Architecture

### 2.1 Terms

| Term | Meaning |
|---|---|
| MacContainer | An immutable description of a macOS execution environment. |
| MacProvider | A reference to a server that supplies macOS VMs through a Dagger socket. |
| Container root | The actual VM directory that holds the managed files for a MacContainer. Its absolute path can be generated. |
| VM state | The persistent VM files and settings outside the container root. |
| VM host | The Mac that runs the hypervisor and owns the base image cache and allocation records. |
| Lease | A reservation for one operation on a VM. The provider releases it when the operation ends. |
| Snapshot | A provider-managed reference to restorable VM disk state. |

### 2.2 Execution backends

The macOS backend uses Buildbarn inside a VM. Linux keeps the BuildKit-backed OCI Container API. MacContainer has fewer isolation and namespace guarantees than Linux Container. Its images do not use the OCI container filesystem model. The API offers no security boundary for untrusted code.

### 2.3 Responsibilities

```mermaid
flowchart TD
    M[Xcode and other modules] --> Q[Core: MacContainer]
    Q --> E[Engine: DAG, cache and scheduling]
    E --> A[VM provider interface]
    A --> P[Engine-native providers]
    A -->|Default| S[Client session attachable]
    A -->|Explicit| D[MacProvider]
    D -->|gRPC over a Dagger socket| G
    S --> C[CLI or Cloud virtual client]
    C --> G[Local provider, managed allocator or gateway]
    P --> H[Allocated Mac VM]
    G --> H
    E <-->|VM setup and snapshots| H
    E <-->|REAPI container actions and CAS| H
```

| Component | Responsibility |
|---|---|
| Modules | Interpret native project configuration and compose Core objects. |
| Engine | Evaluate the DAG. Resolve state identity. Select providers. Schedule work. Manage caching and traces. |
| Buildbarn | Execute native container actions through the Remote Execution API (REAPI). |
| Provider | Resolve environments. Acquire VMs. Enforce lease rights. Restore state. Release capacity. |
| Session attachable | Supply provider operations and network access through the attached client. |
| Cloud | Manage fleet capacity, client contexts, authorization and gateway routes. |

Core owns the execution contract. Providers do not evaluate the DAG. Modules do not call providers directly.

## 3. Core API

### 3.1 DagQL schema

```graphql
extend type Query {
  macProvider(socket: ID! @expectedType(name: "Socket")): MacProvider!
  mac(
    arch: String = ""
    macOSVersion: String = ""
    xcodeVersion: String = ""
    provider: ID @expectedType(name: "MacProvider")
    exclusive: Boolean = false
  ): MacContainer!
}

type MacProvider implements Node {
  id: ID!
}

type MacContainer implements Node {
  id: ID!
  withFile(path: String!, file: ID! @expectedType(name: "File")): MacContainer!
  withDirectory(path: String!, directory: ID! @expectedType(name: "Directory")): MacContainer!
  withServiceBinding(alias: String!, service: ID! @expectedType(name: "Service")): MacContainer!
  withServiceEndpointVariable(name: String!, alias: String!, port: Int!, scheme: String = ""): MacContainer!
  withWorkdir(path: String!): MacContainer!
  withEnvVariable(name: String!, value: String!): MacContainer!
  withSecretVariable(name: String!, secret: ID! @expectedType(name: "Secret")): MacContainer!

  withExec(
    args: [String!]!
    noCache: Boolean = false
    timeoutSeconds: Int = 0
    disableDaggerInDagger: Boolean = false
  ): MacContainer! @reevaluate(when: ["noCache"])

  withSystemExec(
    args: [String!]!
    noCache: Boolean = false
    timeoutSeconds: Int = 0
    disableDaggerInDagger: Boolean = false
  ): MacContainer! @reevaluate(when: ["noCache"])

  file(path: String!): File!
  directory(path: String!): Directory!
  stdout: String!
  terminal(cmd: [String!] = [], disableDaggerInDagger: Boolean = false): MacContainer! @reevaluate
  desktop: Service!
  sync: MacContainer!
}

extend type Artifacts {
  asMacContainers: [MacContainer!]!
}
```

A call to `mac()` describes a value. Allocate VM capacity on evaluation when necessary. Resolve the requested architecture, macOS version and Xcode version before an environment-dependent cache lookup. A module can return, accept, select or fork any number of these values. A module can expose one as a shell artifact. `dagger shell dev` opens the artifact named `dev`.

By default, `dag.Mac()` uses the client's Mac provider. To select a provider for one container and its descendants, pass a socket that serves `dagger.mac.Machines` and `dagger.mac.Interactive`.

```go
socket := dag.Host().Providers().EndpointByName("mac").Socket()
provider := dag.MacProvider(socket)
version, err := dag.Mac(core.MacOpts{Provider: provider}).
    WithExec([]string{"sw_vers", "-productVersion"}).
    Stdout(ctx)
```

Use only a trusted provider. It receives the workspace, commands, secrets and any nested session access. If the provider fails, Dagger returns the error. It does not try another provider.

For now, explicit providers support commands and terminals. Their results stay private to the client and bypass the shared action cache. Desktop access requires the default provider because the desktop service returns a port on the client's loopback interface.

A nested Dagger client in a Linux `Container.withExec` inherits its parent's default Mac provider. This includes a test that opens a fresh session with `daggerInDaggerNewSession`. The engine records the route when it creates the exec endpoint. The route ends when the endpoint closes. Host VM inventory, capacity and stop requests use the requesting client's own connection.

A Linux exec that requests an inherited Mac provider or reads its cached output produces output scoped to the client that owns that provider. Automatic remote cache export excludes this output. If two clients select the same pending exec and one uses its Mac provider, the other may receive a cache access error. The other client can select the exec again to run it with its own provider. Ordinary Linux execs continue to share cached output.

Nested clients in a long-running Linux service started with `Container.asService` can make ordinary Dagger requests and open independent sessions. They cannot inherit the Mac provider or read its scoped cached output. A service can accept requests from several callers, and the engine cannot yet track which responses depend on the provider.

### 3.2 Paths and interactive access

Resolve relative paths from the configured working directory and absolute paths from the VM filesystem root. Classify the resulting path by its location relative to the actual container root. For a container rooted at `/private/tmp/example/container`, a relative `../settings` is a VM path. An absolute `/private/tmp/example/container/bin/tool` is a container path. Treat filesystem aliases consistently. Protect artifact transfers against symlinks that would redirect the copy or extraction outside its intended tree. Record a container path relative to its root in content cache keys.

`withFile` and `withDirectory` stage their inputs lazily. `file` and `directory` read the selected value's files. A copy to `/Users/dagger/Desktop/demo.txt` must be visible in Finder after starting its desktop. `terminal()` starts at the configured container working directory. Exiting discards interactive edits. A VNC Service owns its live VM for the service lifetime. Independent interactive operations can use distinct VMs. `sync` forces evaluation without opening a shell.

With `dagger -i`, a failed command can open a shell in its original container directory. The provider keeps the VM alive and uses the same user ID as the failed command. Closing the shell releases the VM and returns the original command error. Dagger discards all changes from the failed command and the shell. Commands with secret variables skip the failure shell.

Mac commands and terminals receive a nested Dagger session by default. The provider copies its Darwin CLI into the VM and adds its directory to `PATH`. The CLI and SDKs reach the parent engine through a loopback port in the VM. The provider carries that traffic over SSH and the Dagger session. The engine gives each operation a new token and registers its nested client under the caller. A helper inside the VM serves files and sockets for that client. For example, a nested CLI can import a file from its Mac working directory. The lease owns the helper, CLI, token, and relay. The provider removes them before VM state capture.

Results from commands that use the nested API are private to that execution. Helper registration alone permits cache reuse under the usual action rules.

Set `disableDaggerInDagger: true` to run a command or open a terminal without this session. The client release checks use this option to test provisioning their own CLI and engine.

### 3.3 Example

```typescript
const base = dag.mac({ macOSVersion: "15" }).withDirectory("src", source)
const build = base.withWorkdir("src").withExec(["make", "cli"])
return build.file("bin/dagger")
```

## 4. VM and container state

Each successful command produces an immutable MacContainer value. `withExec` runs as the VM build user and saves workspace changes. The returned value keeps the input VM state. `withSystemExec` runs as root inside a private VM and saves both workspace and VM state changes. The provider must permit root. Use `withExec` for commands with secret variables.

A sibling derived from the parent sees the parent's state. Independent operations cannot see each other's incidental VM writes. Base images and saved snapshots can be reused. A snapshot stores disk state and excludes live processes, open connections, and RAM.

For `withSystemExec`, run Buildbarn on a private VM. Collect and validate the workspace output, stop transient workers, and exclude the workspace and worker files from the VM snapshot. Stop writes to the VM filesystem before capturing disk state. Publish one result only after every required component is ready. A canceled, failed or incomplete capture cannot become a successful cache entry. Reclaim uncommitted resources. Reject a request before execution if the provider cannot preserve the requested state.

Include the resolved base and input VM state, container contents, working directory, environment, args, execution method, and relevant runner revision in the action identity. A Buildbarn file-output hit alone cannot satisfy VM state capture. An enclosing DagQL cache hit must have access to every retained component. A provider can restore a saved snapshot across sessions on the same host. The Engine checks the provider’s private store, the selected base, root permission and checkpoint availability before it accepts a cache hit. The provider pins the checkpoint for the session so cleanup cannot remove it during use. If the checkpoint is missing, rerun the command. The VM disk stays on its provider host. Keep credentials and secret-derived disk state out of reusable snapshots. A provider without private, safe handling for a secret-bearing VM state capture must reject it.

## 5. Isolation and capacity

Use `mac(exclusive: true)` when a command needs the VM to itself. Each `withExec` runs as a standard user on a private VM. Only workspace changes persist. A later command can run on a different VM. Use `withSystemExec` for commands that need root access and VM state capture.

The VM host owns allocations and cleanup across clients. Eligible `withExec` commands in the same client session can share a running VM from the same base image or saved snapshot. They must use a workspace-relative working directory and cannot use secret variables. Provider support and available capacity determine placement. Concurrent commands use separate macOS accounts, runner processes and build directories. If the first command can share a VM, its inputs, command settings, and bound services determine its workspace path. Repeating that recipe gives the same path, even with `noCache`. Descendants keep the path so generated scripts can use absolute paths. If two commands from a saved snapshot need the same workspace path, they take turns on the VM. For a base image, the provider can use a second VM for that path. A macOS sandbox restricts file writes. Use `TMPDIR` for temporary files. Processes in the VM share its network. Each service binding gets its own listener port.

Use a private VM for `withSystemExec`, commands with secret variables, interactive sessions, and providers that cannot isolate shared commands. Top-level commands wait for capacity. The caller can cancel the wait. A nested Mac command returns an error if it needs a busy workspace or all suitable VM slots are occupied. Its parent may hold the resource it needs. Fence a VM after a cleanup failure so it cannot accept new work.

The Core Host API reports reservations and owner trace IDs for the allocator selected by the current client. Use `dagger machine ps` to list reservations, `dagger machine inspect NAME` for one reservation, and `dagger machine capacity` for VM counts. Use `dagger machine stop NAME` to stop a managed VM. Stop blocks new work and waits for active work to finish. The `--force` flag permits the stop to interrupt active work. A client disconnect must trigger cleanup or leave a fenced reservation that a later allocator can recover. Physical Mac hosts can provide VMs over SSH. A bare-metal build account with an operator-supplied reset script cannot provide the MacContainer contract.

## 6. VM acquisition

### 6.1 Lease lifecycle

Request a VM lease from the provider. A provider can boot a local or remote VM or request a private VM from an allocator. A pool can contain one VM.

The Engine selects a compatible provider and requests a lease. The provider controls availability, reservations, reset and capacity release. The Engine controls the lease lifetime and VM state dependencies.

On evaluation, the Engine performs these steps:

1. Resolve environment identity without a reservation, if possible.
2. Check the applicable caches.
3. Resolve independent inputs before requesting scarce capacity.
4. Acquire capacity only for work that requires a VM.
5. Execute the work and collect outputs.
6. Release the lease when no remaining consumer requires its live state.

Do not acquire capacity for unused branches or valid result cache hits. If a provider cannot resolve identity without an allocation, the Engine must obtain or conservatively bypass that identity-dependent cache entry.

### 6.2 Provider interface

Use an OS-specific acquisition protocol. Share implementation code between operating systems where practical. The following messages and operations describe the Mac contract, not a final protobuf definition.

```text
MacRequirements {
  macos_version?, xcode_version?, arch?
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
| `Acquire(environment, mode, state, requestID)` | Reserve a compatible VM and restore the requested state when necessary. |
| `Connect(lease, endpoint)` | Open an authorized stream to a VM endpoint. |
| `Forward(lease, serviceHandle)` | Expose a specific authorized Engine service to the VM. |
| `Renew(lease)` | Extend or confirm a lease if the provider requires renewal. |
| `Release(lease)` | Clean up the allocation and return capacity. |

`Acquire` must support cancellation and idempotent retries. `Release` must be idempotent. A lease must identify its allocation.

Providers can add snapshot operations to create, inspect, retain and release references. `Acquire` can accept a snapshot reference as the requested state. The Engine, not the provider, controls replay of system commands.

Use the same contract for Engine-native providers and the Mac session attachable. The attachable supplies allocation and connectivity, not arbitrary commands on the provider host. The Engine runs SSH commands on the allocated VM through the authorized connection.

### 6.3 Remote VM hosts

`DAGGER_MAC_HOST=studio` selects the trusted SSH host named `studio`. Use the matching Dagger CLI on the remote VM host. SSH transports the provider protocol over standard input and output. The remote allocator resolves supported images, owns its own capacity, runs the VM, and reclaims it after disconnect. Application commands execute in the VM. VM workers have no access to the SSH connection to the VM host. The host key must be known to the client.

Each VNC viewer opens a stream on the existing SSH connection to the VM host. The provider connects that stream to the active desktop’s Screen Sharing socket. Ending the desktop lease closes its viewer streams.

## 7. Providers and configuration

### 7.1 Providers

| Provider | Location of provider code | Purpose |
|---|---|---|
| Cua (Lume on macOS) | Client | Local VM allocation or control of an authorized remote Mac host. |
| Remote VM host over SSH | CLI on the selected VM host | Run the same allocator as on a local Mac. |
| Custom allocator | Client or trusted Engine infrastructure | Integrate an existing reservation service. |
| Namespace | Engine | Select and allocate cloud Mac environments. |
| AWS / MacStadium | Engine | Provider-specific Mac allocation. |
| Dagger Cloud | Cloud virtual client or internal adapter | Supply managed capacity to Cloud sessions. |

Cua is the default local VM provider on supported Apple silicon hosts. The prototype must validate their APIs, image selectors, licensing, snapshot support and connectivity. Do not assume that Namespace supports custom snapshots or that Cua exposes every required operation.

A provider maps macOS and Xcode selectors to available images. A provider-specific image override is infrastructure configuration, not a portable application input. Other providers can use their own image formats and catalogs.

### 7.2 Local Mac first use

On a supported Apple silicon host, a Dagger installation is sufficient to request a local Mac. The user can run `dagger -m core api call mac terminal` without provider configuration, a separate runtime installation, or a prepared VM.

Keep the Cua daemon for the prototype. Dagger selects the image, caches immutable bases and snapshots, and caches action results. When an action needs a VM, the CLI downloads and verifies a pinned Cua executable and starts it on a private Unix socket. Cua installs a pinned Lume release and calls Lume to pull the image, clone the base, and start the VM. Lume runs the VM using Apple’s Virtualization.framework. Concurrent callers share initialization. VM setup runs headlessly and reports progress in the Dagger trace. [Lume architecture](https://cua.ai/docs/lume)

The pinned Sequoia image transfers 19.78 GB (18.42 GiB) on first use. Lume verifies individual chunks and can reuse completed chunks across attempts. Cua 0.31.13 disables this cache in its private Lume configuration. The prototype reuses a completed base, but an interrupted first pull can download the entire image again. [Cua configuration](https://github.com/trycua/cua/blob/cua-sdk-v0.31.13/libs/cua/crates/cua-vmm/src/lume/builtin.rs#L609-L645) · [Lume chunk cache](https://github.com/trycua/cua/blob/lume-v0.7.0/libs/lume/src/ContainerRegistry/ImageContainerRegistry.swift#L888-L906)

Before shipping, show the compressed transfer size before the image pull starts. Enable persistent chunk caching in Dagger’s private runtime directory and report progress including bytes already available locally. Interrupt the CLI during a first pull, stop the transfer, and retry from a new CLI process. Verify from the requested chunk digests that the second pull fetches only missing chunks and boots the expected macOS build.

Reconsider direct Lume integration if Cua repeatedly prevents Dagger from controlling local VM behavior through its API or configuration. Dagger could still install Lume automatically. It would then own runtime installation, the image pull and clone sequence, progress reporting, and cleanup after a failed request. Both approaches need the same image bytes on an empty host.

The local provider uses public upstream macOS images. Dagger maintains a small manifest of supported images, immutable registry digests, verified macOS builds, architecture, host compatibility, and any verified Xcode version. An omitted version prefers a supported image in the host’s macOS major version, then another compatible default. A major version such as `15` selects a supported build in that series. A more specific request such as `15.2` must match the requested release. If no image satisfies all requirements, report the available versions before downloading a runtime or booting a VM. Cua currently documents public image tags for macOS 15 and 26. A major tag alone cannot establish a particular VM build. [Cua image catalog](https://cua.ai/docs/cua-sdk/reference/os-image-catalog)

Resolve the base from manifest metadata before the DagQL cache lookup. Include the immutable base digest and VM preparation revision in the environment identity. A cache hit can complete without starting Cua or downloading the image. On a miss, pull the pinned base, prepare the Dagger worker, and reuse the base on subsequent calls. Apply the placement rules in section 5 when a command needs a VM.

During preparation, give each VM its allocation hostname and the local account `dagger` with home `/Users/dagger`. Rotate the image password and pin SSH keys before the CLI opens a session. A desktop request enables Apple Screen Sharing with registered-user authentication inside its private VM. A terminal can start headless. Keep the generated password in the allocation's private directory on the VM host until the allocation is removed.

On macOS, `dagger mac desktop` opens the same loopback service tunnel as the Core API. Screen Sharing receives the username and prompts for the password. For a managed VM or a registration with a saved desktop password, the CLI copies the password to the host clipboard for up to 90 seconds. The password stays out of command arguments, GraphQL results, and traces. The host's Universal Clipboard settings apply.

Stop a private VM when its operation ends. Retain the selected disk outputs and the cached base image. After the last successful command, keep a shared VM available for 30 seconds by default. A compatible command can reuse it during this interval. Stop the idle VM early when another allocation needs the slot or the last owning session closes. Set `[mac].idleGracePeriod` on the VM host to change the interval. A value of `"0s"` stops the VM as soon as its last command finishes.

Earlier measurements with a cached Sequoia image on an M3 Max showed 26 and 29 seconds from lease request to a ready worker. Each VM had four virtual CPUs and 8 GiB of memory. Measure private clone, boot, capture and release times separately for the current design.

Use the local provider on a trusted Mac. Cua exposes its control API through a private Unix socket. Its current Lume backend also exposes a host-local HTTP control port without authentication. Other accounts with access to that host must be trusted.

Verify first use with the release CLI on an Apple silicon Mac under a standard user account with Gatekeeper enabled and an empty runtime cache. The shell must open without an administrator password or a security override. Open a VM shell, run two independent branches and verify their files stay separate, and repeat after a CLI restart. Check a missing exact version and a remote cache hit with no local VM. Record the fetched image digest, actual VM build, and whether a host window opened.

### 7.3 Client configuration

Optional user `config.toml` entries describe VMs available to the client. The client can supply this configuration to trusted Engine provider code as necessary.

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
flavor = "company-test-rig"
provider = "custom"
endpoint = "https://allocator.example.com"
```

This is illustrative syntax. A single endpoint can describe a pool of one. Administrators bind flavors to providers and set permitted resources.

The Engine must select only providers that satisfy the explicit requirements. Provider precedence, queue policy and fallback among equivalent providers remain open decisions.

Keep credentials out of configuration files and logs. Use scoped credentials, agent delegation or short-lived authorization as applicable. Application modules and VM workloads must not receive cloud provider credentials.

Treat configuration supplied by untrusted repository code as a request, not as infrastructure authorization.

## 8. Buildbarn integration

Buildbarn implements native workspace execution in Core. It has the same architectural role as BuildKit for container execution, but the two backends have different semantics.

The Engine must perform these functions:

- Configure or connect to compatible schedulers, workers and content-addressable storage (CAS).
- Select a worker with the requested VM state and reserve a runner slot for each command.
- Send the command and its verified input files to the worker.
- Transfer outputs with the file metadata that native tools require.
- Handle cancellation, timeouts, failure and retries.
- Associate remote execution results and resource measurements with the original DagQL trace.

A managed shared VM starts one Buildbarn storage service, scheduler and worker. They run until the VM stops. The worker can run up to four independent commands at once. Each runner slot has its own unprivileged macOS account. Commands that use the same slot can see the same user ID. Each command gets a fresh runner process, home directory, temporary directory and build directory. Dagger stops the processes for that account and removes command files before assigning the slot again. Named kernel objects can survive this cleanup. For example, a command that creates a named POSIX semaphore must unlink it when finished, or a later command on the same slot can open it. Before dispatch, the provider checks that the command still holds that slot. Dedicated VMs and providers without shared-worker support use a private Buildbarn stack for each command.

After a command, the engine saves a list of workspace entries and their metadata. Each file is identified by a hash of its contents. The engine reuses matching input bytes and copies new file contents from the VM before releasing it. This makes the result available after VM shutdown.

A caller can read `mac.withExec(args).file("pkg.a")` without unpacking the other files. A later directory read uses the same saved command result. A command that needs the whole workspace can read it all. The choice of what to read does not change the cache key of the command. A later command that changes the workspace, or a Dagger directory operation such as adding a file, can require the complete workspace.

A [shutdown test](https://dagger.cloud/dagger/traces/0d9672b31157e20816944093b8928536) compiled a package, wrote an unrelated 8 MiB file, and stopped the VM. Reading the package opened 1,980 bytes. Reading the full workspace then opened 32,997,499 bytes. Neither read started a VM. The [Go build example](../../examples/native-mac#compile-two-go-packages-in-parallel) also [reused the unchanged package and runtime](https://dagger.cloud/dagger/traces/5d106e0c6e975778713f15d92bc8e9f8) on a second CLI call after a source edit.

On macOS 15.3.1, the median of six small commands on a running VM fell from [733 ms](https://dagger.cloud/dagger/traces/dfc24d2d9662d11aaa57e8f195a1ae87) to [264 ms](https://dagger.cloud/dagger/traces/845fbe824f626fc55b1001bc520c65f9) when slot control started using the existing SSH tunnel. Each command read the VM boot ID. The action cache and nested Dagger session were disabled.

Buildbarn sets runner endpoints at worker startup. Each slot has a provider endpoint that checks the lease ID before forwarding a command to its runner. The provider uses one SSH tunnel per command. It forwards two sockets. The engine uses the Buildbarn socket. Only the provider uses the second socket to reserve and release the slot. Command users can access their own build directories. The native worker owns its cached input files, including the read-only hardlinks in each build directory. [Pinned runner protocol](https://github.com/buildbarn/bb-remote-execution/blob/48fc8b75b8746904dc29113c6150f6e36bc7fd8f/pkg/proto/runner/runner.proto) · [Native directory setup](https://github.com/buildbarn/bb-remote-execution/blob/48fc8b75b8746904dc29113c6150f6e36bc7fd8f/cmd/bb_worker/main.go)

Buildbarn bootstrap must be idempotent and versioned. Providers can optimize it with preinstalled workers. Correctness must not depend on a provider-specific bootstrap mechanism.

### 8.1 Cache and telemetry

For commands eligible for a shared VM, the engine sends Buildbarn one file per distinct content digest. A separate index preserves file names, metadata and links. The worker requests missing files and reconstructs a writable workspace. A command that follows another command directly can reuse the saved file digests. A change to one file can still require a new index and a full workspace on disk. Terminals and private system actions use archives.

In a [source tree test](https://dagger.cloud/dagger/traces/845fbe824f626fc55b1001bc520c65f9), the first command added an 11-byte file. The next command read the file and counted all 20,479 files. The host cache was off. Both runs used the larger worker storage index. Times are from one run per configuration.

| Measurement | [Archive](https://dagger.cloud/dagger/traces/062407d6b7737b68cd1065a898e59649) | Individual files |
| --- | ---: | ---: |
| First command, including VM startup | 71.8 s | 79.0 s |
| First upload | 87.1 MB | 143.9 MB |
| Second command on the same VM | 23.5 s | 22.4 s |
| Second upload | 87.1 MB | 1.45 MB |

The second command ran for 0.32 s. The VM spent 8.47 s preparing and 5.16 s saving the workspace. Reusing files reduced transfer costs. The worker still processes the entire directory on disk.

Set `DAGGER_EXPERIMENTAL_MAC_HOST_BLOBS=1` on the provider host to test reuse across VMs. For large files missing from the worker, the provider restores verified chunks from its local cache. The engine supplies missing data. Files smaller than the worker’s minimum chunk size use normal batch uploads. The command receives no host cache address or credentials.

The engine enables this path for `withExec` when its inputs qualify for persistent reuse and the command gets a shared VM. With `disableDaggerInDagger: true`, the provider can also copy output chunks to the host before releasing the worker. Each chunk is verified before it becomes available to another VM. An interrupted copy can leave complete chunks for the next run. The cache is private to the provider's OS user and holds up to 1 GiB or 4,096 chunks. Each provider process copies up to eight chunks at a time. DagQL still owns action results and VM snapshots.

An earlier archive benchmark on macOS 15.3.1 ran the same CLI and engine with the host cache off and on. Each command read 24 MiB, wrote a transformed copy and returned the full workspace. A unique argument forced each command to execute. Both warm runs with the cache enabled reused all 68 archive chunks. The engine still downloaded about 50 MB of output per run.

| Measurement | Cache off | Cache on |
| --- | ---: | ---: |
| First command, including VM boot (one run) | 35.29 s | 38.47 s |
| Next two commands on the running VM | 4.58 s, 4.48 s | 3.90 s, 4.24 s |
| Engine upload per warm command | 25,184,529 B | 17,072 B |

Output transfer time also varied between runs. The byte counts show the effect of input reuse. More samples are needed to estimate the change in total run time. [Cache off trace](https://dagger.cloud/dagger/traces/52416e35f160e3ac49f26bbca759d8cd) · [Cache on trace](https://dagger.cloud/dagger/traces/cb83b9c4431c9ae4556d1bbe95da9f66)

After the writer VM was deleted, a new VM reused all 68 input chunks. Using the writer's transformed output as a new input reused 24,302,148 of 25,167,872 archive bytes (96.6%). Changing 11 bytes of the original input required one new 458,172-byte chunk. Each command executed, and each exported file matched its expected SHA-256 digest. [Fresh VM trace](https://dagger.cloud/dagger/traces/4bd0887c44bda979cc342148f2c88674)

An earlier experiment mirrored Buildbarn storage directly over SSH. In a headless macOS 15.2 VM, eight alternating warm executions per configuration took a median of 35 ms with VM-local storage and 40 ms with the mirror. A command producing a fresh 24 MiB artifact took 624 ms locally and 1,103 ms with the mirror (one run per configuration). These times cover input upload through result download on a running VM. After the writer VM was deleted, a fresh VM fetched the archive by digest and verified the output without executing the command. A host outage during output upload returned an error and exposed no partial result.

The action identity must include the VM state identity, container input identity, command, environment, execution method and relevant execution constraints. Do not reuse cache results across environments until the Engine establishes equivalent semantics.

A module function can select one or more Mac VMs in its body. The engine records each selector and the identity of the pinned environment that satisfied it. An enclosing module function inherits these observations, including when a child call hits the cache. Before reusing the module result, the engine asks the current client to resolve each selector from provider metadata. This check must not start a VM or contact an SSH VM. A different identity requires a new result. A change to an unselected VM does not affect the key.

If the client cannot verify a stable base, the module result is private to that execution. Private VM actions, including root commands, can reuse a result if the current provider can validate and pin its VM state. A cached root action or its descendant still requires permission to run root commands. Eligible `withExec` continuations can share a running VM from the saved snapshot. `withSystemExec` continuations use an independent VM. Results from actions with secrets, interactive work, uncached actions and commands that use their nested Dagger session remain private to that execution. A cached container action can still supply the compiled output when the engine must recreate a session-bound file handle. Modules need no special function cache annotation or VM argument.

Hardware-dependent tests and commands that observe mutable external state need a conservative cache policy. Exclusive occupancy alone does not make these commands deterministic.

Record three distinct events: Dagger cache hits, REAPI action-cache hits and actual execution. Measure allocation wait, VM startup, worker setup, data transfer and execution separately.

The `Acquire Mac worker` span shows the VM name, whether it was new or reused, and the runner slot when available. Group commands by `dagger.mac.vm`. The display counts slots from one. The `dagger.mac.worker.slot` attribute counts from zero. A command served from the Dagger cache has no allocation span. The VM reports when the command starts and exits. Dagger uses those times to separate command execution from workspace preparation and saving. It shows preparation and saving when each takes at least 250 ms.

Historical measurements from cache entries must not count as fresh work. Measure actual CPU and memory use, including subprocesses and simulators. Verify whether the backend can supply cumulative memory measurements. Avoid double counting shared host overhead. The prototype streams command logs from each lease's worker. Simulator process sampling currently requires a private VM.

Associate command logs and resource measurements with the public `MacContainer.withExec` call. For a private command, stream stdout and stderr as the command writes them. A command with secret variables buffers both streams until Dagger can redact the complete output. Retain the final stdout for `stdout()`. Use the Engine trace clock for display and the worker clock for elapsed time.

During a Mac command, Dagger samples CPU time and resident memory every five seconds. Each sample covers the command and its current descendants, even when commands share a VM. The CPU chart shows average cores used between samples. The memory chart sums the resident bytes of the live processes. A shared page can count once per process. If Dagger cannot read the whole process tree, it omits that memory sample. A process that detaches between samples can escape the live count. Commands with secret variables and providers without live sampling use Buildbarn’s final CPU and peak memory report.

These readings describe the command on the provider’s Mac. They do not identify who supplied the VM or measure all memory charged to it. Billing needs separate attribution for managed and user-owned Macs.

The prototype must validate REAPI output capture, container file metadata, worker isolation, cancellation and resource attribution on macOS.

## 9. Network access

The provider configures workers on the allocated VM. The worker needs authenticated access to the scheduler, CAS and authorized Dagger services.

A candidate path for local or remote Cua control is:

```text
Engine <-> session <-> CLI <-> SSH <-> VM host allocator <-> Mac VM
```

The CLI forwards the provider protocol over SSH to a matching CLI on the remote VM host. Use separate VM SSH connections and reverse tunnels for authorized Engine services. Prefer direct authenticated data connections when available, particularly for large artifacts.

The default local Cua VM can resolve public DNS names and make outbound HTTPS connections. Its gateway blocks access to private networks. The explicit Lume `gateway` mode is a restricted network for workloads that receive their inputs through Dagger.

Control access does not establish worker data access. NAT does not establish egress isolation. Test both directions through remote hosts and restrictive networks.

Restrict connections to authorized endpoints and services. Do not expose the Engine API, the provider host network or the customer's private network by default.

### 9.1 Service bindings and exposed ports

Use `withServiceBinding("docker", service)` to select a Dagger service. Give its endpoint to a client with `withServiceEndpointVariable("DOCKER_HOST", "docker", 2375, scheme: "tcp")`. The port argument selects the TCP port exposed by the service. Each command gets a VM listener port when it starts. Read the variable inside the command. A later command can receive a different port.

The provider publishes the alias, the service hostname, and its full Dagger DNS name in the VM. The port selects the backend. Two clients can use the same name with different ports. The engine checks the selected service and its exposed port before forwarding traffic through SSH and the Dagger session. The VM listener accepts connections from processes that can reach its address. Giving a command an endpoint does not authenticate the connecting process. The provider releases the listener when the command ends.

A bound command can observe mutable service data, so its action bypasses the shared result cache. Commands and interactive terminals use the same service aliases and endpoint variables. Each terminal keeps its service connections open until the shell exits. Desktop leases reject bound containers. UDP and general VM port exposure are future work. The existing `desktop` service exposes VNC.

## 10. Dagger Cloud and client contexts

Cloud supports the same Core API for interactive sessions and unattended Cloud Checks. Managed execution does not require a connected developer CLI.

Cloud supplies a virtual client with normal session attachables. The virtual client can route allocation requests to managed capacity or to an authorized customer gateway. Engine-native providers remain available when infrastructure policy permits them.

A customer can bind a flavor to managed VMs, BYOC capacity or a private hardware pool. Pipeline code does not select the allocator.

### 10.1 Gateway

Add a persistent CLI mode:

```shell
dagger gateway --context hardware-lab
```

The gateway connects outbound to Cloud. It supplies the same client attachables as an interactive CLI. It does not run the DAG and is not a remote Engine.

The gateway can expose authorized VM providers, secret stores, Git and registry access, private services, LLM endpoints and filesystem resources. Enable each capability explicitly. Do not expose the CLI host's full environment, SSH agent or network by default.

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

The selected context supplies the normal attachable operations. The requested architecture and OS and toolchain versions select a compatible VM. A secret name selects a secret. The pipeline does not select a context or gateway.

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
        E->>W: Prepare VM or execute action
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

The Xcode module consumes the MacContainer API directly. A separate public Mac module is not necessary.

Native-First Composition uses the native toolchain configuration as the source of truth. Xcode projects, workspaces, schemes and test plans define the build and test structure. Do not maintain a duplicate pipeline description.

The module must expose lazy build artifacts and checks. Separate test compilation from execution. Use native Xcode operations to enumerate tests and run selected batches. Validate compiled test artifact portability, simulator behavior and test result attribution.

Use a native configuration extension only for requirements that Xcode cannot express. Examples include exclusive VM access and a hardware flavor. Validate the extension point before standardizing its syntax.

DAG links let modules consume artifacts from other modules. Explicit contextual arguments carry the effective target platform where necessary. The module maps native configuration to Core requirements. The provider does not interpret Xcode configuration or DAG links.

Granular Swift Build integration is a later optimization. It is not a requirement for the initial Xcode module.

### Xcode setup

A plain `mac()` skips Xcode. Set `xcodeVersion` to an exact release. The provider selects the macOS image and Xcode build before the cache lookup. The [release list](../../engine/session/mac/xcode_releases.go) covers Xcode 16 on macOS 15.3.1 and Xcode 26 on macOS 26.5.2. Omit `macOSVersion` to let Dagger select the compatible image.

Dagger first looks for a stopped VM snapshot, then a cached installer. If both are missing, the CLI asks you to review the [Xcode license](https://www.apple.com/legal/sla/docs/xcode.pdf) and authorize acceptance in the VMs. Press `y` to accept or `n` to cancel.

Dagger checks for the selected release in `~/Downloads`. If the archive is missing, it opens [Apple Developer](https://developer.apple.com/download/all/) in your browser. Sign in and find the requested Xcode version with the hammer icon. Select **View Details**. Save the `.xip` file in `~/Downloads` with its original name, such as `Xcode_16.4.xip`. Leave the archive unopened. Dagger waits for the completed file and resumes automatically. Cancel the command to stop waiting. Dagger never asks for your Apple password or verification code.

The VM host checks the archive against the requested release and caches a private copy with a SHA-256 digest. The VM verifies the Apple signature, installs Xcode, and checks the version and build before Dagger saves the snapshot. The original archive stays in Downloads.

For SSH, CI, or a first call to `terminal()`, run this once in a local terminal on the Mac that runs the VMs. Use the same macOS account and leave `DAGGER_MAC_HOST` unset.

```sh
dagger mac setup --xcode 16.4
```

The [Xcode module](https://github.com/dagger/apple/tree/xcode-dev/xcode) reads `.xcode-version` in the project. Its `xcodeVersion` setting takes precedence. For test execution it prepares the [iOS simulator runtime](https://developer.apple.com/documentation/xcode/downloading-and-installing-additional-xcode-components) with `withSystemExec` before adding the test products. Changes to the project can reuse that snapshot. Each test batch starts from an independent copy.

#### Use local installers

For offline setup, supply an [Xcode archive](https://developer.apple.com/download/all/) and optionally an iOS runtime disk image. For Xcode 16.4, export the runtime with `xcodebuild -downloadPlatform iOS -buildVersion 18.5 -exportPath /path/to/downloads`.

Add this entry to the VM host’s Dagger user configuration. Replace the paths and SHA-256 values. Use `shasum -a 256` on the trusted installers. Set `licenseAccepted` to true only if you have reviewed and accepted the applicable Xcode license and authorize Dagger to record that acceptance in the VM.

```toml
[[machines]]
os = "macos"
provider = "cua"
macOSVersion = "15"
xcodeVersion = "16.4"
allowRoot = true # Authorize withSystemExec for simulator setup.
allowTerminal = true
memory = "16GiB"

[machines.xcode]
archive = "/path/to/Xcode_16.4.xip"
archiveSHA256 = "<64 lowercase hex digits>"
simulatorRuntime = "/path/to/iOS_18.5_Simulator_Runtime.dmg"
simulatorRuntimeSHA256 = "<64 lowercase hex digits>"
licenseAccepted = false
```

The first command that requests this Xcode version checks the installer hashes, installs Xcode and the runtime inside a private VM, and saves a stopped VM snapshot. The installers stay on the VM host. Changing an installer digest selects a new snapshot. Omit both runtime settings for macOS builds that do not need a simulator.

CoreSimulator writes outside the workspace. Commands that use a configured runtime or an Xcode system snapshot get a private VM. Concurrent batches use separate VM slots.

## 13. Prototype plan

Start with a known Mac and a small set of native commands. Prove the state and lease contracts before expanding the provider catalog.

| Stage | Deliverable | Acceptance test |
|---|---|---|
| 1. Container execution | Buildbarn worker and `MacContainer` | Execute a native command. Capture outputs and metadata. Compose two actions. Verify independent branches, cancellation and traces. |
| 2. Allocation | Local provider and remote VM host | Two independent Engines cannot reserve the same exclusive capacity. Cancelled or disconnected clients cannot leave unsafe reusable VMs. |
| 3. System state | `MacContainer.withSystemExec()` and VM capture | Prepare a Mac, branch into two states, restore each state, and verify cache reuse. Verify that an unsupported provider fails before execution. |
| 4. Capture modes | Workspace and VM state | Verify scope for both execution methods and branch isolation. Verify release after failed capture. |
| 5. Network and managed provider | Mac attachable and Namespace candidate | Run through a remote CLI host. Validate worker data access, scoped credentials, and cloud environment selectors. |
| 6. Xcode | Native Xcode module | Compile once and execute selected test batches. Report individual test results. Run the same project on compatible local and managed Macs. |
| 7. Cloud | Managed allocator, virtual client, gateway and contexts | Run an unattended Check against a private hardware flavor. Retrieve an authorized private secret. Deny unauthorized access and release capacity after failure. |
| Parallel: BYOC | Host service supervisor | Start customer-approved agents on AWS Engine hosts. Preserve required services through Engine restarts. Measure workload overhead. |

Stages describe dependencies, not delivery dates. System snapshot and replay semantics belong in the core prototype. Advanced image preparation, additional providers and secure-isolation certification can follow.

## 14. Open decisions and verification

The single MacContainer type, the two execution methods, VM placement and lease lifetime are design decisions. The following items require prototype results before the team finalizes the implementation.

| Area | Decision or test |
|---|---|
| System state | Define snapshot consistency, persistent state boundaries, replay identity and cache scope for non-deterministic commands. |
| Container files | Verify deletion, metadata, symlink handling, path resolution and action composition. |
| Leases | Specify fencing, renewal, cleanup, provider selection and VM scheduling. |
| Security | Validate actual macOS isolation controls. Define a provider qualification policy for mutually untrusted workloads. |
| Provider support | Audit Cua/Lume APIs and licensing. Test snapshot and clone performance. Confirm Namespace selectors. Verify reset support for a registered SSH host. |
| Buildbarn | Verify native worker and runner support, scheduler constraints, file metadata, cancellation and resource measurements. |
| Network | Prove local, remote-host and Cloud connections under failure and restrictive network policies. |
| Cloud | Specify context authorization, equivalent gateway failover, capability scopes and active-session revocation. |
| BYOC | Confirm supported vendor deployment, host privileges, readiness policy, upgrade ownership and metering. |
| Xcode | Confirm test compilation portability, native enumeration, simulator isolation and extension points. |

This RFC specifies intended behavior, not an implementation report. The named third-party products and API examples require verification. No integration test, benchmark, security audit or license audit forms part of this document.
