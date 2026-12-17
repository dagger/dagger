// Package consts exists to facilitate sharing values between our CI infra and
// dependent code (e.g. SDKs).
//
// These are kept separate from all other code to avoid breakage from
// backwards-incompatible changes (dev/ uses stable SDK, core/ uses dev).
//
// The settings of the engine's build that this code reads too are in
// build_settings.gen.go. The build generates that file from its settings,
// .dagger/modules/engine-dev/build-settings.toml, which describes each value.
package distconsts

const (
	EngineContainerName = "dagger-engine.dev"
)

const (
	// RuntimePath is the container runtime, crun, from the engine image's
	// Wolfi package.
	RuntimePath = "/usr/bin/crun"
	// RuntimeStateRoot is where the runtime keeps each container's state, in
	// a directory named by the container's ID.
	RuntimeStateRoot = "/run/crun"
	// InitSessionContainerPath is where the session-attachables helper of
	// nested clients (DaggerInitSessionPath) is mounted into their containers.
	InitSessionContainerPath = "/.init-session"
	// InitTimingFDEnv names the fd on which the injected /.init reports
	// when it started, spawned the command and reaped it, as CLOCK_MONOTONIC
	// nanoseconds ("<started> <spawned> <exited>\n"). The engine sets it only
	// when profiling with wcprof; /.init removes it before starting the command.
	InitTimingFDEnv = "_DAGGER_INIT_TIMING_FD"
	// SessionHelperStatusFDEnv names the fd on which the injected /.init
	// reports that a nested exec's session helper failed to start or exited
	// ("start-failed <error>\n" or "exited <status>\n").
	SessionHelperStatusFDEnv = "_DAGGER_SESSION_HELPER_STATUS_FD"
	// InitDialUnixEnv makes /.init connect to the unix socket at this path
	// and copy its stdio to the connection, instead of starting a command.
	// After InitDialUnixReady, stdout carries frames with a big-endian
	// uint32 byte count. A count of zero ends only the read direction.
	// Stdin carries raw bytes until the client closes its write direction.
	InitDialUnixEnv   = "_DAGGER_INIT_DIAL_UNIX"
	InitDialUnixReady = byte(0)
	// InitProbeUnixEnv makes /.init wait until the unix socket at this path
	// accepts a connection, then exit. The engine uses it for the health
	// check of an exposed unix socket.
	InitProbeUnixEnv = "_DAGGER_INIT_PROBE_UNIX"
)

const (
	BusyboxVersion = "1.37.0"
	BusyboxImage   = "busybox:" + BusyboxVersion
)

// GoSDKBuildFlags are the go build flags the built-in Go SDK builds every Go
// module runtime with, which the engine gives it, and which the engine image's
// entries are built with, so that its builds are the runtimes' own. The link
// drops debug information, so compiles don't generate it, but for the
// standard library, whose archives stay the ones every other build reads from
// the engine image. The generated client compiles without inlining: it is
// about half of its compile's CPU, on code that makes network calls.
func GoSDKBuildFlags() []string {
	return []string{"-ldflags=-s -w", "-gcflags=all=-dwarf=false", "-gcflags=std=", "-gcflags=./internal/dagger/...=-dwarf=false -l"}
}

// GoSDKGolangImage is the image the built-in Go SDK's container starts from:
// the Go toolchain image dagger/go builds in at GolangVersion (its
// go.image), named by digest, so the SDK's container and dagger/go's builds
// share one image, which the engine image's entries ship.
// cmd/engine-image-entries fails when dagger/go names another, so move them
// together.
const GoSDKGolangImage = "golang:1.27-alpine@sha256:d200d2dd76b03a99b52651fd1325aff7dcd35422c35c01bac56571b0507f3deb"

const (
	OCIVersionAnnotation = "org.opencontainers.image.version"
)

const (
	EngineCustomCACertsDir = "/usr/local/share/ca-certificates"
)
