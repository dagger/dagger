package idtui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/muesli/termenv"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// renderCacheReason ends a row with the reason its call ran, when the engine
// recorded one. It shows wherever completed rows show (dagui.ShowCompletedVerbosity),
// which is where `dagger trace` starts and a run reaches with -v. A call that
// has no reason, one that was reused, and a row still running add nothing: no
// text and no extra line.
func (r renderer) renderCacheReason(out TermOutput, span *dagui.Span) {
	if r.Verbosity < dagui.ShowCompletedVerbosity {
		return
	}
	reason := cacheReason(r.db, span)
	if reason == "" {
		return
	}
	fmt.Fprint(out, out.String(" "+Diamond+" ").Faint())
	fmt.Fprint(out, out.String(reason).Foreground(termenv.ANSIBrightBlack))
}

// cacheReason is the one-line reason a call ran, from the facts its own span
// recorded about its cache lookup: "ran: argument `ws` was new to the cache".
// It walks nothing: a row that carries no reason costs next to nothing and
// prints nothing, and naming a call that made an input costs one lookup by that
// input's digest (producerCause).
//
// The engine records these facts on the span of a call that ran. They are
// string attributes ("true", or a decimal index), though a trace read back
// from a service can hand them over as real booleans and numbers, so each is
// read in either form.
//
// An own reason says that a cached result matched the call but could not be
// used. A new input says that an input of the call had been the input of no
// recorded call when the lookup ran. That is a fact about the cache at that
// moment and not about history, so it never says an input changed.
func cacheReason(db *dagui.DB, span *dagui.Span) string {
	attrs := span.ExtraAttributes
	if attrToken(attrs, telemetryattrs.CacheOutcomeAttr) != telemetryattrs.CacheOutcomeExecuted ||
		attrToken(attrs, telemetryattrs.CacheContractAttr) != telemetryattrs.CacheContractV1 {
		return ""
	}
	if reason := ownCacheReason(attrs); reason != "" {
		return "ran: " + reason
	}
	indices := newInputIndices(attrs)
	if len(indices) == 0 {
		return ""
	}
	call := span.Call()
	if rerunPhrase(call) != "" {
		// A call keyed to its client, session or call runs again whenever it
		// is asked, so an input being new says nothing about why.
		return ""
	}
	var structural []string
	if raw, ok := attrs.Get(telemetryattrs.CacheStructuralInputsAttr); ok {
		structural = attrTokens(raw)
	}
	return "ran: " + describeNewInputs(db, span, call, indices, structural)
}

// ownCacheReason is why a cached result that matched the call went unused,
// when the engine recorded it. The order is the one the lookup implies: expiry
// removes candidates while they are gathered, so a candidate that survived and
// was refused is what ended the lookup, and a secret or socket the session has
// not loaded is the more actionable of the two refusals.
func ownCacheReason(attrs dagui.SpanAttributes) string {
	switch {
	case attrFlag(attrs, telemetryattrs.CacheMissIncompatibleCandidatesAttr),
		attrFlag(attrs, telemetryattrs.CacheMissRequirementsGrewAttr):
		return "a cached result needs a secret or socket this session has not loaded"
	case attrFlag(attrs, telemetryattrs.CacheMissUnavailablePartsAttr):
		return "a cached result was missing a part that is no longer available"
	case attrFlag(attrs, telemetryattrs.CacheMissSawExpiredAttr):
		return "a cached result was past its freshness window"
	case attrFlag(attrs, telemetryattrs.CacheMissProducerReleasedAttr):
		return "a cached result was released with the session that made it"
	}
	return ""
}

