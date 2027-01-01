package schema

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/stretchr/testify/require"
)

// fieldSel is a selector of a field whose arguments are all strings or lists of
// strings, given as name and value pairs.
func fieldSel(field string, args ...any) dagql.Selector {
	sel := dagql.Selector{Field: field}
	for i := 0; i < len(args); i += 2 {
		var value dagql.Input
		switch arg := args[i+1].(type) {
		case string:
			value = dagql.NewString(arg)
		case []string:
			value = dagql.ArrayInput[dagql.String](dagql.NewStringArray(arg...))
		case dagql.Input:
			value = arg
		}
		sel.Args = append(sel.Args, dagql.NamedInput{Name: args[i].(string), Value: value})
	}
	return sel
}

// recordedCalls are the calls that made res, oldest first: the field of each,
// and the ID of the result it was made on.
func recordedCalls(t *testing.T, ctx context.Context, res dagql.AnyResult) (fields []string, receivers []uint64) {
	t.Helper()
	cache, err := dagql.EngineCache(ctx)
	require.NoError(t, err)
	frame, err := res.ResultCall()
	require.NoError(t, err)
	for frame != nil {
		fields = append(fields, frame.Field)
		var receiver uint64
		if frame.Receiver != nil {
			receiver = frame.Receiver.ResultID
		}
		receivers = append(receivers, receiver)
		frame = cache.ReceiverCall(frame)
	}
	slices.Reverse(fields)
	slices.Reverse(receivers)
	return fields, receivers
}

// A label or an annotation is no part of what a command or a file read runs on.
// With a new value of one, the command and the read are the ones already made,
// and the container the caller gets has the new value. An env variable is what
// the command sees, so a new value of one makes another command.
func TestCommandRunsBelowImageMetadata(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)

	type built struct {
		command, copied uint64
	}
	build := func(label, env string) built {
		t.Helper()
		var ctr dagql.ObjectResult[*core.Container]
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr,
			fieldSel("container"),
			fieldSel("withLabel", "name", "l", "value", label),
			fieldSel("withEnvVariable", "name", "E", "value", env),
			fieldSel("withAnnotation", "name", "a", "value", label),
			fieldSel("withExec", "args", []string{"build"}),
		))
		// The command is made on the env variable alone, and its result then takes
		// the label and the annotation.
		fields, receivers := recordedCalls(t, ctx, ctr)
		require.Equal(t, []string{"container", "withEnvVariable", "withExec", core.ImageMetadataFromField}, fields)
		command := receivers[3]
		require.NoError(t, evaluateContainerMetadata(ctx, ctr))
		require.Equal(t, label, ctr.Self().Config.Labels["l"])

		var file dagql.ObjectResult[*core.File]
		require.NoError(t, dag.Select(ctx, ctr, &file, fieldSel("file", "path", "/out")))
		fields, receivers = recordedCalls(t, ctx, file)
		require.Equal(t, []string{"container", "withEnvVariable", "withExec", "file"}, fields)
		require.Equal(t, command, receivers[3], "the file is read from the command's result")
		copied, err := file.ID()
		require.NoError(t, err)
		return built{command: command, copied: copied.EngineResultID()}
	}

	first := build("1", "x")
	require.Equal(t, first, build("2", "x"), "a new label value makes no new command and no new read")
	require.NotEqual(t, first.command, build("2", "y").command, "a new env value makes a new command")
}

// imageMetadataCalls has a call of each Container field that sets only image
// metadata, and of each that sets the shell, which only withRun reads.
var imageMetadataCalls = []dagql.Selector{
	fieldSel("withLabel", "name", "l", "value", "v"),
	fieldSel("withoutLabel", "name", "l"),
	fieldSel("withAnnotation", "name", "a", "value", "v"),
	fieldSel("withoutAnnotation", "name", "a"),
	fieldSel("withExposedPort", "port", dagql.NewInt(80)),
	fieldSel("withoutExposedPort", "port", dagql.NewInt(80)),
	fieldSel("withExposedUnixSocket", "path", "/run/s.sock"),
	fieldSel("withoutExposedUnixSocket", "path", "/run/s.sock"),
	fieldSel("withDockerHealthcheck", "args", []string{"check"}),
	fieldSel("withoutDockerHealthcheck"),
	fieldSel("withShell", "interactive", []string{"bash"}),
	fieldSel("withDefaultTerminalCmd", "args", []string{"bash"}),
}

