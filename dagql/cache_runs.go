package dagql

import (
	"context"
	"fmt"
	"slices"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// A step that doesn't follow from its inputs (ResultCall.canDiffer) can give
// another result each time it runs, so each entry of it holds a value of its
// own: its V names the run that made the value. Such a call's K answers the
// call, by posting its entry and keeping its term, and joins no class, and its
// term's output is never joined to another's.

// canDiffer reports whether another run of the step frame calls could give
// another result. A frame that doesn't declare otherwise can.
func (frame *ResultCall) canDiffer() bool {
	return frame == nil || !frame.FollowsFromInputs
}

// clearDeclarationOverOpenInputs has a call that takes an open input not follow
// from its inputs. An input written inline that can differ names no value: the
// call's K, taken over the recipe of that input, finds a result and names none,
// since another run of the input gives another. Its result is a run's own.
func (frame *ResultCall) clearDeclarationOverOpenInputs() {
	if frame != nil && frame.FollowsFromInputs && frame.takesOpenInput() {
		frame.FollowsFromInputs = false
	}
}

// takesOpenInput reports whether frame refers to a call written inline that can
// differ. Such a call that takes one itself can differ too, so frame's own
// references say it.
func (frame *ResultCall) takesOpenInput() bool {
	open := func(ref *ResultCallRef) bool {
		return ref != nil && ref.Call != nil && ref.Call.canDiffer()
	}
	if open(frame.Receiver) || frame.Module != nil && open(frame.Module.ResultRef) {
		return true
	}
	var openIn func(*ResultCallLiteral) bool
	openArgs := func(args []*ResultCallArg) bool {
		return slices.ContainsFunc(args, func(arg *ResultCallArg) bool {
			return arg != nil && openIn(arg.Value)
		})
	}
	openIn = func(lit *ResultCallLiteral) bool {
		return lit != nil && (open(lit.ResultRef) || slices.ContainsFunc(lit.ListItems, openIn) || openArgs(lit.ObjectFields))
	}
	return openArgs(frame.Args) || openArgs(frame.ImplicitInputs)
}

// callCanDifferLocked reports whether frame's call can name another value than
// res's under its key and its term: the call can differ, or res's own step can.
// Such a call joins no class with res, whether it is res's own call or one that
// returned it: its key only finds res, and its term is one that can differ. own is
// the frame that res takes where it has none yet, as a publication indexes it
// before storing it, and else nil. Requires egraphMu.
func callCanDifferLocked(frame *ResultCall, res *sharedResult, own *ResultCall) bool {
	if held := res.loadResultCall(); held != nil {
		own = held
	}
	return frame.canDiffer() || own.canDiffer()
}

// runValue is the V of res, an entry of a call that can differ: the run that
// made its value, which res's number and the count of its replacements name in
// this cache. The call is no part of it: the call's K is taken over its inputs'
// names, which another cache that receives the run need not have.
func (c *Cache) runValue(res *sharedResult) digest.Digest {
	return c.ownRunName(res).Value()
}

// RunName names a run (protocol.RunName).
type RunName = protocol.RunName

// ownRunName names the run that res's own step makes: by this cache, res's
// number and the count of its replacements.
func (c *Cache) ownRunName(res *sharedResult) RunName {
	id := c.ReportedIdentity().ID
	if id == "" {
		// A cache with no database has no identity, and its numbers last as
		// long as its process.
		id = c.traceBootID
	}
	return RunName{Cache: protocol.CacheID(id), Number: uint64(res.id), Replacements: res.replacements}
}

// findsOnly reports whether extras labels dig a digest that only finds a
// result: one made from what a call was given, not from what its result holds
// (call.ExtraDigestLabelLookupOnly, ExtraDigestLabelPlatform), or one an ID
// names the value it was taken over by (call.ExtraDigestLabelValue). It is
// posted for lookups, and joins no class.
func findsOnly(extras []call.ExtraDigest, dig digest.Digest) bool {
	return protocol.FindsOnly(extras, dig)
}

// valueOfExtras is the value digest an ID's extra digests name, or none.
func valueOfExtras(extras []call.ExtraDigest) digest.Digest {
	for _, extra := range extras {
		if extra.Label == call.ExtraDigestLabelValue {
			return extra.Digest
		}
	}
	return ""
}

// JoinableContentDigest is ContentDigest, or none where that digest only
// finds the result (findsOnly): the content digest that says two results are
// one value. A digest derived from an input's must take this one, since one
// that only finds the input says nothing of what it holds.
//
// A digest derived from inputs' content digests, as Directory.withDirectory's
// is, says no more than the classes do over inputs counted by V or by a
// digest of their bytes, so it may join. A content digest of one path of a
// snapshot (core.GetContentHashFromDirectory) covers that path alone, and is
// no proof that two results are equal; it joins as it always has.
func (frame *ResultCall) JoinableContentDigest() digest.Digest {
	content := frame.ContentDigest()
	if content == "" || findsOnly(frame.ExtraDigests, content) {
		return ""
	}
	return content
}

// runValueApart returns the V of res, which holds frame, where a
// content-preferred digest must name it by that: its call can differ, so
// another run's result has its recipe, and no content digest of frame says
// what it holds. asCode is for the module whose code a call runs, which its
// implementation digest does name (ExtraDigestLabelLookupOnly).
func runValueApart(res *sharedResult, frame *ResultCall, asCode bool) (digest.Digest, bool) {
	if res == nil || frame == nil || !frame.canDiffer() {
		return "", false
	}
	content := frame.JoinableContentDigest()
	if asCode {
		content = frame.ContentDigest()
	}
	if content != "" {
		return "", false
	}
	value := res.storedValue()
	return value, value != ""
}

// findsOnlyContent reports whether frame's content digest only finds its
// result (findsOnly).
func (frame *ResultCall) findsOnlyContent() bool {
	return frame.ContentDigest() != "" && frame.JoinableContentDigest() == ""
}

// refValueApart returns the V of res, which holds frame, where a
// content-preferred digest of a call that refers to res must name it by that:
// another result, with another value, can have res's content-preferred digest.
// That is a result runValueApart names, and one whose content digest only
// finds it, whatever its call. asCode is for the module whose code a call
// runs, which such a digest does name (call.ExtraDigestLabelLookupOnly).
func refValueApart(c *Cache, res *sharedResult, frame *ResultCall, asCode bool) (digest.Digest, bool, error) {
	if value, ok := runValueApart(res, frame, asCode); ok {
		return value, true, nil
	}
	if asCode || res == nil || !frame.findsOnlyContent() {
		return "", false, nil
	}
	if value := res.storedValue(); value != "" {
		return value, true, nil
	}
	recipe, err := frame.deriveRecipeDigest(c)
	return recipe, true, err
}

// HeldDigest is what a digest of a value that holds res counts res by: its
// content digest, the V of the run that made it where its call can differ, or
// else its content-preferred digest. A digest that only finds res says nothing
// of what it holds, and neither does its recipe where another run could give
// another result.
func HeldDigest(ctx context.Context, res AnyResult) (digest.Digest, error) {
	frame, err := res.ResultCall()
	if err != nil {
		return "", fmt.Errorf("result call: %w", err)
	}
	shared := res.cacheSharedResult()
	if shared != nil {
		if value, ok := runValueApart(shared, shared.loadResultCall(), false); ok {
			return value, nil
		}
	}
	// Its content-preferred digest would be one that only finds it, so it
	// counts by its V, which where it stores none is its recipe.
	if frame.findsOnlyContent() {
		if shared != nil {
			if value := shared.storedValue(); value != "" {
				return value, nil
			}
		}
		return frame.RecipeDigest(ctx)
	}
	return frame.ContentPreferredDigest(ctx)
}
