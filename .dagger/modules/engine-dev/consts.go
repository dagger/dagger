package main

// The versions and checksums of what the build downloads. The build's
// settings, which hold no digest, are in build-settings.toml (settings).
const (
	// dagger/golangci-lint commit whose export driver the Go SDK's codegen
	// loads a module's imports through, from dagger/go's archives.
	golangciLintCommit   = "124019e8bb1fdc33a818759ba78e32ab429e28d5"
	golangciLintChecksum = "sha256:c2c2b608f0adb8cf992e2ad7ba25ba486ff9a7ebff4612b014f705b395b97897"

	entireCLIVersion = "0.14.1"
)

var entireCLIChecksums = map[string]string{
	"amd64": "sha256:d6899b38b1bf1f67f45fc601b8b19437106ba47f147542a8e2b9838dd4c4b9fa",
	"arm64": "sha256:26583ccab1e724da77ec39a8ca3e5dec24061a80525a9968f4a15a2396b1a0be",
}