// imageMetadata is all of a container that a call that sets only image metadata
// writes.
func imageMetadata(t *testing.T, ctx context.Context, ctr dagql.ObjectResult[*core.Container]) []any {
	t.Helper()
	require.NoError(t, evaluateContainerMetadata(ctx, ctr))
	c := ctr.Self()
	return []any{
		c.Config.Labels, c.Annotations, c.Ports, c.Config.ExposedPorts, c.Config.Healthcheck,
		c.Config.Entrypoint, c.Config.Cmd, c.DefaultArgs, c.DefaultTerminalCmd,
	}
}

// Each call that sets only image metadata leaves the command below it the one
// that is made without the call at all, and the result has what it set.
func TestImageMetadataCallsMoveAboveCommands(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)

	env := func(value string) dagql.Selector {
		return fieldSel("withEnvVariable", "name", "E", "value", value)
	}
	exec := fieldSel("withExec", "args", []string{"build"})
	build := func(sels ...dagql.Selector) (fields []string, command uint64) {
		t.Helper()
		var ctr dagql.ObjectResult[*core.Container]
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, append([]dagql.Selector{fieldSel("container")}, sels...)...))
		fields, receivers := recordedCalls(t, ctx, ctr)
		if last := len(fields) - 1; fields[last] != "withExec" {
			return fields, receivers[last]
		}
		id, err := ctr.ID()
		require.NoError(t, err)
		return fields, id.EngineResultID()
	}

	_, plain := build(env("x"), exec)
	_, other := build(env("y"), exec)
	require.NotEqual(t, plain, other, "a command sees its env variables")

	for _, call := range imageMetadataCalls {
		t.Run(call.Field, func(t *testing.T) {
			// A call that removes something has it there to remove.
			set := []dagql.Selector{env("x")}
			if with, ok := strings.CutPrefix(call.Field, "without"); ok {
				i := slices.IndexFunc(imageMetadataCalls, func(other dagql.Selector) bool { return other.Field == "with"+with })
				set = append(set, imageMetadataCalls[i])
			}
			set = append(set, call)
			fields, command := build(append(slices.Clone(set), exec)...)
			require.Equal(t, []string{"container", "withEnvVariable", "withExec", core.ImageMetadataFromField}, fields)
			require.Equal(t, plain, command)

			var made, result dagql.ObjectResult[*core.Container]
			require.NoError(t, dag.Select(ctx, dag.Root(), &made, append([]dagql.Selector{fieldSel("container")}, set...)...))
			require.NoError(t, dag.Select(ctx, made, &result, exec))
			require.Equal(t, imageMetadata(t, ctx, made), imageMetadata(t, ctx, result))
		})
	}
}

