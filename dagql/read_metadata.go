package dagql

// ReadMetadata is what a field declares about how a call of it takes part in
// the reads that a module function's call records, so that the call can be
// answered again at another commit of the module's repository. dagql carries
// it from the field to the request that calls it and never names a field
// itself: the schema that installs the field decides.
type ReadMetadata struct {
	// PinCaller marks a field whose call dispatches module functions inside
	// the resolver, as Check.pass and Generator.changeset do. What it
	// returns depends on those functions' code and reads, which the calling
	// function's own record cannot replay, so the caller stays at the commit
	// it ran at, whether or not the receiver carries anything of its
	// revision.
	PinCaller bool

	// PassthroughHandle marks a field whose result, in a call a function's
	// record keeps (one that takes a value carrying the commit, or runs a
	// module function), carries the commit still: a directory of a workspace
	// seen as a path of it, an object of the module that holds the
	// workspace. The record reads through such a result, as it does through
	// its receiver, and keeps no answer for it. The result of any other kept
	// call is a value the record compares: its answer.
	PassthroughHandle bool

	// PlanHook marks a field that runs a module function, and makes the
	// call of it one that records what it reads (ReadPlanHook).
	PlanHook ReadPlanHook

	// AmbientHandle marks a field that returns a handle to the commit the
	// function runs at without taking it as an input, as Query.currentModule
	// does: the module the function is served from. Its call is a handle
	// step on the root, and what it reads of the commit is covered, since a
	// plan makes the call again under the context of the commit it is made
	// for (ReadPlanCall.Context), where it returns that commit's handle. The
	// field is a PassthroughHandle as well.
	AmbientHandle bool

	// StaticImplementationField marks a field of a handle whose value the
	// function's implementation fixes, whatever the commit it runs at, as
	// CurrentModule.sourceSubpath does. A call of it on a result that carries
	// the commit is a derivation, with no answer, and its result carries
	// nothing of the commit: what it read is covered, and a function that
	// returns the result has a record.
	StaticImplementationField bool

	// HandleIdentity marks a field that hands a handle through: a handle's ID
	// (<Type>.id), and loading a result from its ID (load<Type>FromID,
	// Query.node). A call of it that the function makes itself is no step, and
	// sets no pin because it takes a result that carries the commit or is not
	// cached: the result it returns is the one its ID names. What it reads of
	// the commit from outside its inputs still sets a pin, and so does an ID
	// that names a recipe and not a handle, taken or returned, since the
	// recipe of a result of the commit names that commit.
	HandleIdentity bool

	// CallIdentity marks a field whose result the call's own key and slots fix,
	// as Query.currentFunctionCall and Query.currentNode do: the function that
	// is called, and the inputs it is called with. A call of it that the
	// function makes itself is no step, and what it reads of the commit from
	// outside its inputs is covered by that key.
	CallIdentity bool
}

// readsCovered is whether what a call of the field reads of the commit it runs
// at, from outside its inputs, is covered by what the field declares, so that
// the call sets no pin by it. It is the one rule for the two places that
// make the call: the collector, for a call the function makes itself and that
// returned (recordRead), and a plan made again for another commit, where the
// call is a step (replayReadStep).
func (m ReadMetadata) readsCovered() bool {
	return m.AmbientHandle || m.StaticImplementationField || m.CallIdentity
}
