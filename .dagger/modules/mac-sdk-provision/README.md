# Test SDK provisioning on macOS

The `release` workspace environment exposes four Dagger checks, `go`, `python`, `node`, and `bun`. The default workspace environment omits these checks. Each check runs one SDK suite in a fresh macOS 15 Apple silicon guest. The SDK downloads the Darwin CLI, verifies its published checksum, and opens a real engine session. Node and Bun run the same TypeScript tests under different runtimes.

From the repository root, list the checks, set the engine URL that the **guest** can reach, and run one check.

```sh
dagger --env release check --module mac-sdk-provision --list
dagger --env release module settings --global mac-sdk-provision runner-host "$TEST_ENGINE"
dagger --env release check --module mac-sdk-provision --name node
```

Use a CLI and engine with the MacContainer API. The `--global` setting is local to your account and keyed to this workspace. To run all four checks with one free guest slot, use `dagger --env release check --module mac-sdk-provision --parallel 1`. The default CLI comes from main. Set the module's `version` to select a main commit SHA or release tag.

## Release job

Set the repository variable `MAC_PROVISION_RUNNER` to the label of an ephemeral runner with a Mac-capable CLI, engine, and provider. Give each job its own disposable Linux Docker daemon reachable from the guest with mutual TLS. Set the runner environment variable `MAC_PROVISION_CONTEXT_FILE` to an absolute path outside the checkout containing the base64-encoded Docker context export. Only the runner account should be able to read it.

The release workflow schedules one job per suite. Jobs run in parallel as Mac runners become available. Each runner needs a free Mac guest slot. The published CLI uses the runner's Docker context to start the release engine image. The runner removes the daemon and its credentials when the job ends. The hosted Intel job stays active.