// newInputIndices lists the structural inputs the engine recorded as new to
// the cache: those no recorded call had used (fresh inputs), or the first one
// the cache did not know at all (unknown input), in ascending order.
func newInputIndices(attrs dagui.SpanAttributes) []int {
	var indices []int
	if raw, ok := attrs.Get(telemetryattrs.CacheMissFreshInputsAttr); ok {
		for _, tok := range attrTokens(raw) {
			if n, err := strconv.Atoi(tok); err == nil && n >= 0 {
				indices = append(indices, n)
			}
		}
	}
	if tok := attrToken(attrs, telemetryattrs.CacheMissUnknownInputAttr); tok != "" {
		if n, err := strconv.Atoi(tok); err == nil && n >= 0 {
			indices = append(indices, n)
		}
	}
	if len(indices) < 2 {
		return indices
	}
	slices.Sort(indices)
	return slices.Compact(indices)
}

// inputPlace is a place where a call received inputs that were new to the cache:
// its receiver, its module, an implicit input or an argument. A place can hold
// several of them (the elements of a list), and one input can fill several
// places (a value passed as the receiver and as an argument).
type inputPlace struct {
	receiver bool
	module   bool
	implicit bool
	// name is the name of the argument, or of the implicit input.
	name string
	// digests are the new inputs the place holds, once each, in the order they
	// were recorded.
	digests []string
}

func (p *inputPlace) key() string {
	switch {
	case p.receiver:
		return "receiver"
	case p.module:
		return "module"
	case p.implicit:
		return "implicit:" + p.name
	}
	return "argument:" + p.name
}

// rerunCause is a call that runs again whenever it is asked, and how often.
type rerunCause struct {
	call string
	runs string
}

// describeNewInputs says which inputs were new, and when a call that runs
// again whenever it is asked made one, which. It matches each recorded
// structural-input digest against the digests the call's own payload holds, so
// it never depends on where an input falls in the list. An input no part of
// the payload matches is counted and left unnamed, never guessed at.
//
// Each place is named once, whatever the number of inputs it holds. A place is
// credited to a call that runs again only when every input it holds came from
// that same call.
func describeNewInputs(db *dagui.DB, consumer *dagui.Span, call *callpbv1.Call, indices []int, structural []string) string {
	var places []*inputPlace
	byKey := map[string]*inputPlace{}
	unnamed := 0
	for _, i := range indices {
		dig := ""
		if i < len(structural) {
			dig = structural[i]
		}
		matched := matchInput(call, dig)
		if len(matched) == 0 {
			unnamed++
			continue
		}
		for _, m := range matched {
			place, ok := byKey[m.key()]
			if !ok {
				place = m
				byKey[m.key()] = place
				places = append(places, place)
			}
			if !slices.Contains(place.digests, dig) {
				place.digests = append(place.digests, dig)
			}
		}
	}

	subjects, things := inputSubjects(db, call, places, unnamed)
	verb := "was"
	if things > 1 {
		verb = "were"
	}
	text := joinAnd(subjects) + " " + verb + " new to the cache"

	// Group the places by the call that made their inputs and runs again, in
	// the order the first of each appears.
	var causes []rerunCause
	fed := map[rerunCause][]*inputPlace{}
	covered := 0
	for _, place := range places {
		cause, ok := placeCause(db, consumer, place)
		if !ok {
			continue
		}
		if _, seen := fed[cause]; !seen {
			causes = append(causes, cause)
		}
		fed[cause] = append(fed[cause], place)
		covered++
	}
	if len(causes) == 1 && covered == len(places)+unnamed {
		return text + ", because `" + causes[0].call + "` " + causes[0].runs
	}
	for _, cause := range causes {
		subjects, _ := inputSubjects(db, call, fed[cause], 0)
		text += "; " + joinAnd(subjects) + " came from `" + cause.call + "`, which " + cause.runs
	}
	return text
}

