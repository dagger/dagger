package schema

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A call that sets only image metadata, such as withLabel, changes nothing that
// a command or a file sees (core.ContainerCallKind). The entrypoint, the
// default arguments and the shell are image metadata too, except to a command
// that is made of them. So a command, a write of files or a read of them that
// follows such calls is made below them: on the container they were made on,
// with the other calls since made again. It then is one call for every value of
// the metadata, so no command runs and no file is written again for a new value.
// The result of a command or a write then takes the image metadata of the
// container that the caller made it on, in one call
// (core.ImageMetadataFromField), and that is what the caller gets. A later
// command runs below that call as below the others.

// containerResolver resolves a call of a Container field that returns an object.
type containerResolver[T dagql.Typed, A any] = dagql.NodeFuncHandler[*core.Container, A, dagql.ObjectResult[T]]

// volatileArgs are the arguments of a resolver that its recorded call doesn't
// hold, so a call that is made again has to be given them.
type volatileArgs interface {
	volatileInputs() []dagql.NamedInput
}

func (args containerExecArgs) volatileInputs() []dagql.NamedInput {
	if !args.TransparentHugePages {
		return nil
	}
	return []dagql.NamedInput{{Name: "transparentHugePages", Value: dagql.Boolean(true)}}
}

// commandParts are the parts of a command that a container holds for the calls
// that run one.
type commandParts uint8

const (
	entrypointPart commandParts = 1 << iota
	defaultArgsPart
	// shellPart is the default terminal command, which withRun runs its script
	// with.
	shellPart
)

// commandReader is the arguments of a call that runs a command. The other calls
// read none of these parts.
type commandReader interface {
	commandPartsRead() commandParts
}

func (args containerExecArgs) commandPartsRead() (read commandParts) {
	if args.usesEntrypoint() {
		read |= entrypointPart
	}
	if len(args.Args) == 0 {
		read |= defaultArgsPart
	}
	return read
}

// withRun makes its command of the shell and its script. Its withExec takes
// neither the entrypoint nor the default arguments.
func (containerWithRunArgs) commandPartsRead() commandParts {
	return shellPart
}

// commandPartsWritten are the parts of the container's command that the
// recorded call of a command setter writes.
func commandPartsWritten(frame *dagql.ResultCall) commandParts {
	switch frame.Field {
	case "withShell", "withDefaultTerminalCmd":
		return shellPart
	case "withDefaultArgs", "withoutDefaultArgs":
		return defaultArgsPart
	case "withEntrypoint", "withoutEntrypoint":
		for _, arg := range frame.Args {
			if arg.Name == "keepDefaultArgs" && arg.Value.BoolValue {
				return entrypointPart
			}
		}
		return entrypointPart | defaultArgsPart
	}
	// A setter that isn't named here writes all of them, so it moves only above
	// a command that reads none.
	return entrypointPart | defaultArgsPart | shellPart
}

// containerResult makes the resolver of a call that returns a container return
// it as the result of the current call, as runsBelowImageMetadata takes it.
func containerResult[A any](resolve dagql.NodeFuncHandler[*core.Container, A, *core.Container]) containerResolver[*core.Container, A] {
	return func(ctx context.Context, parent dagql.ObjectResult[*core.Container], args A) (inst dagql.ObjectResult[*core.Container], _ error) {
		ctr, err := resolve(ctx, parent, args)
		if err != nil {
			return inst, err
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, fmt.Errorf("failed to get server: %w", err)
		}
		return dagql.NewObjectResultForCurrentCall(ctx, srv, ctr)
	}
}

