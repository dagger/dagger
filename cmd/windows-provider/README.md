# Windows execution preview

Use `windows(exclusive: true)` to run a command sequence alone in a disposable Windows VM.

| Request | VM | Account |
| --- | --- | --- |
| `windows().withExec(...)` | Reusable | New standard user per sequence |
| `windows(exclusive: true).withExec(...)` | Private | New standard user |
| A bound service, terminal or nested Dagger session | Private | Standard user by default |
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

## Test the VM host

In a second terminal, set `DAGGER_ENGINE` to the preview engine. Use the preview CLI on the VM host. The CLI detects `~/.dagger-windows/windows.sock` in a private directory. Run the local test.

```sh
dagger windows setup
```

## Share with CI

Use one trusted engine for the VM host and CI. Replace the project and branch in this example.

```sh
dagger -m core share host-providers --only-endpoint windows \
  --allow gitlab://gitlab.com/acme/app@main
```

Leave the command running. Copy the printed token settings to the CI job. Set `WINDOWS_PROVIDER` to the address after `--windows-provider`. Run this in CI.

```sh
dagger --windows-provider "$WINDOWS_PROVIDER" check
```

Modules inherit the selected provider. Sharing exposes only the local provider. A configured remote provider stays private.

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

In a Go module, use the generated core package. This example sends a file to Windows and returns the result as a Dagger file.

```go
import dag "dagger.io/dagger/core"

// In a function with a context named ctx
result := dag.Windows(dag.WindowsOpts{Exclusive: true}).
    WithWorkdir("src").
    WithFile("input.txt", input).
    WithEnvVariable("TARGET", "result.txt").
    WithExec([]string{"cmd.exe", "/c", "type input.txt > %TARGET%"}).
    File("result.txt")
```

## Connect to a service

Bind a Dagger service to a name. This example uses a service that listens on TCP port 8080.

```go
out, err := dag.Windows().
    WithServiceBinding("api", api).
    WithExec([]string{"powershell.exe", "-NoProfile", "-Command",
        `(New-Object Net.WebClient).DownloadString("http://api:8080/health")`}).
    Stdout(ctx)
```

Use `withServiceEndpointVariable` if a tool needs an address in an environment variable. For a new request to a live service, set `noCache: true` on the command.

## Open a terminal

Run this query from an interactive client.

```graphql
{
  windows {
    terminal(cmd: ["powershell.exe", "-NoProfile"]) { id }
  }
}
```

The terminal opens a private VM with a copy of the workspace. It keeps the service bindings and omits secret variables. Dagger discards your edits when you exit.

Set `experimentalPrivilegedNesting: true` on `withExec`, `withSystemExec` or `terminal` to give that command the Windows CLI and access to the parent Dagger session. Only use this option for trusted commands.

## Limits

- Use paths relative to the workspace. Transfer regular files and directories only. Each transfer has a 512 MiB limit, including archive headers.
- Only the final command returns standard output. If it exceeds 1 MiB, the sequence fails.
- The provider uses Cua and QEMU. The provider has no external network. The relay connects only to bound TCP services and the optional Dagger session. The prototype runs commands directly in the guest. It does not use the Buildbarn benchmark runner.
- Commands in one sequence share a workspace. `stdout`, `file`, `directory` and `sync` use the same result in the client session. Set `noCache: true` to request a fresh run. There is no persistent VM snapshot.
- The provider runs one reusable VM and at most one private VM at a time. It discards a private VM after use. A failed command also discards the reusable VM if it ran there.
- To test services, terminal output and nested client registration, set `DAGGER_TEST_WINDOWS_SOCKET` and run `go test ./cmd/windows-provider -run TestWindowsRelayLive -count=1 -v` on Linux.
- The workspace test needs an offline provider with `-allow-system`. Set `DAGGER_TEST_WINDOWS_SOCKET` to the socket path and run `go test ./core/schema -run '^TestWindows(Container|Workspace)Live$' -count=1 -v` on Linux.
