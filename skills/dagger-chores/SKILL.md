---
name: dagger-chores
description: Handle quick, repeatable Dagger repository maintenance chores. Use when the user asks for small operational changes and wants the same established edits and commit style applied quickly.
---

# Dagger Chores

## Go Version Bump

Use this checklist when asked to bump Go.

1. Update the Go version string in `.dagger/modules/engine-dev/build-settings.toml`, then regenerate the engine's constants with `dagger generate -y engine-dev/engine-constants`:

- `golangVersion = "X.Y"`

1. Update the Go toolchain image in `engine/distconsts/consts.go` to the one that dagger/go builds in at that version:

- `const GoSDKGolangImage = "golang:X.Y-alpine@sha256:..."`

1. Update the Go version that dagger/go builds dagger/dagger's own CLI and codegen with:

- `const goVersion = "X.Y"` in `.dagger/modules/cli-dev/main.go`
- `go(version: "X.Y", ...)` in `cmd/codegen/.dagger/main.dang`

1. Use a short commit message in this format:

- `chore: bump to go <major.minor>`
- Example: `chore: bump to go 1.26`

1. Create a signed commit:

- `git commit -s -m "chore: bump to go <major.minor>"`

1. Tell the user to double-check whether new Go version locations have been introduced since the last bump, and mention they can ask the agent for help finding them.

- Suggested wording: `Please double-check if any additional Go version strings were added in new files; these locations can change over time. If helpful, I can also help search for those locations.`

## Regenerate Generated Files

Use this checklist when asked to regenerate generated files.

1. From the Dagger repo root, create a temp file for command output and store its path in `tmp_log`.

1. Run generation and redirect all output to the temp file:

- `dagger generate -y >"$tmp_log" 2>&1`

1. Search the temp file as needed instead of printing full output.

1. Delete the temp file when done.

## Regenerate Golden Tests

Use this checklist when asked to regenerate telemetry golden tests.

1. From the Dagger repo root, run `dagger call engine-tests test-telemetry --update -y`