// runsBelowImageMetadata wraps the resolver of a command, of a write of files or
// of a read of them, so that it is made below the calls that set only image
// metadata. Where the call returns a container, that gets the metadata of the
// one it was made on.
//
// The call that is made below them shows no span, so the caller's own stands
// for it: it shows as cached when that call was a cache hit, and what that
// call's result has still to run shows under it.
func runsBelowImageMetadata[T dagql.Typed, A any](resolve containerResolver[T, A]) containerResolver[T, A] {
	return func(ctx context.Context, parent dagql.ObjectResult[*core.Container], args A) (inst dagql.ObjectResult[T], _ error) {
		split, found, err := splitImageMetadata(ctx, parent, args)
		if err != nil {
			return inst, err
		}
		if !found {
			return resolve(ctx, parent, args)
		}
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, fmt.Errorf("failed to get server: %w", err)
		}
		if err := split.callBelow(ctx, srv, args, &inst); err != nil {
			return inst, err
		}
		dagql.AnsweredBy(ctx, inst)
		below, ok := any(inst).(dagql.ObjectResult[*core.Container])
		if !ok {
			return inst, nil
		}
		ctr, err := split.withImageMetadata(ctx, srv, below, parent)
		if err != nil {
			return inst, err
		}
		return any(ctr).(dagql.ObjectResult[T]), nil
	}
}

// containerCalls are the calls that made a container, from the oldest one that a
// call runs below up.
type containerCalls struct {
	// baseID is the result ID of the container that that call was made on.
	baseID uint64
	// repeat are the calls above it that stay below the call, oldest first.
	repeat []*dagql.ResultCall
	// copied is the call that gave the container the image metadata of another
	// (core.ImageMetadataFromField), when one is among them, or nil.
	copied *dagql.ResultCall
	// copiedRead are the parts of the command that the call reads as copied
	// gave them: no call above it that stays below the call sets them.
	copiedRead commandParts
	// copiedIsLast is whether no call above copied sets image metadata, so that
	// the container still has what copied's source has.
	copiedIsLast bool
}

// splitImageMetadata walks the calls that made ctr back to the first one that a
// call with args on ctr stays above, and splits them. It reads
// what the cache recorded of each call and loads no container. It reports false
// when the call runs below none of them.
func splitImageMetadata(ctx context.Context, ctr dagql.ObjectResult[*core.Container], args any) (split containerCalls, found bool, _ error) {
	frame, err := ctr.ResultCall()
	if err != nil {
		return split, false, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return split, false, err
	}
	var readByCall commandParts
	if reader, ok := args.(commandReader); ok {
		readByCall = reader.commandPartsRead()
	}
	// read is what of the container's command is read, by this call or by one
	// that stays below it: a setter of any of it stays too, as the order of the
	// two matters. kept is what the setters that stay write.
	read, kept := readByCall, commandParts(0)
	var calls []*dagql.ResultCall // newest first
	var below []bool              // whether the call runs below each of calls
	depth := 0                    // how many of calls reach the oldest that it runs below
	metadataSet := false          // whether one of calls sets image metadata
	for frame != nil {
		kind := containerCallKind(frame)
		if kind == core.ContainerCallStops || kind == core.ContainerCallRunsBelow {
			break
		}
		runsBelow := kind == core.ContainerCallSetsImageMetadata || kind == core.ContainerCallCopiesImageMetadata
		if kind == core.ContainerCallSetsCommand {
			writes := commandPartsWritten(frame)
			if runsBelow = writes&read == 0; !runsBelow {
				read |= writes
				kept |= writes
			}
		}
		calls = append(calls, frame)
		below = append(below, runsBelow)
		if runsBelow {
			depth = len(calls)
		}
		if kind == core.ContainerCallCopiesImageMetadata {
			// It set all of the image metadata, so no older call says any.
			split.copied = frame
			split.copiedRead = readByCall &^ kept
			split.copiedIsLast = !metadataSet
			break
		}
		metadataSet = metadataSet || kind != core.ContainerCallRepeatable
		frame = cache.ReceiverCall(frame)
	}
	if depth == 0 {
		return split, false, nil
	}
	split.baseID = calls[depth-1].Receiver.ResultID
	for i := depth - 1; i >= 0; i-- {
		if !below[i] {
			split.repeat = append(split.repeat, calls[i])
		}
	}
	return split, true, nil
}

