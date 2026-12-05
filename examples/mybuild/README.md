# Build the Dagger CLI on a Mac

This Dang module checks out Dagger, installs Go in an Apple silicon guest, builds the CLI there, and returns the executable as a Dagger File.

Run from this directory with a CLI and Engine that support MacContainer.

```sh
dagger -m . api call build -o ./bin/dagger
./bin/dagger version
```

Use `--ref` to build another branch, tag, or commit. Use `--go-version` to select the Go release.

The default ref is `main`. To build the CLI from this prototype, pass `--ref shykes/native-macos-prototype`.
