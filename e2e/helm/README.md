# Helm E2E Tests

End-to-end tests for Dagger's Helm chart. The K3S test here installs the chart into an ephemeral cluster and verifies Dagger connectivity through the installed engine, with a CLI built from the repository. The tests that only render or package `helm/dagger` are in [`../helm-chart`](../helm-chart), a module of its own, so that a change to what the CLI is built from doesn't run them.

## How to run

```sh
cd e2e/helm
go test
```

The chart-only tests:

```sh
cd e2e/helm-chart
go test
```