// containerCallKind is the kind of a recorded call that made a container. A call
// of a module's function, an element of a list and a call that was made on no
// result of the cache stay where they are.
func containerCallKind(frame *dagql.ResultCall) core.ContainerCallKind {
	if frame.Module != nil || frame.Nth != 0 || frame.Receiver == nil || frame.Receiver.ResultID == 0 {
		return core.ContainerCallStops
	}
	kind, _ := core.ContainerCallKindOf(frame.Field)
	return kind
}

// callBelow makes the current call again, into dest, on the container that
// split's calls give without the ones that set image metadata.
func (split containerCalls) callBelow(ctx context.Context, srv *dagql.Server, args, dest any) error {
	base, err := loadContainer(ctx, srv, split.baseID)
	if err != nil {
		return fmt.Errorf("load the container under image metadata: %w", err)
	}
	setters, err := split.copiedSetters(ctx, srv, base)
	if err != nil {
		return err
	}
	ctr, err := repeatContainerCalls(ctx, srv, base, append(setters, split.repeat...))
	if err != nil {
		return err
	}
	var volatile []dagql.NamedInput
	if withVolatile, ok := args.(volatileArgs); ok {
		volatile = withVolatile.volatileInputs()
	}
	frame := dagql.CurrentCall(ctx)
	if frame.Field == "withExec" {
		// The command's resource readings are the caller's withExec's to show.
		// The withExec of a withRun shows its own.
		shown, err := frame.RecipeDigest(ctx)
		if err != nil {
			return fmt.Errorf("compute the withExec call digest: %w", err)
		}
		ctx = core.ContextWithShownExecCall(ctx, shown)
	}
	return selectCallAgain(ctx, srv, ctr, dest, frame, volatile...)
}

