package dagql

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"
)

// A digest of a value that holds results, as an object of a module holds
// directories in its fields, counts each of them by its held digest. Two values
// with one such digest are one value to the cache. So two results that can hold
// different things have two held digests:
//
//   - A result with a content digest counts by it, unless that only finds the
//     result (JoinableContentDigest).
//   - Any other result whose call can differ counts by its V, which names its
//     run.
//   - The rest follow from their inputs. They count by their call, with each of
//     its inputs counted in the same way. So such a result has one held digest
//     on two engines, or at two commits, where its inputs hold the same.
//
// Like K, a held digest is derived each time from what the entries hold then. A
// content-preferred digest (ResultCall.ContentPreferredDigest) can't stand in
// for it. That one is derived once, and a record takes it to other engines, so
// that a service has one hostname on all of them. It can count a step's run
// before the step has run. Two engines that have it and then each run the step
// would name the files of both runs by it.

// HeldDigests derives the held digests that go into a digest of one value. It
// derives each result's once, so that the value counts a result alike in every
// place that leads to it. The zero HeldDigests is ready to use. It isn't safe
// for concurrent use.
type HeldDigests struct {
	// derived holds the held digests by *sharedResult, and by *ResultCall for a
	// call written inline.
	derived map[any]digest.Digest
}

// HeldDigest is the held digest of res alone.
func HeldDigest(ctx context.Context, res AnyResult) (digest.Digest, error) {
	return new(HeldDigests).Of(ctx, res)
}

// Of is the held digest of res.
func (held *HeldDigests) Of(ctx context.Context, res AnyResult) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	shared := res.cacheSharedResult()
	return held.of(c, shared, shared.loadResultCall())
}

// OfCall is the digest of call with each of its inputs counted by its held
// digest. The calls that two engines, or two commits, make of one function over
// inputs that hold the same have one. It doesn't say that they returned the
// same.
func (held *HeldDigests) OfCall(ctx context.Context, call *ResultCall) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return held.ofCall(c, call)
}

// of is the held digest of res, whose call is frame. res is nil for a call
// written inline, which no entry holds a run of.
func (held *HeldDigests) of(c *Cache, res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	var key any = frame
	if res != nil {
		key = res
	}
	if dig, ok := held.derived[key]; ok {
		return dig, nil
	}
	dig := frame.JoinableContentDigest()
	if dig == "" && res != nil && frame.canDiffer() {
		dig = res.storedValue()
	}
	if dig == "" {
		var err error
		if dig, err = held.ofCall(c, frame); err != nil {
			return "", err
		}
	}
	if held.derived == nil {
		held.derived = make(map[any]digest.Digest)
	}
	held.derived[key] = dig
	return dig, nil
}

func (held *HeldDigests) ofCall(c *Cache, call *ResultCall) (digest.Digest, error) {
	ofRef := func(ref *ResultCallRef) (digest.Digest, error) {
		if err := ref.Validate(); err != nil {
			return "", err
		}
		if ref.Call != nil {
			return held.of(c, nil, ref.Call)
		}
		res := c.resultOfRef(ref)
		if res == nil {
			return "", fmt.Errorf("missing shared result %d", ref.ResultID)
		}
		return held.of(c, res, res.loadResultCall())
	}
	return call.digestWithInputsAndModule(ofRef, func(ref *ResultCallRef) (digest.Digest, error) {
		// The module is code, which K takes in the same way (codeOfRef).
		if content := c.contentOfRef(ref); content != "" {
			return content, nil
		}
		return ofRef(ref)
	})
}
