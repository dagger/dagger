# Native macOS example

Build a resource bundle on macOS with `plutil`. The example takes a Dagger `Directory` of resources and a Dagger `File` for the property list. The first action builds the bundle. The second action reads the bundle and validates its binary property list. Export the bundle and the validation report to your CLI host.

For a live demo, use the [Mac Radio workspace](mac-radio/README.md). It records a bulletin and builds an offline radio player on a Mac.

## Prerequisites

- A CLI and Engine built from this branch. From the repository root, run `./hack/build`, then `./hack/with-dev bash`. Use that shell for the commands below.
- An Apple silicon Mac with macOS 14 or later for the local Cua provider, or a configured Mac provider. The bundle example uses stock macOS tools. The Xcode example requires an environment with Xcode.
- OpenSSH on the CLI host. For a Mac you configure, enable Remote Login for the build account. Authorize the CLI host's SSH key and permit Unix socket forwarding. Verify the Mac's SSH host key and record it in a known hosts file.
- Free disk space on the Mac for the worker and the build. The first action downloads and verifies the pinned Buildbarn binaries from GitHub. To install them before use, run [worker/install.sh](../../engine/session/mac/worker/install.sh) as the build account.

## Configure a provider

Use the local provider on a Mac whose local accounts you trust. Cua uses a private Unix socket. Its Lume backend also exposes a control port to processes on the host. See the [local provider design](../../docs/design/native-macos.md#72-local-mac-first-use).

On a supported Apple silicon Mac, Dagger can open a Cua guest without a `config.toml`. The first VM start downloads the runtime and image. The pinned Sequoia image requires a 19.78 GB (18.42 GiB) download. Later runs clone the cached disk. Open a guest shell or run a command.

```sh
dagger -m core api call mac terminal
dagger -m core api call mac tenant with-exec --args=/usr/bin/uname,-sm stdout
```

Cua images are available for macOS 15.3.1 (24D70) and 26.5.2 (25F84). The default is the image with the host's macOS major version when available. On other supported macOS versions, the default is 26.5.2. Use `--macos-version` to select a major version (`15` or `26`) or an exact release (`15.3.1` or `26.5.2`). For Xcode, use a configured Mac with the required Xcode version.

By default, Dagger stops a shared local VM as soon as its last action finishes. The downloaded image stays on disk. For a pipeline with a series of short native actions, you can keep the VM warm between actions. Set the interval in the CLI user's `config.toml`.

```toml
[mac]
idleGracePeriod = "30s"
```

The grace period applies to shared Cua and Lume guests. Dagger can reclaim an idle guest early if an allocation reaches the host VM limit. Closing the last participating CLI session also releases the guest immediately. An exclusive tenant holds its lease until the session ends. You control the lifetime of machines in an SSH pool.

**Local SSH guest.** Expose the dedicated guest's SSH port on loopback. Install an executable `$HOME/bin/dagger-mac-reset` in its build account. That command must stop previous jobs and restore the guest to its base state. Register the guest once from the repository root. Supply a dedicated SSH identity and the guest's verified host key for the given address and port:

```sh
examples/native-mac/register-local-mac ssh://builder@127.0.0.1:2222 \
  /absolute/path/to/guest_identity /absolute/path/to/pinned_known_hosts
```

The helper records the verified endpoint and platform in the CLI user's private data directory. Its optional last argument is a base revision for persistent cache reuse. Change the revision when changing the guest base. Put `--desktop` before the SSH URL to save the guest account password for `dagger mac desktop`. The prompt hides the password as you type.

**Explicit machine settings.** For multiple flavors, exact toolchain selection, or custom permissions, use a `[[machines]]` entry in your user configuration. Its usual path on macOS is `~/Library/Application Support/dagger/config.toml`. On Linux it is `~/.config/dagger/config.toml`. You can also set `DAGGER_CONFIG` to an absolute path. Only the file owner can have write permission. An explicit override or configured macOS entries take precedence over local discovery. The CLI selects the first matching entry for the request. Put a shared SSH pool first to make it the default.

### Lume VM

Install Lume on the CLI host. Start a macOS VM and set up the build account, authorized SSH key, and Remote Login. Use `sw_vers` in the guest to check the macOS version and build. Record the guest host key under a fixed `hostKeyAlias` because the clone can have a different IP address. Stop the prepared VM and use its name as `image`. For `withSystemExec`, set `allowSystem = true` in the machine entry and permit the build account to run `sudo -n /sbin/shutdown -h now`. The provider shuts down macOS before it captures a prepared state. Set `allowRoot = true` only for machines that permit root preparation commands.

```toml
[[machines]]
os = "macos"
provider = "lume"
arch = "arm64"
flavor = "native-demo"
macOSVersion = "15.2"
macOSBuild = "24C101"
image = "native-demo-base"
user = "builder"
identityFile = "/absolute/path/to/mac_builder_key"
knownHostsFile = "/absolute/path/to/mac_known_hosts"
hostKeyAlias = "native-demo-base"
revision = "15.2-24C101-native-demo-v1"
```

Lume starts a headless clone for the first ordinary action. Compatible tenants in the same CLI session can use the same running VM. Each gets its own workspace and worker processes. They share the guest account. To share a pinned base or durable prepared state across concurrent CLI sessions of the same local user, set `trustDomain` on the matching machine entry. Use the same domain only for workloads that trust each other.

After an interrupted or failed action, the provider stops admitting work to that VM and removes it when active actions finish.

Exclusive tenants, secret-bearing actions, system preparation, and interactive access require dedicated leases. Use an exclusive tenant for commands that start a separate process group or session.

By default, the CLI reaches the clone over its NAT network. On a host without a route to that network, set `network = "gateway"`, put `cua-netgw` on `PATH`, and install the worker in the base VM before you stop it. Gateway mode disables guest internet access.

If the CLI stops without releasing a clone, the next allocation through the same Lume executable removes the abandoned clone. An active allocation has a lock. The provider waits at least five minutes before it reclaims a clone whose creation did not finish.

### SSH pool

Use this option for a dedicated Mac or a VM that you manage. One Mac is enough. Enable Remote Login for the build account and permit SSH local Unix socket forwarding. Check that the CLI host can log in with the configured identity and verified host key without a prompt. Use `uname -m`, `sw_vers -productVersion`, and `sw_vers -buildVersion` to get the values for the machine entry.

Install a trusted reset command on each Mac. The command must stop processes from the previous lease and restore the base state before it returns. It runs over SSH as the build account and must return success over the same connection. The provider reserves a Mac before reset and keeps it reserved if reset or cleanup fails.

```toml
[[machines]]
os = "macos"
provider = "ssh"
trustDomain = "local-builds"
arch = "arm64"
flavor = "native-demo"
macOSVersion = "15.2"
macOSBuild = "24C101"
endpoints = ["builder@mac.lab.example"]
identityFile = "/absolute/path/to/mac_builder_key"
knownHostsFile = "/absolute/path/to/mac_known_hosts"
reset = ["/usr/local/bin/reset-build-mac"]
revision = "15.2-24C101-native-demo-v1"
```

Set `trustDomain` on a dedicated pool to allow compatible, trusted tenants to run on the same Mac at the same time. Each action has a separate workspace. When the group finishes, the provider runs the configured reset.

Set `revision` and `macOSBuild` to let the Engine reuse results across sessions from the same CLI host. Also set `xcodeBuild` when the entry has an `xcodeVersion`. Change `revision` when you change the base image or toolchain. If the identity is incomplete, results stay in the current session. Use the prototype with trusted workloads.

Run the `identity` command in [Run the bundle example](#run-the-bundle-example) to check the SSH connection, reset command, and worker. The command skips the cache.

## Put files on the Mac

From a directory containing `hello.txt` and a `src` directory, put both on the guest Desktop and open it in a VNC client.

```sh
dagger -m core api call mac \
  with-file --path=Desktop/hello.txt --file=./hello.txt \
  with-directory --path=Desktop/src --directory=./src \
  desktop up
```

Relative paths start in the guest login user's home directory. An absolute path such as `/private/tmp/src` names that exact guest directory. Copies take effect in call order. The Mac terminal, desktop, system commands, and native tenant commands all see them. Use `tenant.withFile` and `tenant.withDirectory` for files inside one tenant's build workspace.

## Run the bundle example

Run these commands from the repository root. Match `--flavor` to your machine entry.

```sh
dagger -m ./examples/native-mac api call --flavor=native-demo identity
dagger -m ./examples/native-mac api call --flavor=native-demo identity
```

Both calls print `Darwin arm64` and the macOS version for the sample configuration. Each call runs on the Mac and prints a new UUID.

```sh
result_dir=$(mktemp -d)
fixtures=./examples/native-mac/fixtures

dagger -m ./examples/native-mac api call --flavor=native-demo \
  --output="$result_dir/NativeInfo.bundle" bundle \
  --resources="$fixtures/resources" --info="$fixtures/Info.plist"

dagger -m ./examples/native-mac api call --flavor=native-demo \
  --output="$result_dir/validation.txt" validation-report \
  --resources="$fixtures/resources" --info="$fixtures/Info.plist"

file "$result_dir/NativeInfo.bundle/Contents/Info.plist"
cat "$result_dir/NativeInfo.bundle/Contents/Resources/hello.txt"
cat "$result_dir/validation.txt"
```

Expect a binary property list, the resource text, and `NativeInfo.bundle/Contents/Info.plist: OK`. Run the export again with the same inputs and revision to use cached actions. The Engine can return cached actions without a new lease.

Module functions can call `Dagger.mac(...)` directly. The engine checks the selected Mac environments before it reuses a module result. Parent functions inherit their children's selections. Modules can choose multiple Macs and use the default function cache policy.

Pinned base actions store their output and stdout in a Dagger directory snapshot. An Engine with remote caching enabled can import that snapshot. A matching CLI provider must still resolve the same environment ID. A cache hit needs no SSH connection or running VM. Secret inputs, exclusive tenants, and `noCache` bypass persistent action reuse. By default Lume keeps prepared snapshots for the active CLI session. To reuse a prepared Lume state across sessions, set `cacheSystemSnapshots = true` on a pinned base and give each `withSystemExec` step a `cacheKey` that identifies its external inputs. Change the key when any input changes. The SSH pool resets the machine, replays preparation, and verifies the selected toolchain.

Keep credentials out of reusable prepared snapshots. The provider can delete cached snapshots after 30 days without use. If a snapshot disappears, preparation produces a new state ID. Actions that use the new ID run again.

Declare every changed path that a later command uses. A missing declared output deletes the old path. Workspace transfers preserve ordinary modes, modification times, symlink targets, hard links, and supported extended attributes. The engine filters ownership, ACLs, and privileged mode bits. Leave temporary disk space for both the input and output archives. Buildbarn uses a private content store. The default size is 4 GiB. Set `casSizeMiB` in the machine entry for larger builds. Set `timeoutSeconds` on `withExec` to change the 30-minute command timeout. The worker accepts up to two hours.

The trace shows Mac allocation, the Buildbarn cache lookup, transfers, queue time, and command time when the worker reports them. A fresh command reports user and system CPU time and the peak resident memory that Buildbarn measures. A cache hit has no new command resource readings. On exclusive actions, the worker also samples simulator services and their child processes outside the command tree. The trace reports sampled CPU time and the peak sum of their resident memory. A process that exits between samples can be missed.

## Open a terminal

Set `allowTerminal = true` in the trusted machine entry. Run these commands in an interactive terminal.

```sh
dagger -m core api call mac --flavor=native-demo terminal

dagger -m core api call mac --flavor=native-demo tenant \
  with-directory --path=src --directory=./examples/native-mac/fixtures \
  with-workdir --path=src terminal
```

The machine terminal opens a guest shell. The tenant terminal opens a copy of the current workspace at the selected working directory. Exiting discards changes to that copy. Secret variables are excluded from the interactive shell. An exclusive tenant that has used secrets cannot open a terminal or desktop on the same lease.

An exclusive tenant keeps its Mac for subsequent actions. A module can call `tenant.desktop()` and `tenant.terminal()` on the same exclusive tenant object. Both use its Mac. A separate CLI invocation starts another session. The Mac returns to the provider when the session ends.

## Select a Mac artifact in the shell

If your module exposes a Mac tenant named `dev`, open its workspace with `dagger shell dev`. List the available interactive shells or select an artifact by type:

```sh
dagger shell --list
dagger shell --mac-tenant=dev
dagger shell --mac=machine
```

The last example assumes the module exposes a Mac named `machine`. A Mac opens its guest shell. A Mac tenant opens its workspace with its configured environment and working directory. The Mac shell supports interactive use. The `--command`, `--copy`, and `--init` flags apply to container-based shells.

In the Artifacts API, filter a collection by `Mac` or `MacTenant`, then call `asMacs` or `asMacTenants`. Each conversion requires every selected item to have the requested type. An exclusive tenant keeps its original session and reservation.

## Inspect Mac reservations

Run these commands on the CLI host that provides the Macs:

```sh
dagger mac status
dagger mac status --watch
dagger mac status --json
```

The table shows managed VM allocations and configured SSH pool endpoints. For a busy Mac, use `dagger trace <TRACE>` to inspect the call holding it. A shared VM can show several traces. The active count comes from operation locks on shared VMs and reservation records on SSH Macs. An idle deadline shows how long a shared guest can stay warm.

Status reads the local provider records and checks SSH reservations with the configured login. It does not start a VM or acquire a lease. An unreachable endpoint appears as `unknown`. A stale record can outlive its VM. Older records and dedicated Lume records may lack an owner trace.

## Open the guest desktop

Enable Screen Sharing on the Mac or in the base VM. Grant access to the account you will use in the Screen Sharing client. The default registered Mac and the default Cua Mac use port 5900. For a Mac you configure with a machine entry, set `desktopPort = 5900` or specify the port that Screen Sharing uses. For Lume, stop the base VM after setup.

On a macOS CLI host, run:

```sh
dagger mac desktop
```

Use `--flavor=native-demo` to select a configured Mac flavor. The command reserves the Mac, starts a loopback tunnel, and opens Screen Sharing. For a managed Cua Mac or a registered default Mac with a saved desktop password, paste the password into Screen Sharing. The CLI clears its password from the clipboard after 90 seconds or when the command exits. The clipboard follows the host’s Universal Clipboard settings. Enter the guest account credentials for other Macs. Press Ctrl+C to close the tunnel and release the Mac.

To add a password to an existing registration, store the password for the user in the SSH endpoint in `desktop-password` in the registration directory. Give the file mode `0600`.

To use a different VNC client, start a tunnel and connect to the loopback port from the tunnel message.

```sh
dagger -m core api call mac --flavor=native-demo desktop up --random
```

## Build and test with Xcode

Install and select Xcode on the Mac. Complete its initial setup and install the simulator runtime you need. Set `xcodeVersion` and `xcodeBuild` in its machine entry to match `xcodebuild -version`. Change the entry's `revision` to identify the new environment.

The [Xcode module](xcode/main.dang) uses the project or workspace, shared scheme, and chosen destination. The scheme defines the tests. Use this example with projects that can run without signing credentials. Keep the `.xctestrun` file with its build products. Use a compatible Mac and destination for all test calls.

```sh
source_dir=/absolute/path/to/xcode/source
xcode_version=16.4
destination='platform=macOS'
result_dir=$(mktemp -d)
products_dir="$result_dir/Products"

dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  --output="$products_dir" build-for-testing \
  --source="$source_dir" --project=Example.xcodeproj --scheme=Example \
  --destination="$destination"

find "$products_dir" -name '*.xctestrun'
```

Set `xctestrun` to the file path relative to `Products`. To build the project without compiling its tests, use `build` with the same source arguments.

```sh
xctestrun=Example.xctestrun

dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  --output="$result_dir/tests.json" enumerate-tests \
  --products="$products_dir" --xctestrun="$xctestrun" --destination="$destination"

dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  --output="$result_dir/Tests.xcresult" test \
  --products="$products_dir" --xctestrun="$xctestrun" --destination="$destination" \
  --only-testing=ExampleTests/SampleTests
```

Use test identifiers from `tests.json`. Repeat `test` with different identifiers to run more batches from the same products. Omit `--only-testing` to run all tests. Each test batch asks for exclusive use of the Mac and skips the cache. The `test` function fails the call if a test fails. Use `test-run` to retain diagnostics from either outcome. Export its `artifacts` directory to get the exit code, build log, and any result bundle Xcode wrote. With Xcode 16 or newer, `cases` exposes individual test identifiers and outcomes as a Dagger collection. Its `passed` check reports failures for a selected test. [Apple's Xcode command-line testing guide](https://developer.apple.com/library/archive/technotes/tn2339/_index.html)

```sh
dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  --output="$result_dir/report" test-run \
  --products="$products_dir" --xctestrun="$xctestrun" --destination="$destination" artifacts
cat "$result_dir/report/exit-code"
open "$result_dir/report/Tests.xcresult"

dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  read-test-run --artifacts="$result_dir/report" cases keys
```

## Run the release SDK provisioning tests

From the repository root, run the same Go, Python, Node, and Bun tests as the publish workflow. Select a prepared Mac with Go, uv, Node 22, Yarn, and Bun on its command search path. Supply the CLI archive for that Mac's architecture, the checksums file from the same publish, and the matching engine.

```sh
dagger -m ./.dagger/modules/mac-sdk-provision api call run \
  --source=. --flavor=release-tests --arch=x86_64 \
  --cli-url="$CLI_ARCHIVE_URL" --checksums-url="$CHECKSUMS_URL" \
  --runner-host="docker-image://$ENGINE_IMAGE"
```

The Intel publish job uses its disposable GitHub Mac as the SSH worker. An SSH pool can run the same module from another CLI host. Use `--tool-path` for tool directories on the Mac. To test SDK download and connection against an existing engine, use a `tcp://` endpoint reachable from the Mac. The image case also exercises engine provisioning and requires a Docker daemon on the worker.
