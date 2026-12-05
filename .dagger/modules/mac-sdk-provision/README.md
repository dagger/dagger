# Test SDK provisioning on macOS

From the repository root, use a CLI and engine with the MacContainer API. This example tests the Go SDK against the published main CLI and an engine reachable from the guest.

```sh
dagger -m mac-sdk-provision api call test --sdk=go --runner-host="$TEST_ENGINE"
```

Use `--sdk=python` for pytest or `--sdk=typescript` for both Node and Bun. Each call starts with a clean home directory in macOS 15. The SDK downloads the CLI and checks its checksum. The tests open real SDK sessions. Set `--artifacts` to the directory containing the archive and `checksums.txt`, and `--version` to the version in the archive name.

The release job passes the exact published engine image. To enable the Apple silicon job, set the repository variable `MAC_PROVISION_RUNNER` to the label of a runner with a matching Dagger CLI, engine, and Mac provider. Set the Actions secret `MAC_PROVISION_DOCKER_CONTEXT` to a base64-encoded Docker context export for a dedicated, disposable Linux daemon reachable from the guest. Use TLS client authentication. The published CLI starts privileged engine containers on that daemon. The job runs one SDK at a time. The hosted Intel job continues to run.
