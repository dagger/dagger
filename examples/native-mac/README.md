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

Eligible `withExec` commands can share a running VM from the same base image or saved snapshot. `withSystemExec` uses a private VM. Subsequent commands can restore the saved snapshot. `sync` forces evaluation. A `terminal` opens in the configured container working directory and discards interactive edits on exit.

## Use a remote VM host

Use a physical Apple silicon Mac with macOS 14 or later. Enable Remote Login for the account that will run the VM provider. Install the matching Dagger CLI so that account can run `dagger` over noninteractive SSH. The account needs space in its cache directory for the runtime and VM image. [Apple Remote Login guide](https://support.apple.com/guide/mac-help/allow-a-remote-computer-to-access-your-mac-mchlp1066/mac)

On the client, configure the `studio` SSH alias. Verify the Mac host key through a trusted source, then record it in the client's known hosts file. Dagger uses SSH batch mode with strict host key checking. If the client cannot get the key passphrase from its keychain, use `ssh-add` in an interactive session to load the key into a local SSH agent. Run Dagger with `SSH_AUTH_SOCK` set to that agent's socket. [OpenSSH configuration](https://man.openbsd.org/ssh_config) and [ssh-add manual](https://man.openbsd.org/ssh-add)

Check that the client can run the matching CLI without a prompt. The first command prints only the remote CLI version details. The provider uses standard output to carry its protocol, so shell startup must keep standard output quiet for noninteractive commands.

```sh
ssh -T -oBatchMode=yes -oStrictHostKeyChecking=yes -oForwardAgent=no \
  -oClearAllForwardings=yes -oPermitLocalCommand=no studio dagger version

export DAGGER_MAC_HOST=studio
dagger -m core api call mac with-exec --args=/usr/bin/uname,-sm stdout
dagger -m core api call mac terminal
```

Run `terminal` from an interactive terminal on the client. Startup shows the current stage and reports download progress when the VM runtime provides it. Only `desktop` needs Screen Sharing in the managed VM. The `with-exec` command checks VM startup and should print `Darwin arm64`. The remote CLI downloads the VM image and manages its VMs. It creates and verifies separate SSH credentials for each managed VM. If you use a custom VM entry, set `allowTerminal = true` in that entry on the remote host to permit a terminal.

## Manage VM reservations

Run these commands with the same `DAGGER_MAC_HOST` setting as the Mac commands. With no setting, they use the local Mac host.

```sh
dagger machine ps
dagger machine inspect NAME
dagger machine capacity
dagger machine stop NAME
```

Use the name in the VM column of `dagger machine ps` in place of `NAME`. Add `--watch` to `ps` to refresh the table. The `dagger mac status` and `dagger mac ps` aliases still work. Add `--json` to `ps`, `inspect`, or `capacity` to get JSON. When a reservation shows an owner trace ID, run `dagger trace ID` to see the owning call.

After the last successful command, Dagger keeps a shared Mac VM idle for 30 seconds. A compatible command in the same session can reuse it. `dagger machine ps` shows `idle-grace` during this interval. Dagger can stop the VM sooner if it needs the slot. Closing the last owning session stops the VM.

To change the interval, set `idleGracePeriod` in the Dagger user configuration on the VM host. Use `0s` for immediate shutdown.

```toml
[mac]
idleGracePeriod = "1m"
```

Capacity reports the VM limit, observed running VMs, and waiting requests when these counts are available. A dash indicates an unknown count. `dagger machine stop` stops Dagger-managed VMs. It blocks new work and waits for active work to finish. Use `--force` if it is necessary to interrupt active work.

Run `dagger trace ID -vvvv` to inspect a slow command. Under `withExec`, `Acquire Mac worker` shows the VM name, whether Dagger started or reused it, and the slot number. A slot lets one command run at a time. Look for `Boot Mac VM` on a cold start. Compare `Prepare Mac workspace`, `Run Mac command`, and `Save Mac workspace` to see where the time went. Preparation and save times below 250 ms are hidden. File transfers have separate spans.

## Copy files and open the desktop

Relative paths start in the container working directory. Absolute paths start in the VM filesystem root. Files that you stage outside the workspace remain visible in the VM.

```sh
dagger -m core api call mac \
  with-file --path=/Users/dagger/Desktop/hello.txt --file=./examples/native-mac/fixtures/resources/hello.txt \
  desktop up --random
```

The desktop is a Dagger VNC Service. On a remote Mac host, viewers use the existing provider SSH connection. TCP forwarding can stay disabled in that host’s SSH server.

A desktop request enables Screen Sharing inside a private VM from the default managed provider. On a local macOS client, `dagger mac desktop` opens Screen Sharing for a default MacContainer. A managed VM uses the generated account credentials. The CLI copies the password to the clipboard for up to 90 seconds when the desktop helper supplies it.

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

## Compile two Go packages in parallel

Use an Apple silicon Mac provider. Each compile command gets its own workspace with the Go compiler and one source file. The commands can run in parallel on a shared Mac VM. Each command returns one package archive. Dagger prepares and caches the Go runtime archives in a separate workspace. The link command reads the runtime archives and both package archives, then returns the executable.

Run these commands from the repository root on an Apple silicon Mac.

```sh
work=$(mktemp -d)
cp -R ./examples/native-mac/fixtures/go-app "$work/source"

dagger -m ./examples/native-mac api call --output="$work/app" go-build --source="$work/source"
"$work/app"

sed -i '' 's/"Hello"/"Welcome"/' "$work/source/first/first.go"
dagger -m ./examples/native-mac api call --output="$work/app" go-build --source="$work/source"
"$work/app"
```

The first run prints `Hello Mac`. The second run prints `Welcome Mac`. Dagger reuses the second package archive and runs the first compilation and the link again.

## Reach two services from a Mac command

Run this command from the repository root.

```sh
dagger -m ./examples/native-mac api call service-bindings
```

The example binds two Linux HTTP services to one Mac command. Both services listen on TCP port 4242. The provider allocates a VM port for each binding. `withServiceEndpointVariable` gives each URL to the command. The command verifies that each VM port differs from 4242 and from the other VM port. It prints each URL with the response it received.

## Run iOS checks

For automatic Xcode and simulator setup, use the [Xcode module and Counter sample](https://github.com/dagger/apple/tree/xcode-dev/xcode#try-the-sample-app). A plain `mac()` skips Xcode. To install and check a specific version on a managed VM, run this command in a terminal on the VM host.

```sh
dagger --progress=tty -m core api call mac --xcode-version=16.4 \
  with-exec --args=/usr/bin/xcodebuild,-version stdout
```

When prompted, review the Xcode license. If Dagger opens Apple Developer, sign in and find **Xcode 16.4** with the hammer icon. Select **View Details**. Save `Xcode_16.4.xip` in `~/Downloads`. Dagger detects the file and continues.

The local [Counter app](fixtures/ios) has four UI tests. Its shared Xcode scheme selects [one test plan](fixtures/ios/Counter.xctestplan). Each test saves a screenshot.

This local example uses [host-supplied installers](../../docs/design/native-macos.md#use-local-installers) for Xcode 16.4 and the iOS simulator runtime. The [example settings](fixtures/ios/dagger.toml) select macOS 15 and Xcode 16.4. Run these commands from the repository root.

```sh
cd examples/native-mac/fixtures/ios
dagger check
dagger api call batches get --key=1 identifiers
dagger -i check --xcode-batch=1
```

Dagger runs `xcodebuild build-for-testing` once. It caches the build products and asks Xcode to [list the tests](https://developer.apple.com/documentation/xcode-release-notes/xcode-15-release-notes). It sorts the identifiers and divides them into two batches. Each batch runs `test-without-building` on a new iPhone simulator. Batches run in parallel when the provider has capacity. A second check can reuse the build products. It always runs the selected tests again.

A failed batch fails the check. With `-i`, inspect `products/` and `report/` in the shell before you exit. The VM discards the files when the shell closes.

### Save the results

Run the tests with `reports` to keep the files, even when a test fails. This command starts a new run. It returns one directory per batch. Use `dagger check` for a failing exit status.

```sh
results=$(mktemp -d)
dagger api call reports --output="$results"
cat "$results"/*/cases.jsonl
dagger api call read-test-run --artifacts="$results/1" cases keys
open "$results/1/Tests.xcresult"
```

Each report includes `exit-code` and `xcodebuild.log`. When Xcode writes a result bundle, the runner keeps it and uses [xcresulttool](https://keith.github.io/xcode-man-pages/xcresulttool.1.html) to extract test outcomes and attachments. Each line of `cases.jsonl` contains the test identifier followed by all its outcomes. Use `attachments/manifest.json` to find the screenshot for a test. Check `xcresulttool.log` if extraction fails.

### Use your own project

Install the [Xcode module](xcode) as `xcode` in your project. Set `xcodeVersion` to a version available from your provider. Run `dagger check --xcode` from the directory that contains your project or workspace. Commit the shared scheme and its test plan.

The module prefers a single workspace over a project. If there are several choices, set `project` to the relative path of the `.xcworkspace` or `.xcodeproj` and `scheme` to the shared scheme name. Set `testPlan` to select a plan by name without the extension. Set `parallelism` to change the maximum number of batches. These optional settings belong in `[modules.xcode.settings]`. The simulator runner selects an iPhone from the latest available iOS runtime. It requires Xcode 16 or later.

## Call individual Xcode operations

Run these commands from the repository root. For a VM with Xcode already installed, set `xcodeVersion` and `xcodeBuild` in its VM entry to match `xcodebuild -version`. Change its `revision` when you change the environment.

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