// A command that has its own arguments and doesn't use the entrypoint is made of
// neither them nor the default arguments, and runs below the calls that set
// them. A command that is made of one stays above the calls that write it.
func TestCommandSettersMoveAboveCommandsThatDoNotReadThem(t *testing.T) {
	t.Parallel()

	// A client of an old view runs the entrypoint unless it says otherwise.
	const legacy = call.View("v0.11.0")
	type fixture struct {
		ctx context.Context
		dag *dagql.Server
	}
	fixtures := map[call.View]fixture{}
	for _, view := range []call.View{"", legacy} {
		ctx, dag := coreSchemaFixtureAt(t, view)
		fixtures[view] = fixture{ctx: ctx, dag: dag}
	}
	// build selects sels on a new container and returns the calls that made the
	// result, and the result of the command among them.
	build := func(t *testing.T, view call.View, sels ...dagql.Selector) (ctr dagql.ObjectResult[*core.Container], fields []string, command uint64) {
		t.Helper()
		ctx, dag := fixtures[view].ctx, fixtures[view].dag
		sels = append([]dagql.Selector{fieldSel("container")}, sels...)
		for i := range sels {
			// A selector names its view, as a client's query has one.
			sels[i].View = view
		}
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, sels...))
		fields, receivers := recordedCalls(t, ctx, ctr)
		if i := slices.Index(fields, "withExec"); i < len(fields)-1 {
			return ctr, fields, receivers[i+1]
		}
		id, err := ctr.ID()
		require.NoError(t, err)
		return ctr, fields, id.EngineResultID()
	}

	ownArgs := fieldSel("withExec", "args", []string{"c"})
	usesEntrypoint := fieldSel("withExec", "args", []string{"c"}, "useEntrypoint", dagql.Boolean(true))
	noArgs := fieldSel("withExec", "args", []string{})
	entrypoint := func(value string) dagql.Selector {
		return fieldSel("withEntrypoint", "args", []string{value})
	}
	entrypointKeepingArgs := func(value string) dagql.Selector {
		return fieldSel("withEntrypoint", "args", []string{value}, "keepDefaultArgs", dagql.Boolean(true))
	}
	defaultArgs := func(value string) dagql.Selector {
		return fieldSel("withDefaultArgs", "args", []string{value})
	}
	without := func(field string) func(string) dagql.Selector {
		return func(string) dagql.Selector { return fieldSel(field) }
	}

	for _, tc := range []struct {
		name   string
		view   call.View
		setter func(value string) dagql.Selector
		exec   dagql.Selector
		moves  bool
	}{
		{name: "own args, entrypoint", setter: entrypoint, exec: ownArgs, moves: true},
		{name: "own args, default args", setter: defaultArgs, exec: ownArgs, moves: true},
		{name: "own args, removed entrypoint", setter: without("withoutEntrypoint"), exec: ownArgs, moves: true},
		{name: "uses the entrypoint, entrypoint", setter: entrypoint, exec: usesEntrypoint},
		{name: "uses the entrypoint, default args", setter: defaultArgs, exec: usesEntrypoint, moves: true},
		{name: "no args, default args", setter: defaultArgs, exec: noArgs},
		{name: "no args, removed default args", setter: without("withoutDefaultArgs"), exec: noArgs},
		{name: "no args, entrypoint that keeps default args", setter: entrypointKeepingArgs, exec: noArgs, moves: true},
		{name: "no args, entrypoint that resets default args", setter: entrypoint, exec: noArgs},
		{name: "old view, entrypoint", view: legacy, setter: entrypoint, exec: ownArgs},
		{
			name:   "old view, skipped entrypoint",
			view:   legacy,
			setter: entrypoint,
			exec:   fieldSel("withExec", "args", []string{"c"}, "skipEntrypoint", dagql.Opt(dagql.Boolean(true))),
			moves:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := tc.setter("a").Field
			_, fields, command := build(t, tc.view, tc.setter("a"), tc.exec)
			if !tc.moves {
				require.Equal(t, []string{"container", field, "withExec"}, fields)
				if len(tc.setter("a").Args) > 0 {
					_, _, other := build(t, tc.view, tc.setter("b"), tc.exec)
					require.NotEqual(t, command, other, "a new value makes a new command")
				}
				return
			}
			require.Equal(t, []string{"container", "withExec", core.ImageMetadataFromField}, fields)
			_, _, plain := build(t, tc.view, tc.exec)
			require.Equal(t, plain, command)
		})
	}

	// withRun makes its command of the shell and its script, and reads the shell
	// from the container.
	t.Run("withRun reads the shell", func(t *testing.T) {
		label := fieldSel("withLabel", "name", "l", "value", "v")
		shell := func(value string) dagql.Selector {
			return fieldSel("withShell", "interactive", []string{value})
		}
		run := fieldSel("withRun", "command", "c")
		_, fields, command := build(t, "", shell("a"), label, run)
		require.Equal(t, []string{"container", "withExec", core.ImageMetadataFromField}, fields)
		_, _, other := build(t, "", shell("b"), label, run)
		require.NotEqual(t, command, other, "a new shell makes a new command")
		_, _, relabeled := build(t, "", shell("a"), fieldSel("withLabel", "name", "l", "value", "w"), run)
		require.Equal(t, command, relabeled, "a new label value makes no new command")
	})

	// Setting the entrypoint resets the default arguments. The command uses the
	// entrypoint, so that call stays under it, and the call that set the default
	// arguments before can't be moved to after the reset.
	t.Run("a setter stays under a later one that stays", func(t *testing.T) {
		ctr, fields, _ := build(t, "",
			defaultArgs("d"),
			fieldSel("withLabel", "name", "l", "value", "v"),
			entrypoint("e"),
			usesEntrypoint,
		)
		require.Equal(t, []string{"container", "withDefaultArgs", "withEntrypoint", "withExec", core.ImageMetadataFromField}, fields)
		require.NoError(t, evaluateContainerMetadata(fixtures[""].ctx, ctr))
		require.Empty(t, ctr.Self().Config.Cmd)
		require.Equal(t, []string{"e"}, ctr.Self().Config.Entrypoint)
	})
}

