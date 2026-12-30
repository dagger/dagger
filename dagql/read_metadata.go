package dagql

// ReadMetadata is what a field declares about how a call of it takes part in
// the reads that a module function's call records, so that the call can be
// answered again at another commit of the module's repository. dagql carries
// it from the field to the request that calls it and never names a field
// itself: the schema that installs the field decides.
type ReadMetadata struct {
	// World is what a call of the field tells the run that makes the call of the
	// world outside that run's key, which can change while the key stays the
	// same. Unlike the rest, it is about whether the caller's result can be reused
	// at all, and not only at another commit. A field that is keyed to its session
	// or not cached must have a role, its own or one the rest implies (worldRole).
	World WorldRole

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

	// Repeatable marks a field whose call a plan may make again whatever it takes,
	// as a lookup of a Git ref is: it does nothing but read, runs no one's code but that
	// of an SDK built into the engine, and is given nothing by the client that makes it but
	// the workspace the client is at. A plan makes the call as a client of its own (ReadPlanCall.Client), so a
	// field that finds credentials for its client finds none.
	//
	// A call of one that the function makes itself, and that read the world outside the
	// function's key, is a step whose answer the plan compares, whether or not it takes
	// anything that carries the commit. A result that a plan holds by its recipe is
	// made again where the cache has lost it, if every call of the recipe is of such a
	// field.
	//
	// What such a step reads of the commit it runs at from outside its inputs, as the
	// module that the caller is of, it reads again where a plan makes it, of the commit that
	// the plan is made again for, and its answer is made of that. So the step covers it.
	Repeatable bool

	// PlannedReads marks a field whose hook reads all that a call of it reads of the
	// world, and names the call's result by what it read with a manifest digest, as that
	// of a Git tree with the tags of its remote does. A call of one that the function
	// makes itself is a step whose answer the plan compares, as that of a Repeatable
	// field is. But the call is only planned again, by the plan's own client: its result
	// is what the cache has for the digest, or the digest alone. Where a call has no such
	// digest, the plan has nothing to compare what its hook read of the world by: the call
	// is a step as that of any field is that takes what the commit changes, and a function
	// that made it has no record if the hook read any.
	PlannedReads bool

	// ReadsOwner marks a field that reads what the owner of its receiver has, as the
	// file of a workspace on a client's host does. The client that makes the call is not
	// asked for it and lends it nothing, so a plan makes the call again as the caller of
	// the function, on what the receiver is there. The call is a step of the plan
	// though it is keyed to its session.
	ReadsOwner bool

	// ReadAnswer says what a plan compares of a value that the field returned, where
	// that isn't the whole of the value: the tag that a release tag's ref is, and not the
	// checkout that it is a ref of. Such a result carries the commit still, so the
	// record reads through it as well (PassthroughHandle). With ok false, the result
	// is compared as that of any other field.
	ReadAnswer func(val Typed) (answer string, ok bool)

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

	// ClientEffect marks a field whose call changes what the client of the
	// function is served, so that the calls that follow it see the change, as
	// Query.serveModule serves a module to the client. The field is not
	// cached: each call runs, whatever it did before.
	//
	// A call of it that the function makes itself is a step that a plan makes
	// again: after those that had returned when the function made it, and before
	// all others, since the calls that follow it must find what it served. The
	// step is kept whether or not a later step takes its result.
	//
	// Its resolver says what the call did, as the answer the plan compares
	// (NoteReadAnswer), so that a call at another commit is answered only
	// where the replayed call does the same. A call that reports none leaves
	// no record. What the call reads of the commit from outside its inputs is
	// covered by the step, and that is sound only because the answer is made
	// of what that read decided: what the call served is what the read found.
	// A call that reads what no step can make again marks it
	// (MarkUncheckableRead), which no declaration covers.
	ClientEffect bool
}

// readsCovered is whether what a call of the field reads of the commit it runs
// at, from outside its inputs, is covered by what the field declares, so that
// the call sets no pin by it. It is the one rule for the two places that
// make the call: the collector, for a call the function makes itself and that
// returned (recordRead), and a plan made again for another commit, where the
// call is a step (planReplay.step).
//
// compared is whether the call is a step whose answer the plan compares, which covers it
// for a field that is Repeatable.
func (m ReadMetadata) readsCovered(compared bool) bool {
	return m.AmbientHandle || m.StaticImplementationField || m.CallIdentity || m.ClientEffect || m.ReadsOwner ||
		m.Repeatable && compared
}

// readsWorldAgain is whether a call of the field can read the world where a plan makes it
// again, whatever the call that the plan is of read, so that the plan makes it as a client
// of its own (planReplay.step). It is for a step that is Repeatable, but for a handle that
// is only derived from what the commit changes (takes): that one reads nothing. A hook
// reads what it does (PlannedReads) whether or not the plan compares the call.
func (m ReadMetadata) readsWorldAgain(compared, takes bool) bool {
	return m.PlannedReads || m.Repeatable && (compared || !takes)
}

// readAnswer is what a plan compares of a result that the field returned, if the field
// says that it isn't the whole of it (ReadAnswer).
func (m ReadMetadata) readAnswer(res AnyResult) (string, bool) {
	if m.ReadAnswer == nil || res == nil {
		return "", false
	}
	val, ok := res.DerefValue()
	if !ok || val.Unwrap() == nil {
		return "", false
	}
	return m.ReadAnswer(val.Unwrap())
}
