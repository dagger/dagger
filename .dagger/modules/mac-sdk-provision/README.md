# Test SDK provisioning on macOS

Run the Go, Python, Node, and Bun provisioning tests from the repository root. Use a CLI and engine with the MacContainer API. Set `TEST_ENGINE` to an engine URL reachable from the guest.

```sh
dagger -m mac-sdk-provision api call test --runner-host="$TEST_ENGINE"
```

One macOS 15 Apple silicon guest runs all four suites. Each SDK downloads the Darwin CLI, verifies its published checksum, and opens a real engine session. The default CLI comes from main. Use `--version` for a main commit SHA or release tag.

## Release job

Set the repository variable `MAC_PROVISION_RUNNER` to the label of an ephemeral runner with a Mac-capable CLI, engine, and provider. Give each job its own disposable Linux Docker daemon reachable from the guest with mutual TLS. Set the runner environment variable `MAC_PROVISION_CONTEXT_FILE` to an absolute path outside the checkout containing the base64-encoded Docker context export. Only the runner account should be able to read it.

The published CLI uses that context to start the release engine image. The runner removes the daemon and its credentials when the job ends. The hosted Intel job stays active.