// Every field of Container that returns a container is given a kind, so that
// whoever adds one decides whether a command can run below it.
func TestEveryContainerCallHasAKind(t *testing.T) {
	t.Parallel()
	_, dag := coreSchemaFixture(t)
	class, ok := dag.ObjectType("Container")
	require.True(t, ok)

	found := map[string]bool{}
	// The latest view, one from before the core names got their casing, and one
	// old enough to have every field that was replaced since.
	for _, view := range []call.View{"", "v1.0.0-beta.20", "v0.9.0"} {
		for typeName, def := range dag.SchemaForView(view).Types {
			for _, field := range def.Fields {
				if field.Type.NamedType != "Container" {
					continue
				}
				kind, listed := core.ContainerCallKindOf(field.Name)
				if typeName != "Container" {
					// A recorded call is known by its field's name alone.
					require.Equal(t, core.ContainerCallStops, kind,
						"%s.%s has the name of a Container field that a command can run below", typeName, field.Name)
					continue
				}
				require.True(t, listed, "Container.%s has no kind: give it one in core/container_calls.go", field.Name)
				found[field.Name] = true
				if kind == core.ContainerCallRepeatable {
					spec, ok := class.FieldSpec(field.Name, view)
					require.True(t, ok)
					require.True(t, spec.FollowsFromInputs,
						"Container.%s is made again, so its result has to follow from its inputs", field.Name)
				}
			}
		}
	}
	for _, kind := range []core.ContainerCallKind{
		core.ContainerCallStops,
		core.ContainerCallSetsImageMetadata,
		core.ContainerCallSetsCommand,
		core.ContainerCallRepeatable,
		core.ContainerCallRunsBelow,
	} {
		for _, field := range core.ContainerCallFields(kind) {
			require.True(t, found[field], "Container has no field %s", field)
		}
	}

	var tested []string
	for _, call := range imageMetadataCalls {
		tested = append(tested, call.Field)
	}
	for _, field := range core.ContainerCallFields(core.ContainerCallSetsImageMetadata) {
		require.Contains(t, tested, field, "TestImageMetadataCallsMoveAboveCommands has a call of each")
	}
}

// pendingContainer is a container whose command hasn't run, so that what is
// made on it is only recorded, and a directory and a file read from it.
func pendingContainer(t *testing.T, ctx context.Context, dag *dagql.Server) (
	made []dagql.Selector, dir dagql.ID[*core.Directory], file dagql.ID[*core.File],
) {
	t.Helper()
	made = []dagql.Selector{fieldSel("container"), fieldSel("withExec", "args", []string{"src"})}
	var directory dagql.ObjectResult[*core.Directory]
	require.NoError(t, dag.Select(ctx, dag.Root(), &directory, append(slices.Clone(made), fieldSel("directory", "path", "/d"))...))
	directoryID, err := directory.ID()
	require.NoError(t, err)
	var source dagql.ObjectResult[*core.File]
	require.NoError(t, dag.Select(ctx, dag.Root(), &source, append(slices.Clone(made), fieldSel("file", "path", "/f"))...))
	sourceID, err := source.ID()
	require.NoError(t, err)
	return made, dagql.NewID[*core.Directory](directoryID), dagql.NewID[*core.File](sourceID)
}

// A call that writes files is made below image metadata too, and stays below a
// command.
func TestFileWritesRunBelowImageMetadata(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)
	made, dir, file := pendingContainer(t, ctx, dag)
	label := fieldSel("withLabel", "name", "l", "value", "v")

	// Each call, and the field of the call that is recorded for it where that
	// is another.
	writes := []struct {
		call     dagql.Selector
		recorded string
	}{
		{call: fieldSel("withExec", "args", []string{"c"})},
		{call: fieldSel("withRun", "command", "c"), recorded: "withExec"},
		{call: fieldSel("withRootfs", "directory", dir)},
		{call: fieldSel("withDirectory", "path", "/w", "source", dir)},
		{call: fieldSel("withFile", "path", "/w", "source", file)},
		{call: fieldSel("withNewFile", "path", "/w", "contents", "c")},
		{call: fieldSel("withSymlink", "target", "/t", "linkName", "/w")},
		{call: fieldSel("withoutDirectory", "path", "/w")},
		{call: fieldSel("withoutFile", "path", "/w")},
		{call: fieldSel("withoutFiles", "paths", []string{"/w"}), recorded: "withoutFile"},
		{call: fieldSel("withMountedDirectory", "path", "/w", "source", dir)},
		{call: fieldSel("withMountedFile", "path", "/w", "source", file)},
	}
	// withFiles reads the paths of its files, which takes an engine:
	// TestExecRunsBelowImageMetadata has it.
	tested := []string{"withFiles"}
	for _, write := range writes {
		tested = append(tested, write.call.Field)
		t.Run(write.call.Field, func(t *testing.T) {
			var ctr dagql.ObjectResult[*core.Container]
			require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, append(slices.Clone(made), label, write.call)...))
			fields, _ := recordedCalls(t, ctx, ctr)
			recorded := cmp.Or(write.recorded, write.call.Field)
			require.Equal(t, []string{"container", "withExec", recorded, core.ImageMetadataFromField}, fields)
		})
	}
	require.ElementsMatch(t, core.ContainerCallFields(core.ContainerCallRunsBelow), tested)
}

