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
// for it. That one counts a step without a content digest by its recipe,
// whichever run it is, so that a service has one hostname on every engine. Two
// engines that each run the step would name the files of both runs by it.
//
// A content digest that is made of held digests tells the runs below its result
// apart. So it can't stand in for a content-preferred digest either, and
// WithDigestOver gives the result a content name beside it.

// HeldDigests derives the held digests that go into a digest of one value. It
// derives each result's once, so that the value counts a result alike in every
// place that leads to it. The zero HeldDigests is ready to use. It isn't safe
// for concurrent use.
type HeldDigests struct {
	// derived holds the held digests by *sharedResult, and by *ResultCall for a
	// call written inline.
	derived map[any]digest.Digest
	// run is whether one of them names a run: that of the result itself, or one
	// that the result's content digest counts (ResultCall.contentName).
	run bool
	// leaveOut names implicit inputs that no digest it derives counts, or is
	// nil where it leaves none out (see recordNames).
	leaveOut func(name string) bool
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

// OfCode is the held digest of module as the code that a call runs: its content
// digest, which for a module's _implementationScoped names what the code does. K
// takes the module of a call in the same way (keyDerivation.codeOfRef).
func (held *HeldDigests) OfCode(ctx context.Context, module AnyResult) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	shared := module.cacheSharedResult()
	return held.ofCode(c, shared, shared.loadResultCall())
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
	if dig != "" {
		held.run = held.run || frame.contentName() != nil
	} else if res != nil && frame.canDiffer() {
		dig, held.run = res.storedValue(), true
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

// ofCode is OfCode of res, whose call is frame, as of takes them.
func (held *HeldDigests) ofCode(c *Cache, res *sharedResult, frame *ResultCall) (digest.Digest, error) {
	if dig := frame.ContentDigest(); dig != "" {
		held.run = held.run || frame.contentName() != nil
		return dig, nil
	}
	return held.of(c, res, frame)
}

func (held *HeldDigests) ofCall(c *Cache, call *ResultCall) (digest.Digest, error) {
	ofRef, ofCode := held.refDigests(c)
	return call.digestInputsFor(ofRef, ofCode, held.leaveOut)
}

// refDigests are what a call counts its inputs by: the held digest of the
// result a reference names, or of the call written inline, and of the module
// it runs as the code of the call.
func (held *HeldDigests) refDigests(c *Cache) (ofRef, ofCode func(*ResultCallRef) (digest.Digest, error)) {
	counted := func(of func(*Cache, *sharedResult, *ResultCall) (digest.Digest, error)) func(*ResultCallRef) (digest.Digest, error) {
		return func(ref *ResultCallRef) (digest.Digest, error) {
			if err := ref.Validate(); err != nil {
				return "", err
			}
			if ref.Call != nil {
				return of(c, nil, ref.Call)
			}
			res := c.resultOfRef(ref)
			if res == nil {
				return "", fmt.Errorf("missing shared result %d", ref.ResultID)
			}
			return of(c, res, res.loadResultCall())
		}
	}
	return counted(held.of), counted(held.ofCode)
}

// InputDigests derives what results count by in a digest that is made of them
// (WithDigestOver).
type InputDigests interface {
	// Of is the digest of res.
	Of(ctx context.Context, res AnyResult) (digest.Digest, error)
	// OfCode is the digest of module as the code that a call runs.
	OfCode(ctx context.Context, module AnyResult) (digest.Digest, error)
	// OfCall is the digest of call with each of its inputs counted by its digest.
	OfCall(ctx context.Context, call *ResultCall) (digest.Digest, error)
}

// preferredDigests are content-preferred digests (ResultCall.ContentPreferredDigest).
type preferredDigests struct{}

func (preferredDigests) Of(ctx context.Context, res AnyResult) (digest.Digest, error) {
	frame := res.cacheSharedResult().loadResultCall()
	if frame == nil {
		return "", fmt.Errorf("result %T has no call frame", res.Unwrap())
	}
	return frame.ContentPreferredDigest(ctx)
}

func (names preferredDigests) OfCode(ctx context.Context, module AnyResult) (digest.Digest, error) {
	return names.Of(ctx, module)
}

func (preferredDigests) OfCall(ctx context.Context, call *ResultCall) (digest.Digest, error) {
	return call.ContentPreferredDigest(ctx)
}

// WithDigestOver sets a content digest that derive makes from the digests of other
// results, as the digest of a copy is made from its parent's and its source's.
// derive takes each of them from the InputDigests that it is given. It returns ""
// for a result that gets no content digest.
//
// The content digest is made of held digests. Two results with one are one value
// to the cache, so it tells the runs below them apart. But a content-preferred
// digest must be the same for every run, so that a service above the result keeps
// its hostname when a command below it runs again. So where a held digest names a
// run, derive is called a second time, with content-preferred digests. What it
// then returns is the result's content name: every content-preferred digest counts
// the result by it (ResultCall.contentName). The cache finds and joins nothing by a
// content name.
func (r Result[T]) WithDigestOver(ctx context.Context, derive func(InputDigests) (digest.Digest, error), additionalLabels ...string) (Result[T], error) {
	return r.withDigestOver(ctx, derive, contentDigestMarks{labels: additionalLabels})
}

// withDigestOver is WithDigestOver for a digest with marks. It adds the content name.
func (r Result[T]) withDigestOver(ctx context.Context, derive func(InputDigests) (digest.Digest, error), marks contentDigestMarks) (Result[T], error) {
	held := new(HeldDigests)
	content, err := derive(held)
	if err != nil || content == "" {
		return r, err
	}
	if held.run {
		recipe, err := r.RecipeDigest(ctx)
		if err != nil {
			return r, err
		}
		preferred, err := derive(preferredDigests{})
		if err != nil {
			return r, err
		}
		marks.name = &ResultCallContentPreferred{Recipe: recipe, Digest: preferred, Content: content}
	}
	return r.withMarkedContentDigest(ctx, content, marks)
}

func (r ObjectResult[T]) WithDigestOver(ctx context.Context, derive func(InputDigests) (digest.Digest, error), additionalLabels ...string) (ObjectResult[T], error) {
	res, err := r.Result.WithDigestOver(ctx, derive, additionalLabels...)
	if err != nil {
		return ObjectResult[T]{}, err
	}
	return ObjectResult[T]{Result: res, class: r.class}, nil
}

// WithDigestOverAny is WithDigestOver for code that doesn't know the result's type.
func (r Result[T]) WithDigestOverAny(ctx context.Context, derive func(InputDigests) (digest.Digest, error)) (AnyResult, error) {
	return r.WithDigestOver(ctx, derive)
}

func (r ObjectResult[T]) WithDigestOverAny(ctx context.Context, derive func(InputDigests) (digest.Digest, error)) (AnyResult, error) {
	return r.WithDigestOver(ctx, derive)
}

// WithContentAloneAny is WithDigestOverAny for an object of a module whose digest
// derive makes of what the object holds alone, and not also of the call that made it
// (ResultCall.ContentAlone).
func (r Result[T]) WithContentAloneAny(ctx context.Context, derive func(InputDigests) (digest.Digest, error)) (AnyResult, error) {
	return r.withDigestOver(ctx, derive, contentDigestMarks{alone: true})
}

func (r ObjectResult[T]) WithContentAloneAny(ctx context.Context, derive func(InputDigests) (digest.Digest, error)) (AnyResult, error) {
	res, err := r.Result.withDigestOver(ctx, derive, contentDigestMarks{alone: true})
	if err != nil {
		return nil, err
	}
	return ObjectResult[T]{Result: res, class: r.class}, nil
}
