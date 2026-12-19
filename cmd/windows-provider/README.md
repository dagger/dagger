# Windows execution preview

Use `windows(exclusive: true)` to run a command sequence alone in a disposable Windows VM.

| Request | VM | Account |
|---|---|---|
| `windows().withExec(...)` | Reusable | New standard user per sequence |
| `windows(exclusive: true).withExec(...)` | Private | New standard user |
| `withSystemExec(...)` anywhere in the sequence | Private | Administrator for that command only |

The provider checks the account before each command. It denies system commands by default. Only use this preview for mutually trusted builds. A standard user can still leave state outside the workspace.

## Start the provider

Use an x64 Linux host with Docker, KVM and Go 1.27. Supply a Windows disk that you can use for two concurrent VMs. The provider checks activation at boot. It does not request a product key.

The disk must have the Cua guest agent (`cua-spacesd`) running as an elevated local administrator and 64-bit Windows PowerShell 5.1 with the LocalAccounts module. We tested Windows Server 2022. Use a clean image without personal credentials.

From the repository root, set `DISK` to the absolute path of the QCOW2 disk. Run the following commands on the VM host.

```sh
./cmd/windows-provider/build.sh
mkdir -m 700 -p "$HOME/.dagger-windows"
docker run --rm --init --network none --device /dev/kvm \
  --user "$(id -u):$(id -g)" --group-add "$(stat -c %g /dev/kvm)" \
  -e HOME=/tmp -v "$DISK:/base.qcow2:ro" \
  -v "$HOME/.dagger-windows:/run/provider" dagger-windows-provider
```

To permit administrator commands in the guest, append `-allow-system` to the last line. This grants that access to every client that can use the socket. Keep the provider running during the build.

## Run a command

Use the CLI and engine built from the same Windows branch. In another terminal on the VM host, run the following query.

```sh
dagger --windows-provider "unix://$HOME/.dagger-windows/windows.sock" -m core api query <<'GRAPHQL'
{
  windows(exclusive: true) {
    withExec(args: ["whoami.exe"]) {
      stdout
    }
  }
}
GRAPHQL
```

In a standalone Go client, use the generated core package.

```go
import dag "dagger.io/dagger/core"

// In a function with a context named ctx
out, err := dag.Windows(dag.WindowsOpts{Exclusive: true}).
    WithExec([]string{"whoami.exe"}).
    Stdout(ctx)
```

## Limits

- Configure the provider on the client that runs the query. Nested modules do not inherit it. The host-providers service does not expose it.
- Only the final command returns standard output. If it exceeds 1 MiB, the sequence fails.
- The provider uses Cua and QEMU. Guest networking is off. The prototype runs commands directly in the guest. It does not use the Buildbarn benchmark runner.
- Reading `stdout` runs the whole sequence from the start. Commands in one sequence share a workspace. There is no file export or VM snapshot between evaluations.
- The provider runs one reusable VM and at most one private VM at a time. It discards a private VM after use. A failed command also discards the reusable VM if it ran there.
- The live test needs an offline provider with `-allow-system`. Set `DAGGER_TEST_WINDOWS_SOCKET` to the socket path and run `go test ./core/schema -run '^TestWindowsContainerLive$' -count=1 -v` on Linux.
