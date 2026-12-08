# Mac client provisioning

The Go, Python, Node, and Bun tests each download the published CLI, verify its checksum, and start an engine on Docker from macOS 15 on Apple silicon. Run them from the repository root with a Mac-capable Dagger CLI and engine.

```sh
go test -count=1 -timeout=90m ./e2e/mac
dagger --env=release check --go-package=e2e/mac
```

To run only Node, add `-run '^TestNodeProvision$'` before the Go package or add `--go-test=TestNodeProvision` to the Dagger command. To test local binaries, set `_EXPERIMENTAL_DAGGER_CLI_BIN` to the absolute CLI path and `DAGGER_ENGINE` to the matching engine.

The tests run in parallel and can share one VM. Dagger caches the Go test binary, the Python dependencies, and the Yarn dependencies shared by Node and Bun. The release workflow forces a fresh provisioning run on every attempt. A local Dagger check can reuse the outer Go test result. Use the direct Go command above to check a new publication at the same URL.

By default, all four clients share a disposable Docker 28.5.1 service from the pinned `dagger.io/docker` module. Direct Go tests resolve `dag://e2e-mac/disposableDocker`. The release check binds the service to the Go test runner. Dagger caches the engine image archive by digest. A fresh daemon imports it once. Each test verifies and removes its own engine container.

| Release module setting | Direct Go test environment variable | Default |
| --- | --- | --- |
| `version` | `DAGGER_TEST_MAC_VERSION` | `head` |
| `release-base` | `DAGGER_TEST_MAC_RELEASE_BASE` | `https://dl.dagger.io/dagger` |
| `engine-image` | `DAGGER_TEST_MAC_ENGINE_IMAGE` | Published engine image for the selected version |
| `engine` | `DAGGER_TEST_MAC_DOCKER_HOST` | Disposable Docker daemon |

The `engine` setting takes the Dagger address of a Service that exposes TCP port 2375. The Go environment variable takes a hostname reachable from the test process on that port.

Set a release value with `dagger --env=release module settings e2e-mac version vX.Y.Z`. The publish workflow supplies the version, download location, and engine image. Set the repository variable `MAC_PROVISION_RUNNER` to a runner label with a configured Mac provider.