// A new value of a label writes no file again: one copy is made, and it is the
// only one.
func TestNewLabelValueCopiesNoFile(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)
	made, dir, _ := pendingContainer(t, ctx, dag)
	cache, err := dagql.EngineCache(ctx)
	require.NoError(t, err)

	// Each result of a withDirectory is a copy that an engine would make.
	copies := func() (n int) {
		var buf bytes.Buffer
		require.NoError(t, cache.WriteDebugCacheSnapshot(&buf))
		var snapshot struct {
			Results []struct {
				ResultCall struct {
					Field string `json:"field"`
				} `json:"result_call"`
			} `json:"results"`
		}
		require.NoError(t, json.Unmarshal(buf.Bytes(), &snapshot))
		for _, result := range snapshot.Results {
			if result.ResultCall.Field == "withDirectory" {
				n++
			}
		}
		return n
	}
	for _, value := range []string{"1", "2"} {
		var ctr dagql.ObjectResult[*core.Container]
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, append(slices.Clone(made),
			fieldSel("withLabel", "name", "l", "value", value),
			fieldSel("withDirectory", "path", "/w", "source", dir),
			fieldSel("withExec", "args", []string{"use"}),
		)...))
		require.Equal(t, 1, copies(), "with label %s", value)
	}
}

// A call that stays under a command is made again there from what the cache
// recorded of it, its arguments that are objects included.
func TestContainerCallsAreMadeAgainUnderCommands(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)
	made, _, _ := pendingContainer(t, ctx, dag)

	var service dagql.ObjectResult[*core.Service]
	require.NoError(t, dag.Select(ctx, dag.Root(), &service, append(slices.Clone(made), fieldSel("asService", "args", []string{"serve"}))...))
	serviceID, err := service.ID()
	require.NoError(t, err)

	for _, call := range []dagql.Selector{
		fieldSel("__withSystemEnvVariable", "name", "HOME"),
		fieldSel("experimentalWithAllGpus"),
		fieldSel("experimentalWithGpu", "devices", []string{"0"}),
		fieldSel("withEnvVariable", "name", "E", "value", "v"),
		fieldSel("withGpu"),
		fieldSel("withServiceBinding", "alias", "db", "service", dagql.NewID[*core.Service](serviceID)),
		fieldSel("withUser", "name", "1000"),
		fieldSel("withWorkdir", "path", "/w"),
		fieldSel("withoutEnvVariable", "name", "E"),
		fieldSel("withoutSecretVariable", "name", "S"),
		fieldSel("withoutUser"),
		fieldSel("withoutVolatileVariable", "name", "V"),
		fieldSel("withoutWorkdir"),
		fieldSel("withMountedTemp", "path", "/tmp"),
		fieldSel("withoutMount", "path", "/tmp"),
		fieldSel("withoutUnixSocket", "path", "/run/s.sock"),
	} {
		t.Run(call.Field, func(t *testing.T) {
			kind, _ := core.ContainerCallKindOf(call.Field)
			require.Equal(t, core.ContainerCallRepeatable, kind)
			var ctr dagql.ObjectResult[*core.Container]
			require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, append(slices.Clone(made),
				fieldSel("withLabel", "name", "l", "value", "v"),
				call,
				fieldSel("withExec", "args", []string{"c"}),
			)...))
			fields, _ := recordedCalls(t, ctx, ctr)
			require.Equal(t, []string{"container", "withExec", call.Field, "withExec", core.ImageMetadataFromField}, fields)
		})
	}
}

