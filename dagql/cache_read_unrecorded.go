package dagql

// Why a call of a module function left no record of what it read that answers a call at
// another commit, as a fixed code that a span reports (CacheDecision.ReadUnrecorded). The
// detail of each stays in the engine's log: a code names the rule that ended the function's
// chance of one, and no value of the call.
const (
	// ReadUnrecordedHookDeclined: the field's hook said the call can leave no
	// record (ReadPlanHook.Prepare returned nothing), or has no use for one, as
	// it read no commit and nothing of the world (ReadPlanCall.OnlyWorld).
	ReadUnrecordedHookDeclined = "hook_declined"
	// ReadUnrecordedHookFailed: the hook failed, and the call ran without a
	// collector.
	ReadUnrecordedHookFailed = "hook_failed"
	// ReadUnrecordedKeyedToSession: the call is keyed to its session, as a
	// function with a cache policy of "session" or "never" is: it is made
	// again in every session, so no record of it answers a call at another
	// commit, and its hook is not asked.
	ReadUnrecordedKeyedToSession = "keyed_to_session"
	// ReadUnrecordedInputsNotKeyable: the inputs the hook gave cannot key a
	// record: one has no entry or no answer, two are one result, or one is
	// both a slot and an input.
	ReadUnrecordedInputsNotKeyable = "inputs_not_keyable"

	// ReadUnrecordedPlanFailed: a call the function made failed to be planned.
	ReadUnrecordedPlanFailed = "call_failed_to_be_planned"
	// ReadUnrecordedPinCaller: the function called a field that runs module
	// functions in its resolver (ReadMetadata.PinCaller).
	ReadUnrecordedPinCaller = "pin_caller"
	// ReadUnrecordedUncheckableRead: the function read what no plan made again
	// at another commit can check (MarkUncheckableRead).
	ReadUnrecordedUncheckableRead = "uncheckable_read"
	// ReadUnrecordedAmbientRevision: a call read the commit it runs at from
	// outside its inputs (MarkAmbientRevision), and no declaration of its
	// field covers it.
	ReadUnrecordedAmbientRevision = "ambient_revision"
	// ReadUnrecordedRecipeID: a call took or returned an ID that names a
	// recipe, and not a handle.
	ReadUnrecordedRecipeID = "recipe_id"
	// ReadUnrecordedResolverNotCached: the call that takes the commit is made
	// by a resolver that is not cached.
	ReadUnrecordedResolverNotCached = "resolver_not_cached"
	// ReadUnrecordedNotCachedUnderOwnKey: the call that takes the commit, or
	// runs a module function, is not cached under its own key.
	ReadUnrecordedNotCachedUnderOwnKey = "not_cached_under_own_key"
	// ReadUnrecordedCallFailed: the call that takes the commit, or runs a
	// module function, failed.
	ReadUnrecordedCallFailed = "call_failed"
	// ReadUnrecordedListItem: the call that takes the commit selects an item of
	// a list.
	ReadUnrecordedListItem = "list_item"
	// ReadUnrecordedStepNotExpressible: the call takes the commit where its
	// step cannot say so, inside a list or an object, or by an input of its
	// hooks.
	ReadUnrecordedStepNotExpressible = "step_not_expressible"
	// ReadUnrecordedSensitiveArgument: an argument of the call is sensitive,
	// which a plan cannot keep.
	ReadUnrecordedSensitiveArgument = "sensitive_argument"
	// ReadUnrecordedNoEntry: the call that takes the commit returned a result
	// with no entry.
	ReadUnrecordedNoEntry = "no_entry"
	// ReadUnrecordedUnrecipeableInput: the call takes a result that cannot be
	// kept as a recipe.
	ReadUnrecordedUnrecipeableInput = "unrecipeable_input"
	// ReadUnrecordedUnkeyableStep: the step of a call cannot be keyed.
	ReadUnrecordedUnkeyableStep = "unkeyable_step"
	// ReadUnrecordedUnkeepableAnswer: the answer of a read cannot be kept.
	ReadUnrecordedUnkeepableAnswer = "unkeepable_answer"
	// ReadUnrecordedReadDiffersWhenRepeated: a read returned differently when
	// the function made it twice.
	ReadUnrecordedReadDiffersWhenRepeated = "read_differs_when_repeated"
	// ReadUnrecordedTwoReadsOneResult: two reads returned one result that the
	// plan has a place for.
	ReadUnrecordedTwoReadsOneResult = "two_reads_one_result"
	// ReadUnrecordedPlanTooLarge: the function made more calls than a plan keeps
	// (ErrReadPlanTooLarge).
	ReadUnrecordedPlanTooLarge = "plan_too_large"
	// ReadUnrecordedHandedThroughAmbiguously: a call handed a result through
	// that the plan holds in more than one way.
	ReadUnrecordedHandedThroughAmbiguously = "handed_through_ambiguously"

	// ReadUnrecordedReturnedCommitValue: the function returned a value of the
	// commit.
	ReadUnrecordedReturnedCommitValue = "returned_commit_value"
	// ReadUnrecordedReturnedHoldsCommit: the function returned a value that
	// holds one of the commit.
	ReadUnrecordedReturnedHoldsCommit = "returned_value_holds_commit"
	// ReadUnrecordedHookCannotReturn: the hook cannot say whether the returned
	// value can be given again.
	ReadUnrecordedHookCannotReturn = "hook_cannot_say_if_returned"
	// ReadUnrecordedBoundToSession: the function's result is bound to its
	// session.
	ReadUnrecordedBoundToSession = "bound_to_session"
	// ReadUnrecordedReuseDeclined: the call declined reuse of its result
	// (DeclineReuse), or the function made a call that did. No call is answered
	// with such a result: not by the call's own recipe, and not by a record of
	// what the function read, whose value can come from it.
	ReadUnrecordedReuseDeclined = "reuse_declined"
	// ReadUnrecordedWorldRead: the function read something outside the engine, or
	// the workspace it was given, that no call of its plan reads again.
	ReadUnrecordedWorldRead = "world_read"
	// ReadUnrecordedPlanUnmakeable: what the function read cannot be made a
	// plan.
	ReadUnrecordedPlanUnmakeable = "plan_unmakeable"
	// ReadUnrecordedRecordRefused: the cache refused the record.
	ReadUnrecordedRecordRefused = "record_refused"
	// ReadUnrecordedNotKept: the cache kept no record, as the function's result has left
	// it, or the plans that it keeps of the function are others.
	ReadUnrecordedNotKept = "record_not_kept"
	// ReadUnrecordedAdopted: another run of the call landed first, so the
	// function's value was discarded for that run's.
	ReadUnrecordedAdopted = "adopted_entry"
)

// readUnrecorded is why a call of a module function left no such record: a fixed
// code, the call of the function that ended its chance of a record when a
// call it made did (Type.field), and, for a function whose collector ended it,
// the detail that goes to the log. The zero value is a function that has one.
type readUnrecorded struct {
	code   string
	call   string
	detail string
	// sameCall is whether the function has a record all the same, which answers no call but
	// the same one (ReadCollector.narrowed).
	sameCall bool
}

// readCallName is the call of a request as the type of its receiver and its
// field, which a schema names.
func readCallName(req *CallRequest) string {
	switch {
	case req == nil || req.ResultCall == nil:
		return ""
	case req.ReceiverTypeName != "":
		return req.ReceiverTypeName + "." + req.Field
	default:
		return req.Field
	}
}