// inputSubjects names what the places and the unnamed inputs are, and counts
// them: the receiver (with its type), the module, implicit inputs, one phrase
// for all the arguments, and the inputs the payload does not place.
func inputSubjects(db *dagui.DB, call *callpbv1.Call, places []*inputPlace, unnamed int) (subjects []string, things int) {
	var arguments []string
	for _, place := range places {
		switch {
		case place.receiver:
			subjects = append(subjects, receiverPhrase(db, call))
		case place.module:
			subjects = append(subjects, "its module")
		case place.implicit:
			subjects = append(subjects, "implicit input `"+place.name+"`")
		default:
			arguments = append(arguments, place.name)
		}
	}
	things = len(subjects) + len(arguments) + unnamed
	switch len(arguments) {
	case 0:
	case 1:
		subjects = append(subjects, "argument `"+arguments[0]+"`")
	default:
		quoted := make([]string, len(arguments))
		for i, a := range arguments {
			quoted[i] = "`" + a + "`"
		}
		subjects = append(subjects, "arguments "+joinAnd(quoted))
	}
	switch {
	case unnamed == 1:
		subjects = append(subjects, "an input")
	case unnamed > 1:
		subjects = append(subjects, fmt.Sprintf("%d inputs", unnamed))
	}
	return subjects, things
}

// matchInput finds where the call received the input with this digest. One
// value can be passed twice, as the receiver and as an argument, so it can
// match more than once.
func matchInput(call *callpbv1.Call, dig string) []*inputPlace {
	if call == nil || dig == "" {
		return nil
	}
	var matched []*inputPlace
	if call.GetReceiverDigest() == dig {
		matched = append(matched, &inputPlace{receiver: true})
	}
	for _, arg := range call.GetArgs() {
		if literalHolds(arg.GetValue(), dig) {
			matched = append(matched, &inputPlace{name: arg.GetName()})
		}
	}
	for _, arg := range call.GetImplicitInputs() {
		if literalHolds(arg.GetValue(), dig) {
			matched = append(matched, &inputPlace{name: arg.GetName(), implicit: true})
		}
	}
	if call.GetModule().GetCallDigest() == dig {
		matched = append(matched, &inputPlace{module: true})
	}
	return matched
}

// literalHolds reports whether a literal, or anything nested in it, carries
// the digest: as a reference to another call, or as the digest a string
// stands for.
func literalHolds(lit *callpbv1.Literal, dig string) bool {
	if lit == nil {
		return false
	}
	switch {
	case lit.GetCallDigest() == dig:
		return true
	case lit.GetDigestedString().GetDigest() == dig:
		return true
	}
	for _, elem := range lit.GetList().GetValues() {
		if literalHolds(elem, dig) {
			return true
		}
	}
	for _, field := range lit.GetObject().GetValues() {
		if literalHolds(field.GetValue(), dig) {
			return true
		}
	}
	return false
}

// receiverPhrase names the object a call was made on by its type when the
// receiver's own call is known.
func receiverPhrase(db *dagui.DB, call *callpbv1.Call) string {
	if typ := receiverType(db, call); typ != "" {
		return "the " + typ + " it was called on"
	}
	return "the object it was called on"
}

// receiverType is the type of the object a call was made on, from the call
// payload of its receiver, or empty when the trace does not hold that payload.
func receiverType(db *dagui.DB, call *callpbv1.Call) string {
	dig := call.GetReceiverDigest()
	if dig == "" {
		return ""
	}
	return db.Calls[dig].GetType().GetNamedType()
}

// placeCause is the call that runs again whenever it is asked and made every
// input of a place, when there is one. It is empty for a place whose inputs
// came from different calls, or from a call that doesn't qualify.
func placeCause(db *dagui.DB, consumer *dagui.Span, place *inputPlace) (rerunCause, bool) {
	var cause rerunCause
	for i, dig := range place.digests {
		c, ok := producerCause(db, consumer, dig)
		if !ok || (i > 0 && c != cause) {
			return rerunCause{}, false
		}
		cause = c
	}
	return cause, len(place.digests) > 0
}

