package core

// Some calls of Container set only what the image records about the container,
// which no command and no file in the container sees. A command, a write of
// files and a read of them run below such calls: on the container they were made
// on, so that each is one call for every value they set. The result of a
// command or a write then gets the metadata of the container that the caller
// made it on, in one call (ImageMetadataFromField).

// ImageMetadataFromField is the engine's own Container field that gives a
// container the image metadata of another (Container.CopyImageMetadata).
const ImageMetadataFromField = "__withImageMetadataFrom"

// ContainerCallKind says, of a call of Container that returns a container,
// whether a later command, write or read can be made below it.
type ContainerCallKind int

const (
	// ContainerCallStops is a call that the later one stays above, as are the
	// calls that made its receiver.
	ContainerCallStops ContainerCallKind = iota
	// ContainerCallSetsImageMetadata sets only what the image records about the
	// container. The later call runs below it.
	ContainerCallSetsImageMetadata
	// ContainerCallSetsCommand sets the image's entrypoint or default
	// arguments, or the shell. A command that is made of what it sets stays
	// above it, and any other call runs below it.
	ContainerCallSetsCommand
	// ContainerCallCopiesImageMetadata sets all that the two kinds above set, as
	// another container has it. The later call runs below it, and what of the
	// command it is made of is set again from the calls that made that other
	// container.
	ContainerCallCopiesImageMetadata
	// ContainerCallRepeatable copies no file, and on a container with other
	// image metadata gives the same but for that metadata. So it can be made
	// again, under the later call.
	ContainerCallRepeatable
	// ContainerCallRunsBelow runs a command or writes files, and is itself made
	// below image metadata. The later call stays above it: whatever they could
	// both run below is above it already.
	ContainerCallRunsBelow
)

// containerCallKinds has every field of Container that returns a container, in
// any view. A test fails on one that is missing, so that its kind is decided.
var containerCallKinds = map[string]ContainerCallKind{
	ImageMetadataFromField: ContainerCallCopiesImageMetadata,

	"withAnnotation":           ContainerCallSetsImageMetadata,
	"withDockerHealthcheck":    ContainerCallSetsImageMetadata,
	"withExposedPort":          ContainerCallSetsImageMetadata,
	"withExposedUnixSocket":    ContainerCallSetsImageMetadata,
	"withLabel":                ContainerCallSetsImageMetadata,
	"withoutAnnotation":        ContainerCallSetsImageMetadata,
	"withoutDockerHealthcheck": ContainerCallSetsImageMetadata,
	"withoutExposedPort":       ContainerCallSetsImageMetadata,
	"withoutExposedUnixSocket": ContainerCallSetsImageMetadata,
	"withoutLabel":             ContainerCallSetsImageMetadata,

	"withDefaultArgs":        ContainerCallSetsCommand,
	"withEntrypoint":         ContainerCallSetsCommand,
	"withoutDefaultArgs":     ContainerCallSetsCommand,
	"withoutEntrypoint":      ContainerCallSetsCommand,
	"withShell":              ContainerCallSetsCommand,
	"withDefaultTerminalCmd": ContainerCallSetsCommand,

	// They set what a command is run with, from their own arguments and what
	// the container holds besides image metadata.
	"__withSystemEnvVariable":     ContainerCallRepeatable,
	"experimentalWithAllGPUs":     ContainerCallRepeatable,
	"experimentalWithAllGpus":     ContainerCallRepeatable,
	"experimentalWithGPU":         ContainerCallRepeatable,
	"experimentalWithGpu":         ContainerCallRepeatable,
	"withEnvVariable":             ContainerCallRepeatable,
	"withGPU":                     ContainerCallRepeatable,
	"withGpu":                     ContainerCallRepeatable,
	"withSecretVariable":          ContainerCallRepeatable,
	"withServiceBinding":          ContainerCallRepeatable,
	"withServiceEndpointVariable": ContainerCallRepeatable,
	"withUser":                    ContainerCallRepeatable,
	"withWorkdir":                 ContainerCallRepeatable,
	"withoutEnvVariable":          ContainerCallRepeatable,
	"withoutSecretVariable":       ContainerCallRepeatable,
	"withoutUser":                 ContainerCallRepeatable,
	"withoutVolatileVariable":     ContainerCallRepeatable,
	"withoutWorkdir":              ContainerCallRepeatable,

	// They change what is mounted and copy nothing: an exec sets these mounts
	// up for its run.
	"withMountedCache":  ContainerCallRepeatable,
	"withMountedFiles":  ContainerCallRepeatable,
	"withMountedSecret": ContainerCallRepeatable,
	"withMountedTemp":   ContainerCallRepeatable,
	"withMountedVolume": ContainerCallRepeatable,
	"withUnixSocket":    ContainerCallRepeatable,
	"withoutMount":      ContainerCallRepeatable,
	"withoutUnixSocket": ContainerCallRepeatable,

	// Made below image metadata, so that their files are written once.
	"withDirectory":    ContainerCallRunsBelow,
	"withExec":         ContainerCallRunsBelow,
	"withFile":         ContainerCallRunsBelow,
	"withFiles":        ContainerCallRunsBelow,
	"withNewFile":      ContainerCallRunsBelow,
	"withRootfs":       ContainerCallRunsBelow,
	"withSymlink":      ContainerCallRunsBelow,
	"withoutDirectory": ContainerCallRunsBelow,
	"withoutFile":      ContainerCallRunsBelow,
	"withoutFiles":     ContainerCallRunsBelow,
	// Its command is the shell and its script.
	"withRun": ContainerCallRunsBelow,
	// A mounted directory or file is copied when it is given an owner.
	"withMountedDirectory": ContainerCallRunsBelow,
	"withMountedFile":      ContainerCallRunsBelow,

	// They bring a filesystem and an image configuration of their own, which
	// are merged with what the container has.
	"build":  ContainerCallStops,
	"from":   ContainerCallStops,
	"import": ContainerCallStops,
	// What they give depends on more than the container and the arguments:
	// the session's registry credentials, the host's environment.
	"withEnvFileVariables": ContainerCallStops,
	"withRegistryAuth":     ContainerCallStops,
	"withoutRegistryAuth":  ContainerCallStops,
	// Its value isn't recorded with the call, so it can't be made again.
	"withVolatileVariable": ContainerCallStops,
	// The engine's own, to build and load images.
	"__withImageConfigMetadata":         ContainerCallStops,
	"__withMountedPathDockerfileCompat": ContainerCallStops,
	// They are about the caller rather than the container: a terminal, an
	// error, what is shown.
	"pipeline":     ContainerCallStops,
	"terminal":     ContainerCallStops,
	"withError":    ContainerCallStops,
	"withFocus":    ContainerCallStops,
	"withoutFocus": ContainerCallStops,
}

// ContainerCallKindOf is the kind of the calls of a Container field that returns
// a container, and whether the field has been given one. A field that has none
// stops a later call.
func ContainerCallKindOf(field string) (ContainerCallKind, bool) {
	kind, listed := containerCallKinds[field]
	return kind, listed
}

// ContainerCallFields are the fields that have been given kind.
func ContainerCallFields(kind ContainerCallKind) []string {
	var fields []string
	for field, k := range containerCallKinds {
		if k == kind {
			fields = append(fields, field)
		}
	}
	return fields
}