// An argument that a recorded call doesn't hold reaches the command that is made
// below a label.
func TestCommandBelowImageMetadataKeepsItsVolatileArguments(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)

	var ctr dagql.ObjectResult[*core.Container]
	require.NoError(t, dag.Select(ctx, dag.Root(), &ctr,
		fieldSel("container"),
		fieldSel("withLabel", "name", "l", "value", "v"),
		fieldSel("withExec", "args", []string{"c"}, "transparentHugePages", dagql.Boolean(true)),
	))
	fields, _ := recordedCalls(t, ctx, ctr)
	require.Equal(t, []string{"container", "withExec", core.ImageMetadataFromField}, fields)

	command, err := ctr.Receiver(ctx, dag)
	require.NoError(t, err)
	lazy, ok := command.(dagql.ObjectResult[*core.Container]).Self().Lazy.(*core.ContainerExecLazy)
	require.True(t, ok)
	require.True(t, lazy.State.Opts.TransparentHugePages)
}

// A command reads part of the command that was set before an earlier command,
// which ran below the calls that set it. Those calls are made again under the
// later command, once: its result has what they set, and a command after it runs
// on that. A new label value makes no new command.
func TestCommandSettersBehindACopyAreMadeAgain(t *testing.T) {
	t.Parallel()
	ctx, dag := coreSchemaFixture(t)

	label := func(value string) dagql.Selector { return fieldSel("withLabel", "name", "l", "value", value) }
	exec := func(arg string) dagql.Selector { return fieldSel("withExec", "args", []string{arg}) }
	usesEntrypoint := func(arg string) dagql.Selector {
		return fieldSel("withExec", "args", []string{arg}, "useEntrypoint", dagql.Boolean(true))
	}
	noArgs := fieldSel("withExec", "args", []string{})
	entrypoint := func(value string) dagql.Selector { return fieldSel("withEntrypoint", "args", []string{value}) }
	defaultArgs := func(value string) dagql.Selector { return fieldSel("withDefaultArgs", "args", []string{value}) }

	// build selects sels on a new container and returns the result, the calls
	// that made it, the command's result and the container that the result took
	// its image metadata from.
	build := func(sels ...dagql.Selector) (ctr dagql.ObjectResult[*core.Container], fields []string, command, from uint64) {
		t.Helper()
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, append([]dagql.Selector{fieldSel("container")}, sels...)...))
		fields, receivers := recordedCalls(t, ctx, ctr)
		require.Equal(t, core.ImageMetadataFromField, fields[len(fields)-1])
		frame, err := ctr.ResultCall()
		require.NoError(t, err)
		return ctr, fields, receivers[len(receivers)-1], copiedSource(frame).ResultID
	}
	copied := core.ImageMetadataFromField

	t.Run("entrypoint", func(t *testing.T) {
		sels := []dagql.Selector{entrypoint("e"), label("1"), exec("a"), usesEntrypoint("b")}
		ctr, fields, b, from := build(sels...)
		require.Equal(t, []string{"container", "withExec", "withEntrypoint", "withExec", copied}, fields)
		require.Equal(t, []any{map[string]string{"l": "1"}, []string{"e"}}, []any{ctr.Self().Config.Labels, ctr.Self().Config.Entrypoint})

		_, _, relabeled, _ := build(entrypoint("e"), label("2"), exec("a"), usesEntrypoint("b"))
		require.Equal(t, b, relabeled, "a new label value makes no new command")
		_, _, other, _ := build(entrypoint("f"), label("1"), exec("a"), usesEntrypoint("b"))
		require.NotEqual(t, b, other, "a new entrypoint makes a new command")

		// The command's result has the entrypoint, so the next command sets it
		// no more, and takes its metadata from where the first one did.
		_, fields, _, next := build(append(sels, usesEntrypoint("c"))...)
		require.Equal(t, []string{"container", "withExec", "withEntrypoint", "withExec", "withExec", copied}, fields)
		require.Equal(t, from, next)
	})

	t.Run("default args", func(t *testing.T) {
		_, fields, command, _ := build(defaultArgs("d"), label("1"), exec("a"), noArgs)
		require.Equal(t, []string{"container", "withExec", "withDefaultArgs", "withExec", copied}, fields)
		_, _, relabeled, _ := build(defaultArgs("d"), label("2"), exec("a"), noArgs)
		require.Equal(t, command, relabeled)
	})

	// Making the entrypoint again resets the default arguments, so the later
	// setter of those is made again after it, although the command below already
	// has what it set.
	t.Run("default args set after the entrypoint", func(t *testing.T) {
		ctr, _, _, _ := build(
			defaultArgs("d"), noArgs,
			entrypoint("e"), defaultArgs("d"), label("1"), exec("a"),
			fieldSel("withExec", "args", []string{}, "useEntrypoint", dagql.Boolean(true)),
		)
		ran, err := ctr.Receiver(ctx, dag)
		require.NoError(t, err)
		under := ran.(dagql.ObjectResult[*core.Container])
		require.NoError(t, evaluateContainerMetadata(ctx, under))
		require.Equal(t, []string{"e"}, under.Self().Config.Entrypoint)
		require.Equal(t, []string{"d"}, under.Self().Config.Cmd)
	})

	t.Run("a setter after the command", func(t *testing.T) {
		_, _, _, first := build(defaultArgs("d"), label("1"), exec("a"))
		// The default arguments that stay under the command are the later ones,
		// and the result takes its metadata from the container they are on.
		ctr, fields, _, from := build(defaultArgs("d"), label("1"), exec("a"), defaultArgs("x"), noArgs)
		require.Equal(t, []string{"container", "withExec", "withDefaultArgs", "withExec", copied}, fields)
		require.NotEqual(t, first, from)
		require.Equal(t, []string{"x"}, ctr.Self().Config.Cmd)
	})

	t.Run("a label after the command", func(t *testing.T) {
		ctr, fields, _, _ := build(label("1"), exec("a"), fieldSel("withLabel", "name", "m", "value", "2"), exec("b"))
		require.Equal(t, []string{"container", "withExec", "withExec", copied}, fields)
		require.Equal(t, map[string]string{"l": "1", "m": "2"}, ctr.Self().Config.Labels)
	})
}

