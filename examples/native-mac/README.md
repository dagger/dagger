# Native macOS example

The Dang module builds a resource bundle using macOS tools and checks service access from the Mac VM. Its Xcode module builds Apple projects and returns test artifacts.

## Run a command

Use a Dagger CLI and Engine built from this branch. On an Apple silicon Mac, the managed VM provider uses a headless VM. It downloads the runtime and base image on first use. The Sequoia base transfer is 18.42 GiB. Local use requires no prepared VM or configuration file.

```sh
dagger -m core api call mac with-exec --args=/usr/bin/uname,-sm stdout
dagger -m core api call mac terminal
```

`mac()` returns a `MacContainer`. Use `withExec` to run as the VM build user and keep changes to the workspace. Use `withSystemExec` to run as root and keep changes to both the workspace and VM state. The provider must permit root. Use `withExec` for commands that use `withSecretVariable`.

Create a system directory, then read its owner as the workspace user. The result is `root`.

```sh
dagger -m core api call mac \
  with-system-exec --args=/usr/bin/install,-d,-m,0755,/Library/Caches/io.dagger.demo \
  with-exec --args=/usr/bin/stat,-f,%Su,/Library/Caches/io.dagger.demo stdout
```

Eligible `withExec` commands can share a running VM from the same base image or saved snapshot. `withSystemExec` uses a private VM. Subsequent commands can restore the saved snapshot. The trace reports allocation, transfer and execution. `sync` forces evaluation. A `terminal` opens in the configured container working directory and discards interactive edits on exit.

## Use a remote VM host

Install the matching Dagger CLI in the noninteractive SSH command path on an Apple silicon Mac. Its login account must be able to run the VM provider. Configure the SSH alias and verify its host key in OpenSSH before use. Run this on the client:

```sh
export DAGGER_MAC_HOST=studio
dagger -m core api call mac terminal
dagger machine ps --watch
```

SSH starts the remote CLI allocator. The remote host downloads the VM image and manages its VMs. An SSH endpoint from the earlier bare-metal prototype needs enrollment as a VM host.

## Manage VM reservations

Run these commands with the same `DAGGER_MAC_HOST` setting as the Mac commands. With no setting, they use the local Mac host.

```sh
dagger machine ps
dagger machine inspect NAME
dagger machine capacity
dagger machine stop NAME
```

Use the name in the VM column of `dagger machine ps` in place of `NAME`. Add `--watch` to `ps` to refresh the table. The `dagger mac status` and `dagger mac ps` aliases still work. Add `--json` to `ps`, `inspect`, or `capacity` to get JSON. When a reservation shows an owner trace ID, run `dagger trace ID` to see the owning call.

Capacity reports the VM limit, observed running VMs, and waiting requests when these counts are available. A dash indicates an unknown count. `dagger machine stop` stops Dagger-managed VMs. It blocks new work and waits for active work to finish. Use `--force` if it is necessary to interrupt active work.

## Copy files and open the desktop

Relative paths start in the container working directory. Absolute paths start in the VM filesystem root. Files that you stage outside the workspace remain visible in the VM.

```sh
dagger -m core api call mac \
  with-file --path=/Users/dagger/Desktop/hello.txt --file=./examples/native-mac/fixtures/resources/hello.txt \
  desktop up --random
```

The desktop is a Dagger VNC Service. On a local macOS client, `dagger mac desktop` opens Screen Sharing for a default MacContainer. A managed VM uses the generated account credentials. The CLI copies the password to the clipboard for up to 90 seconds when the desktop helper supplies it.

## Open a module artifact

If the module exports a MacContainer named `dev`, open its native shell:

```sh
dagger shell --list
dagger shell dev
dagger shell --mac-container=dev
```

The Artifacts API exposes `asMacContainers`.

## Run the bundle example

Run these commands from the repository root.

```sh
dagger -m ./examples/native-mac api call identity
dagger -m ./examples/native-mac api call identity
```

Both calls print `Darwin arm64` and the macOS version for the sample configuration. Each call runs in a Mac VM and prints a new UUID.

```sh
result_dir=$(mktemp -d)
fixtures=./examples/native-mac/fixtures

dagger -m ./examples/native-mac api call \
  --output="$result_dir/NativeInfo.bundle" bundle \
  --resources="$fixtures/resources" --info="$fixtures/Info.plist"

dagger -m ./examples/native-mac api call \
  --output="$result_dir/validation.txt" validation-report \
  --resources="$fixtures/resources" --info="$fixtures/Info.plist"

file "$result_dir/NativeInfo.bundle/Contents/Info.plist"
cat "$result_dir/NativeInfo.bundle/Contents/Resources/hello.txt"
cat "$result_dir/validation.txt"
```

Expect a binary property list, the resource text, and a successful validation report.

## Reach two services from a Mac command

Run this command from the repository root.

```sh
dagger -m ./examples/native-mac api call service-bindings
```

The example binds two Linux HTTP services to one Mac command. Both services listen on TCP port 4242. The provider allocates a VM port for each binding. `withServiceEndpointVariable` gives each URL to the command. The command verifies that each VM port differs from 4242 and from the other VM port. It prints each URL with the response it received.

## Build and test with Xcode

Install and select Xcode in the base VM image. Complete its initial setup and install the simulator runtime you need. Set `xcodeVersion` and `xcodeBuild` in its VM entry to match `xcodebuild -version`. Change the entry's `revision` to identify the new environment.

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

Use test identifiers from `tests.json`. Repeat `test` with different identifiers to run more batches from the same products. Omit `--only-testing` to run all tests. Each test batch skips the cache and discards VM state changes. Eligible batches can share a VM. The `test` function fails the call if a test fails. Use `test-run` to retain diagnostics from either outcome. Export its `artifacts` directory to get the exit code, build log, and any result bundle Xcode wrote. With Xcode 16 or newer, `cases` exposes individual test identifiers and outcomes as a Dagger collection. Its `passed` check reports failures for a selected test. [Apple's Xcode command-line testing guide](https://developer.apple.com/library/archive/technotes/tn2339/_index.html)

```sh
dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  --output="$result_dir/report" test-run \
  --products="$products_dir" --xctestrun="$xctestrun" --destination="$destination" artifacts
cat "$result_dir/report/exit-code"
open "$result_dir/report/Tests.xcresult"

dagger -m ./examples/native-mac/xcode api call --xcode-version="$xcode_version" \
  read-test-run --artifacts="$result_dir/report" cases keys
```

## Run the release client tests

The [client provisioning PR](https://github.com/dagger/dagger/pull/15341) contains the Go, Python, Node, and Bun tests. From that branch, run all four in parallel with the release environment.

```sh
dagger --env=release check --go-package=e2e/mac
```
