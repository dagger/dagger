# Test client provisioning on macOS

The `release` workspace environment exposes four Dagger checks, `go`, `python`, `node`, and `bun`. Each check runs one client test suite in its own macOS 15 Apple silicon workspace. Compatible checks can share a guest VM. The client downloads the published macOS CLI, checks its checksum, and opens a Dagger engine session. Node and Bun run the same TypeScript tests with different runtimes.

Use a CLI and engine that support `MacContainer.withServiceBinding` and `MacContainer.withServiceEndpointVariable`. From the repository root, list the checks and run one check.

```sh
dagger --env release check --module mac-client-provision --list
dagger --env release check --module mac-client-provision --name node
```

Run all four checks in parallel with `dagger --env release check mac-client-provision`. The private Docker-in-Docker service from `dagger.io/docker` starts the published Dagger engine image. By default, the module uses the CLI and engine image from main. Set `version` to test a specific release tag or commit SHA. Set `engine-image` to select a different Dagger engine image.

For local tests with the native macOS prototype checkout at `../dagger` and its engine listening on port 1234, run this command from the repository root.

```sh
../dagger/bin/dagger --engine=tcp://localhost:1234 check --env release mac-client-provision
```

Use the matching prototype CLI because it connects the engine to the Mac provider on the host. The clients in the guest provision the published CLI.

To use a different Docker daemon, supply the optional `engine` argument as a `Service`. The service must expose the Docker API on TCP port 2375. Each Mac command gets its `DOCKER_HOST` value from the guest endpoint for this binding. Use a dedicated daemon because the published CLI manages Dagger engine containers on it.

## Release job

Set the repository variable `MAC_PROVISION_RUNNER` to the label of an ephemeral runner with a Mac-capable CLI, engine, and provider. The release job supplies the published Dagger engine image and runs all four checks in one Dagger session.
