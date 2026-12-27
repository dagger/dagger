package dagql

import (
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/opencontainers/go-digest"
)

// A call that returns an existing entry, such as a module function returning
// a container its body built, makes no entry of its own: the cache that runs
// it teaches the entry the call's recipe digest and term
// (indexWaitResultInEgraphLocked). A record carries only its entry's own call,
// so another engine that gets the entry wouldn't know the call returned it.
//
// The remote cache derives the identity of a call that its engines' spans report
// returning one of its entries, from the call as the span encodes it
// (ReadSentCall), keeps the identity on that entry, and sends it with the entry,
// naming the call's inputs by digests of their classes (TransferredCall). The
// receiving engine teaches each identity onto the entry
// (teachCallIdentityLocked), as its own cache would have when the call
// completed, which knows the call's inputs by their digests alone: a
// call brings no record of an input. A call no other session can ever match
// (ResultCall.onlyItsSessionMatches), such as one keyed to the client that
// made it, isn't kept: no receiving engine could use it.

// callToKeep derives the call a span reports returning an entry of another
// recipe, or one that made an entry of its own and may be kept when it runs
// again (rerunCallToKeep), or returns nil when it reports none or one the remote
// cache doesn't keep (decodeCallToKeep). An error is the call's alone: what else
// the span reports is learned without it.
func callToKeep(obs Observation) (*callIdentity, error) {
	if obs.Request != "" && obs.Request == obs.Recipe {
		return rerunCallToKeep(obs), nil
	}
	if obs.Call == "" || obs.Request == "" {
		return nil, nil
	}
	return decodeCallToKeep(obs.Call, obs.Request)
}

// decodeCallToKeep derives an encoded call's identity, which must have the
// request digest the call is known by. It returns nil for a call no other
// session can ever match (ResultCall.onlyItsSessionMatches): the remote cache
// keeps none.
func decodeCallToKeep(encoded string, request digest.Digest) (*callIdentity, error) {
	var pb callpbv1.Call
	if err := pb.Decode(encoded); err != nil {
		return nil, fmt.Errorf("call %s: %w", request, err)
	}
	id, err := callIdentityFromPB(&pb)
	if err != nil {
		return nil, err
	}
	if id.recipe != request {
		return nil, fmt.Errorf("call %s: encodes call %s", request, id.recipe)
	}
	if id.onlyItsSession {
		return nil, nil
	}
	return &id, nil
}

// A folded call is one that ran and made an entry of its own, with the content
// of an entry the remote cache stores. No engine uploads a record of the call's
// own entry. So a bundle answers the call on a fresh engine only if it has a kept
// call made on the result, whose input it names by the folded call's recipe and
// by the stored entry's, as equal. Without one, the engine runs the folded call
// again. A local cache keeps the call's recipe and term in the class after the
// entry goes, and hits.
//
// Most such calls are never made again, so the remote cache doesn't keep one at
// its first run. It keeps the call when it runs again: its recipe is then in the
// class of a stored entry before the row is taught. The call is kept on that
// entry, as a call that returned it is.

// rerunCallToKeep returns the call to keep of a row whose call made an entry of
// its own, or nil for one that is never kept. Such a row carries no encoded
// call: its request is the call's recipe, and its term is the call's, which is
// what the remote cache keeps of a call it decodes.
//
// A row names none of the extra digests of the call's request, so the kept
// call has none. The call is still found by its recipe, and the stored entry
// has its content digest. A digest of another kind is lost: a Git workspace's
// read of a file also names its result by a manifest digest
// (call.ExtraDigestLabelManifest), and when a commit changes that and not the
// content, later commits with the new manifest don't find the read by it, and
// run it on a fresh engine.
//
// Only a call whose result follows from its inputs is kept. That leaves out a
// module function's call, whose record of what it read a span reports only when
// it returned another call's entry, so the call would be taught without it.
//
// A call with an expiry is left out: a local cache keeps the stored entry's own
// expiry when a folded call has one, while keeping the call on the stored entry
// would cut the entry's to the call's, and a kept call that didn't would be
// answered past its expiry.
func rerunCallToKeep(obs Observation) *callIdentity {
	if !obs.Executed || !obs.FollowsFromInputs || obs.ContentDigest == "" || obs.ExpiresAtUnix != 0 ||
		obs.Term == nil || obs.Term.Self == "" {
		return nil
	}
	return &callIdentity{field: obs.Field, recipe: obs.Request, self: obs.Term.Self, inputs: slices.Clone(obs.Term.Inputs)}
}
