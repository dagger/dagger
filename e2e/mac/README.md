# Mac client provisioning tests

Go, Python, Node, and Bun each download the published CLI, verify its checksum, and open an engine session from macOS 15 on Apple silicon. The four Go tests run in parallel. They require a Mac-capable Dagger CLI and engine. The Mac provider can run locally or on the SSH host selected by the CLI.

From the repository root, run the tests directly or through the release workspace.

```sh
go test -count=1 -timeout=90m ./e2e/mac
dagger --env=release check --go-package=e2e/mac
```

When testing a local Dagger build, set `_EXPERIMENTAL_DAGGER_CLI_BIN` to the absolute path of the Mac-capable CLI and `DAGGER_ENGINE` to its matching engine. The Go tests share one provider session so their workspaces can use one guest VM.

Select one test with `go test -count=1 -timeout=90m -run '^TestNodeProvision$' ./e2e/mac` or `dagger --env=release check --go-package=e2e/mac --go-test=TestNodeProvision`. Use `-count=1` to test the current publication even when its URL has not changed. A cold image download can take longer than the default Go test timeout. The release workflow gives each attempt a fresh test input.

The four tests share one disposable Docker service from the official `dagger.io/docker` module. To supply a service on TCP port 2375, set the release module's `engine` setting to its Dagger address. For direct Go tests, set `DAGGER_TEST_MAC_DOCKER_HOST` to a hostname reachable from the test process.

Dagger resolves the engine image for the Docker server's platform and caches the archive by digest. A fresh Docker service imports the archive once. A service that already has the image skips the import. Each published CLI starts its own engine container. The test checks the running image and removes that container on exit.

Mac preparation runs while Dagger prepares the image. The Go build, Python dependency installation, and shared Node and Bun dependency installation are separate cacheable operations. The final provisioning tests run on each invocation.

| Release module setting | Direct Go test environment variable | Default |
| --- | --- | --- |
| `version` | `DAGGER_TEST_MAC_VERSION` | `head` |
| `release-base` | `DAGGER_TEST_MAC_RELEASE_BASE` | `https://dl.dagger.io/dagger` |
| `engine-image` | `DAGGER_TEST_MAC_ENGINE_IMAGE` | Published engine image for the selected version |

Set a release value with `dagger --env=release module settings e2e-mac version vX.Y.Z`. The release workflow supplies the published version, download location, and engine image. Set the repository variable `MAC_PROVISION_RUNNER` to the label of a runner with a configured Mac provider.

The release environment installs the official Go runner as `go`. Its test setting selects the root Go module. Use `--go-package=e2e/mac` to limit the release run to this package. The default environment keeps its existing Go module selection.