// producerCause says that the call that made an input runs again whenever it
// is asked, when it does: a new input that came from such a call is no
// mystery, the call making it is made again every time.
//
// It is one lookup of the call by its own digest, never of a call that only
// shares an output with it, and it says nothing unless the trace holds a span
// of that call that began no later than the call that took its result. The
// trace can hold several spans of one call, one for each client that made it,
// and any of them tells the same story.
func producerCause(db *dagui.DB, consumer *dagui.Span, dig string) (rerunCause, bool) {
	call := db.Calls[dig]
	if call == nil {
		return rerunCause{}, false
	}
	spans := db.Intervals[dig]
	i := slices.IndexFunc(spans, func(span *dagui.Span) bool { return !span.StartTime.After(consumer.StartTime) })
	if i < 0 {
		return rerunCause{}, false
	}
	runs := rerunPhrase(call)
	if runs == "" && attrToken(spans[i].ExtraAttributes, telemetryattrs.CacheOutcomeAttr) == telemetryattrs.CacheOutcomeUncached {
		// A call that ran without a cache lookup, as its policy asks, runs
		// whenever it is made.
		runs = runsEveryCall
	}
	if runs == "" {
		return rerunCause{}, false
	}
	return rerunCause{call: callLabel(db, call), runs: runs}, true
}

// callLabel is the call as a row names it: its type and field.
func callLabel(db *dagui.DB, call *callpbv1.Call) string {
	if typ := receiverType(db, call); typ != "" {
		return typ + "." + call.GetField()
	}
	return call.GetField()
}

const (
	runsEveryCall    = "runs again on every call"
	runsEverySession = "runs again in every session"
	runsEveryClient  = "runs again for every client"
)

// rerunPhrase says how often a call runs again, from the implicit inputs that
// key it to its client, session or call and the arguments that decide their
// keys. These are the calls the engine reports as session-bound
// (dagql.SessionScopedInput); a name this does not list is read as an ordinary
// call.
//
// An input's name does not say whether it keys the call to its client or to the
// call itself. An argument that asks for a live lookup does: noCache for
// cacheAsRequested:noCache, and noLock for the git lookups the engine wraps in
// dagql.PerCallWhen, which keep the input's name and give the call a key of its
// own when it is true. An input with an empty value keys the call to nothing (a
// git lookup of a full commit), so it is no scope.
func rerunPhrase(call *callpbv1.Call) string {
	for _, input := range call.GetImplicitInputs() {
		name := input.GetName()
		set := input.GetValue().GetString_() != ""
		phrase := ""
		switch {
		case name == "cachePerCall":
			return runsEveryCall
		case name == "cachePerSession", name == "fromSessionScope" && set:
			return runsEverySession
		case name == "cachePerClient", strings.HasPrefix(name, "cachePerClientLock:") && set:
			phrase = runsEveryClient
		case strings.HasPrefix(name, "cacheAsRequested:"):
			phrase = runsEveryClient
			if argTrue(call, strings.TrimPrefix(name, "cacheAsRequested:")) {
				phrase = runsEveryCall
			}
		default:
			continue
		}
		if phrase == runsEveryClient && argTrue(call, "noLock") {
			phrase = runsEveryCall
		}
		return phrase
	}
	return ""
}

func argTrue(call *callpbv1.Call, name string) bool {
	for _, arg := range call.GetArgs() {
		if arg.GetName() == name {
			return arg.GetValue().GetBool()
		}
	}
	return false
}

// token reads an attribute that is a single value, whether it arrived as a
// string or as the boolean or number such a string reads back as.
func attrToken(attrs dagui.SpanAttributes, name string) string {
	if str, ok := attrs.String(name); ok {
		return str
	}
	raw, ok := attrs.Get(name)
	if !ok {
		return ""
	}
	return strings.Trim(string(raw), `"`)
}

func attrFlag(attrs dagui.SpanAttributes, name string) bool {
	return attrToken(attrs, name) == "true"
}

// tokens reads an attribute that is a list of values, each a string or a
// number.
func attrTokens(raw json.RawMessage) []string {
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil
	}
	out := make([]string, len(elems))
	for i, elem := range elems {
		out[i] = strings.Trim(string(elem), `"`)
	}
	return out
}

// joinAnd joins phrases as prose: "a", "a and b", "a, b and c".
func joinAnd(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}