// copiedSetters are the calls to make on base, oldest first, so that what the
// call reads of the command is as split.copied gave it: the calls that set those
// parts on the container it took them from. There are none when base has them so
// already, as the result of an earlier command that read them does.
func (split containerCalls) copiedSetters(ctx context.Context, srv *dagql.Server, base dagql.ObjectResult[*core.Container]) ([]*dagql.ResultCall, error) {
	if split.copiedRead == 0 {
		return nil, nil
	}
	from := copiedSource(split.copied)
	if from == nil {
		return nil, fmt.Errorf("the recorded %s call names no container", core.ImageMetadataFromField)
	}
	source, err := loadContainer(ctx, srv, from.ResultID)
	if err != nil {
		return nil, fmt.Errorf("load the container that image metadata was taken from: %w", err)
	}
	for _, ctr := range []dagql.ObjectResult[*core.Container]{base, source} {
		if err := evaluateContainerMetadata(ctx, ctr); err != nil {
			return nil, err
		}
	}
	if commandPartsDiffering(base.Self(), source.Self(), split.copiedRead) == 0 {
		return nil, nil
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	// The calls of every part that is read, not only of the ones that differ:
	// setting the entrypoint again resets the default arguments, so a later
	// setter of those has to follow it although base has what that one set.
	return commandSetterCalls(cache, cache.RefCall(from), split.copiedRead), nil
}

// copiedSource is the container that the recorded call frame of
// core.ImageMetadataFromField took image metadata from.
func copiedSource(frame *dagql.ResultCall) *dagql.ResultCallRef {
	for _, arg := range frame.Args {
		if arg.Name == "container" && arg.Value != nil {
			return arg.Value.ResultRef
		}
	}
	return nil
}

// commandPartsDiffering are those of parts that a and b don't hold alike.
func commandPartsDiffering(a, b *core.Container, parts commandParts) (differ commandParts) {
	if !slices.Equal(a.Config.Entrypoint, b.Config.Entrypoint) {
		differ |= entrypointPart
	}
	if a.DefaultArgs != b.DefaultArgs || !slices.Equal(a.Config.Cmd, b.Config.Cmd) {
		differ |= defaultArgsPart
	}
	if !reflect.DeepEqual(a.DefaultTerminalCmd, b.DefaultTerminalCmd) {
		differ |= shellPart
	}
	return differ & parts
}

// commandSetterCalls are the calls, oldest first, that set one of parts of the
// command of the container that frame made, back to a call that brings a command
// of its own.
func commandSetterCalls(cache *dagql.Cache, frame *dagql.ResultCall, parts commandParts) (setters []*dagql.ResultCall) {
	for frame != nil && containerCallKind(frame) != core.ContainerCallStops {
		switch containerCallKind(frame) {
		case core.ContainerCallCopiesImageMetadata:
			frame = cache.RefCall(copiedSource(frame))
			continue
		case core.ContainerCallSetsCommand:
			if writes := commandPartsWritten(frame); writes&parts != 0 {
				setters = append(setters, frame)
				parts |= writes
			}
		}
		frame = cache.ReceiverCall(frame)
	}
	slices.Reverse(setters)
	return setters
}

// withImageMetadata gives below, the result of the call that was made under
// image metadata, that of ctr, the container the caller made the call on.
func (split containerCalls) withImageMetadata(ctx context.Context, srv *dagql.Server, below, ctr dagql.ObjectResult[*core.Container]) (res dagql.ObjectResult[*core.Container], _ error) {
	// The call of withRun gives what its withExec gave, which may have taken
	// metadata already. All of that is replaced here, so one call does for both.
	frame, err := below.ResultCall()
	if err != nil {
		return res, err
	}
	if containerCallKind(frame) == core.ContainerCallCopiesImageMetadata {
		below, err = loadContainer(ctx, srv, frame.Receiver.ResultID)
		if err != nil {
			return res, fmt.Errorf("load the container under image metadata: %w", err)
		}
	}
	if split.copiedIsLast {
		// ctr has what split.copied's source has, so the result takes it from
		// there too. Along a chain of commands, each such result then refers to
		// the same source, and not to the result before it.
		return res, selectCallAgain(ctx, srv, below, &res, split.copied)
	}
	id, err := ctr.ID()
	if err != nil {
		return res, err
	}
	return res, srv.Select(ctx, below, &res, dagql.Selector{
		Field:       core.ImageMetadataFromField,
		Args:        []dagql.NamedInput{{Name: "container", Value: dagql.NewID[*core.Container](id)}},
		View:        dagql.CurrentCall(ctx).View,
		NoTelemetry: true,
	})
}

// loadContainer loads the container of a result ID.
func loadContainer(ctx context.Context, srv *dagql.Server, resultID uint64) (ctr dagql.ObjectResult[*core.Container], _ error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return ctr, err
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return ctr, err
	}
	res, err := cache.LoadResultByResultID(ctx, clientMetadata.SessionID, srv, resultID)
	if err != nil {
		return ctr, err
	}
	ctr, ok := res.(dagql.ObjectResult[*core.Container])
	if !ok {
		return ctr, fmt.Errorf("result %d is %T", resultID, res)
	}
	return ctr, nil
}

// repeatContainerCalls makes each of calls again, the first on ctr and each
// other on the result of the one before it.
func repeatContainerCalls(ctx context.Context, srv *dagql.Server, ctr dagql.ObjectResult[*core.Container], calls []*dagql.ResultCall) (dagql.ObjectResult[*core.Container], error) {
	for _, frame := range calls {
		var next dagql.ObjectResult[*core.Container]
		if err := selectCallAgain(ctx, srv, ctr, &next, frame); err != nil {
			return ctr, err
		}
		ctr = next
	}
	return ctr, nil
}

// selectCallAgain makes the call of frame on ctr. It shows no span: the calls
// that the caller made are the ones to show.
func selectCallAgain(ctx context.Context, srv *dagql.Server, ctr dagql.ObjectResult[*core.Container], dest any, frame *dagql.ResultCall, volatile ...dagql.NamedInput) error {
	sel, err := dagql.SelectorFromCall(ctx, frame, ctr)
	if err != nil {
		return fmt.Errorf("make %s again: %w", frame.Field, err)
	}
	sel.Args = append(sel.Args, volatile...)
	sel.NoTelemetry = true
	return srv.Select(ctx, ctr, dest, sel)
}