// randomCall is a call that a random chain is made of.
type randomCall struct {
	sel dagql.Selector
	// text is the call as a failure prints it.
	text string
	// command is set for a call that runs a command. It gives that command as it
	// is for a container with the chain's image metadata.
	command func(*core.Container) []string
	// writesFile is set for a call that writes a file.
	writesFile bool
	// volatile is set for a call that sets a volatile variable.
	volatile bool
}

// randomCalls are the calls that random chains are drawn from, each as often
// as it is listed here.
func randomCalls() (calls []randomCall) {
	add := func(times int, made randomCall, field string, args ...any) {
		made.sel = fieldSel(field, args...)
		made.text = "." + field + "("
		for i := 0; i < len(args); i += 2 {
			if i > 0 {
				made.text += ", "
			}
			made.text += fmt.Sprintf("%s: %v", args[i], args[i+1])
		}
		made.text += ")"
		for range times {
			calls = append(calls, made)
		}
	}
	yes := dagql.Boolean(true)

	exec := func(times int, args []string, useEntrypoint bool) {
		made := randomCall{command: func(ctr *core.Container) []string {
			return execCommand(ctr, args, useEntrypoint)
		}}
		sel := []any{"args", args}
		if useEntrypoint {
			sel = append(sel, "useEntrypoint", yes)
		}
		add(times, made, "withExec", sel...)
	}
	for _, own := range []string{"c", "d"} {
		exec(2, []string{own}, false)
		exec(1, []string{own}, true)
	}
	exec(5, []string{}, false)
	exec(5, []string{}, true)
	add(3, randomCall{command: func(ctr *core.Container) []string {
		return append(ctr.Shell(true, true).Args, "r")
	}}, "withRun", "command", "r")

	// Two values of each, so that a chain often sets one that it set before.
	for _, value := range []string{"1", "2"} {
		add(2, randomCall{}, "withEntrypoint", "args", []string{"e" + value})
		add(1, randomCall{}, "withEntrypoint", "args", []string{"e" + value}, "keepDefaultArgs", yes)
		add(3, randomCall{}, "withDefaultArgs", "args", []string{"a" + value})
		add(1, randomCall{}, "withShell", "interactive", []string{"sh" + value})
		add(1, randomCall{}, "withDefaultTerminalCmd", "args", []string{"term" + value})
		add(2, randomCall{}, "withLabel", "name", "l", "value", value)
		add(1, randomCall{}, "withEnvVariable", "name", "E", "value", value)
	}
	// One value: a session has one value for a volatile variable, whichever
	// chain of it set it last.
	add(2, randomCall{volatile: true}, "withVolatileVariable", "name", "V", "value", "1")
	add(1, randomCall{}, "withoutEntrypoint")
	add(1, randomCall{}, "withoutEntrypoint", "keepDefaultArgs", yes)
	add(2, randomCall{}, "withoutDefaultArgs")
	add(2, randomCall{writesFile: true}, "withNewFile", "path", "/f", "contents", "c")
	return calls
}

