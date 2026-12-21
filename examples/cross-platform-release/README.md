# Build on Linux and test on Windows and macOS

A Linux container builds two Go binaries. Each VM gets its own binary. The two tests can run in parallel.

```text
             ┌─ hello.exe ─► Windows x64 ───► run and check output ─┐
Linux build ─┤                                                      ├─► dist/
             └─ hello ─────► macOS arm64 ───► sign, verify and run ─┘
```

Connect the CI runner and both VM hosts to the same engine. Set `MAC_PROVIDER` and `WINDOWS_PROVIDER` to the addresses printed by the hosts.

Run this command in this directory.

```sh
dagger --mac-provider "$MAC_PROVIDER" --windows-provider "$WINDOWS_PROVIDER" \
  -m . api call release -o dist
cat dist/*.txt
```

```text
hello from darwin/arm64
hello from windows/amd64
```

The `dist` directory contains both binaries and both test results. The Mac uses an ad hoc signature for testing. It does not identify a publisher.
