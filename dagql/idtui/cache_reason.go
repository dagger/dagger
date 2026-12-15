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
// It reads no other call's facts and walks nothing, so a row that carries no
// reason costs next to nothing and prints nothing.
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
	return "ran: " + describeNewInputs(db, call, indices, structural)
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

// newInput is one input of a call that was new to the cache, named by where the
// call received it.
type newInput struct {
	receiver bool
	module   bool
	// argument is the name of the argument, or of the implicit input, that
	// carried it.
	argument string
	implicit bool
	// digest is the input's structural digest, which finds the call that
	// returned it.
	digest string
}

// describeNewInputs says which inputs were new. It matches each recorded
// structural-input digest against the digests the call's own payload holds, so
// it never depends on where an input falls in the list. An input no part of
// the payload matches is counted and left unnamed, never guessed at.
func describeNewInputs(db *dagui.DB, call *callpbv1.Call, indices []int, structural []string) string {
	var inputs []newInput
	unnamed := 0
	for _, i := range indices {
		if i >= len(structural) {
			unnamed++
			continue
		}
		matched := matchInput(call, structural[i])
		if len(matched) == 0 {
			unnamed++
			continue
		}
		inputs = append(inputs, matched...)
	}

	var subjects []string
	var arguments []string
	var because []string
	seenBecause := map[string]bool{}
	for _, in := range inputs {
		switch {
		case in.receiver:
			subjects = append(subjects, receiverPhrase(db, call))
		case in.module:
			subjects = append(subjects, "its module")
		case in.implicit:
			subjects = append(subjects, "implicit input `"+in.argument+"`")
		default:
			arguments = append(arguments, in.argument)
		}
		if why := producerRerunReason(db, in.digest); why != "" && !seenBecause[why] {
			seenBecause[why] = true
			because = append(because, why)
		}
	}
	arguments = uniqueStrings(arguments)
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

	verb := "was"
	if len(inputs)+unnamed > 1 {
		verb = "were"
	}
	text := joinAnd(subjects) + " " + verb + " new to the cache"
	if len(because) > 0 {
		text += ", because " + strings.Join(because, "; ")
	}
	return text
}

// matchInput finds where the call received the input with this digest. One
// value can be passed twice, as the receiver and as an argument, so it can
// match more than once.
func matchInput(call *callpbv1.Call, dig string) []newInput {
	if call == nil || dig == "" {
		return nil
	}
	var matched []newInput
	if call.GetReceiverDigest() == dig {
		matched = append(matched, newInput{receiver: true, digest: dig})
	}
	for _, arg := range call.GetArgs() {
		if literalHolds(arg.GetValue(), dig) {
			matched = append(matched, newInput{argument: arg.GetName(), digest: dig})
		}
	}
	for _, arg := range call.GetImplicitInputs() {
		if literalHolds(arg.GetValue(), dig) {
			matched = append(matched, newInput{argument: arg.GetName(), implicit: true, digest: dig})
		}
	}
	if call.GetModule().GetCallDigest() == dig {
		matched = append(matched, newInput{module: true, digest: dig})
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
// that returned it, or empty when the trace does not hold that call.
func receiverType(db *dagui.DB, call *callpbv1.Call) string {
	dig := call.GetReceiverDigest()
	if dig == "" {
		return ""
	}
	return db.Call(dig).GetType().GetNamedType()
}

// producerRerunReason says why the call that returned an input runs again
// whenever it is asked, when it does: a new input that came from such a call
// is no mystery, the call making it is made again every time. It resolves the
// digest to a call the trace holds (by the call's own digest, or by the digest
// of the value it returned), and reports nothing for one it cannot find.
func producerRerunReason(db *dagui.DB, dig string) string {
	producer := db.Call(dig)
	if producer == nil {
		return ""
	}
	phrase := rerunPhrase(producer)
	if phrase == "" && ranUncached(db, producer.GetDigest()) {
		phrase = "runs again on every call"
	}
	if phrase == "" {
		return ""
	}
	return "`" + callLabel(db, producer) + "` " + phrase
}

// ranUncached reports whether a call of this digest ran without a cache lookup,
// which its policy asks for, so that it runs again whenever it is made.
func ranUncached(db *dagui.DB, dig string) bool {
	for _, span := range db.Intervals[dig] {
		if attrToken(span.ExtraAttributes, telemetryattrs.CacheOutcomeAttr) == telemetryattrs.CacheOutcomeUncached {
			return true
		}
	}
	return false
}

// callLabel is the call as a row names it: its type and field.
func callLabel(db *dagui.DB, call *callpbv1.Call) string {
	if typ := receiverType(db, call); typ != "" {
		return typ + "." + call.GetField()
	}
	return call.GetField()
}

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
	const (
		everyCall    = "runs again on every call"
		everySession = "runs again in every session"
		everyClient  = "runs again for every client"
	)
	for _, input := range call.GetImplicitInputs() {
		name := input.GetName()
		set := input.GetValue().GetString_() != ""
		phrase := ""
		switch {
		case name == "cachePerCall":
			return everyCall
		case name == "cachePerSession", name == "fromSessionScope" && set:
			return everySession
		case name == "cachePerClient", strings.HasPrefix(name, "cachePerClientLock:") && set:
			phrase = everyClient
		case strings.HasPrefix(name, "cacheAsRequested:"):
			phrase = everyClient
			if argTrue(call, strings.TrimPrefix(name, "cacheAsRequested:")) {
				phrase = everyCall
			}
		default:
			continue
		}
		if phrase == everyClient && argTrue(call, "noLock") {
			phrase = everyCall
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

func uniqueStrings(s []string) []string {
	seen := make(map[string]bool, len(s))
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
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