// execCommand is the command that a withExec with args runs on ctr.
func execCommand(ctr *core.Container, args []string, useEntrypoint bool) []string {
	if len(args) == 0 {
		args = ctr.Config.Cmd
	}
	if useEntrypoint {
		args = slices.Concat(ctr.Config.Entrypoint, args)
	}
	return args
}

// ranExec is the exec that runs the command of res, the result of a command.
func ranExec(t *testing.T, ctx context.Context, dag *dagql.Server, res dagql.ObjectResult[*core.Container]) *core.ContainerExecLazy {
	t.Helper()
	for {
		switch lazy := res.Self().Lazy.(type) {
		case *core.ContainerExecLazy:
			return lazy
		case *core.ContainerVolatileExecCacheHitLazy:
			res = lazy.Parent
		default:
			frame, err := res.ResultCall()
			require.NoError(t, err)
			require.Equal(t, core.ImageMetadataFromField, frame.Field)
			receiver, err := res.Receiver(ctx, dag)
			require.NoError(t, err)
			res = receiver.(dagql.ObjectResult[*core.Container])
		}
	}
}

// Whatever a chain of calls is, each of its commands is the one that the calls
// before it ask for, and the result has the image metadata that they set. What
// they ask for is what the same chain says without its commands and file
// writes, as those set no image metadata.
func TestRandomChainsRunTheCommandsAskedFor(t *testing.T) {
	t.Parallel()
	const (
		// As many as run in about a second.
		chains    = 3000
		maxLength = 10
	)
	ctx, dag := coreSchemaFixture(t)
	plainCtx, plain := coreSchemaFixture(t)
	calls := randomCalls()
	// A fixed seed, so that each run makes the same chains.
	rng := rand.New(rand.NewPCG(1, 1))

	for range chains {
		var ctr, expected dagql.ObjectResult[*core.Container]
		require.NoError(t, dag.Select(ctx, dag.Root(), &ctr, fieldSel("container")))
		require.NoError(t, plain.Select(plainCtx, plain.Root(), &expected, fieldSel("container")))
		chain := "container()"
		ranCommand := false
		for range 1 + rng.IntN(maxLength) {
			made := calls[rng.IntN(len(calls))]
			// Some chains would run something, which takes an engine: a file
			// written to a built container is written at once, and a call on a
			// volatile variable set after a command runs that command.
			if made.writesFile && !ranCommand || made.volatile && ranCommand {
				continue
			}
			ranCommand = ranCommand || made.command != nil
			chain += made.text
			var next dagql.ObjectResult[*core.Container]
			require.NoError(t, dag.Select(ctx, ctr, &next, made.sel), chain)
			ctr = next
			if made.command == nil {
				if !made.writesFile {
					var same dagql.ObjectResult[*core.Container]
					require.NoError(t, plain.Select(plainCtx, expected, &same, made.sel), chain)
					expected = same
				}
				continue
			}

			exec := ranExec(t, ctx, dag, ctr)
			under := exec.State.Parent
			require.NoError(t, evaluateContainerMetadata(ctx, under), chain)
			require.NoError(t, evaluateContainerMetadata(plainCtx, expected), chain)
			ran := execCommand(under.Self(), exec.State.Opts.Args, exec.State.Opts.UseEntrypoint)
			require.Equal(t, fmt.Sprintf("%q", made.command(expected.Self())), fmt.Sprintf("%q", ran),
				"the command of %s", chain)
			want, got := imageMetadata(t, plainCtx, expected), imageMetadata(t, ctx, ctr)
			require.Equal(t, want, got, "the image metadata of %s", chain)
			for _, other := range []*core.Container{under.Self(), ctr.Self()} {
				require.Equal(t, expected.Self().Config.Env, other.Config.Env, "the env variables of %s", chain)
				require.Equal(t, expected.Self().VolatileEnv, other.VolatileEnv, "the volatile variables of %s", chain)
			}
		}
	}
}
