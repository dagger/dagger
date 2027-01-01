package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// rebindWorld is the serve world with functions that return a value the hook
// rebuilds for a call at another commit, and a constructor, which has no
// receiver.
//
// Each function returns an object whose number says what made it. A call
// answered by a record shows the number the hook rebuilt it with, so a test can
// tell the object a function returned from the one a call was given.
type rebindWorld struct {
	*serveWorld

	rebuilds, ctors, uses, keeps atomic.Int32
	// sub is the handle the function that holds one derived, and held the
	// receiver of the function that holds it, as the hooks of those functions
	// are told of them.
	sub, held atomic.Pointer[AnyResult]
}

// rebindHook is the hook of a function of the rebind world: the hook of the
// world's functions, and what it says of what the function returned.
type rebindHook struct {
	*serveHook
	// root is for a constructor: no receiver, and the commit is the one
	// active in the context of the call.
	root     bool
	returned func(AnyResult, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error)
	rebind   func(context.Context, *ReadPlanCall, ReadReturn, AnyResult, func(ReadStepRef) (AnyResult, error)) (AnyResult, error)
}

type rebindTagged struct{ Tag string }

func (h *rebindHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	if !h.root {
		return h.serveHook.Prepare(ctx, req)
	}
	commit, ok := ctx.Value(activeCommit{}).(int)
	if !ok {
		return nil, errors.New("no commit is active")
	}
	var tag string
	for _, arg := range req.Args {
		if arg.Name == "tag" && arg.Value != nil {
			tag = arg.Value.StringValue
		}
	}
	return &ReadPlanCall{
		BaseSelfDigest: h.base,
		NonRevInputs:   []ReadPlanInput{{Digest: digest.FromString(tag)}},
		Server:         func(context.Context) (*Server, error) { return h.w.srv, nil },
		Context: func(ctx context.Context) context.Context {
			return context.WithValue(ctx, activeCommit{}, commit)
		},
	}, nil
}

func (h *rebindHook) Returned(_ context.Context, res AnyResult, _ func(AnyResult) bool, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
	if h.returned == nil {
		return ReadReturn{Reusable: true}, nil
	}
	return h.returned(res, place)
}

func (h *rebindHook) Rebind(ctx context.Context, call *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
	return h.rebind(ctx, call, ret, target, at)
}

func newRebindWorld(t *testing.T) *rebindWorld { //nolint:gocyclo // a fixture that sets up one step after another
	t.Helper()
	w := &rebindWorld{serveWorld: newServeWorld(t)}
	hooked := func(name string, h *rebindHook, field Field[*cacheTestObject]) Field[*cacheTestObject] {
		h.serveHook = &serveHook{w: w.serveWorld, base: digest.FromString(name)}
		field.Spec.ReadMetadata.PlanHook = h
		return field
	}
	// the number of the commit a call is rebuilt for
	commitOf := func(call *ReadPlanCall) int { return call.Slots[0].Unwrap().(*cacheTestObject).Value }

	// A function that returns an object made of what it read, and that a call
	// at another commit is given a copy of, with the number of its commit.
	bare := hooked("rebuiltBare", &rebindHook{
		returned: func(AnyResult, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			return ReadReturn{Reusable: true, Rebind: true}, nil
		},
		rebind: func(ctx context.Context, call *ReadPlanCall, _ ReadReturn, target AnyResult, _ func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: commitOf(call)*1000000 + target.Unwrap().(*cacheTestObject).Value%1000000})
		},
	}, NodeFunc("rebuiltBare", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.rebuilds.Add(1))
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
	}))

	// A function that derives a handle it reads nothing through, and returns
	// an object that holds it: a call at another commit is given a copy that
	// holds the handle derived there.
	holds := hooked("rebuiltHolding", &rebindHook{
		returned: func(_ AnyResult, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			sub := w.sub.Load()
			if sub == nil {
				return ReadReturn{}, errors.New("no handle was derived")
			}
			ref, ok := place(*sub)
			if !ok {
				return ReadReturn{}, nil
			}
			return ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{ref}, Binding: []byte("sub")}, nil
		},
		rebind: func(ctx context.Context, call *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			if string(ret.Binding) != "sub" || len(ret.Refs) != 1 {
				return nil, fmt.Errorf("unexpected return %q with %d refs", ret.Binding, len(ret.Refs))
			}
			held, err := at(ret.Refs[0])
			if err != nil {
				return nil, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: held.Unwrap().(*cacheTestObject).Value*1000000 + target.Unwrap().(*cacheTestObject).Value%1000000})
		},
	}, NodeFunc("rebuiltHolding", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.rebuilds.Add(1))
		d, err := self.Select(ctx, w.srv, Selector{Field: "sub", Args: []NamedInput{{Name: "path", Value: NewString("d")}}})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		w.sub.Store(&d)
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
	}))

	// A function that returns an object that holds its own receiver: the
	// commit it is called on, which is a slot of the call. A call at another
	// commit is given a copy that holds the commit it is called on.
	slotted := hooked("rebuiltSlot", &rebindHook{
		returned: func(_ AnyResult, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			held := w.held.Load()
			if held == nil {
				return ReadReturn{}, errors.New("no receiver was held")
			}
			ref, ok := place(*held)
			if !ok {
				return ReadReturn{}, nil
			}
			return ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{ref}, Binding: []byte("self")}, nil
		},
		rebind: func(ctx context.Context, _ *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			held, err := at(ret.Refs[0])
			if err != nil {
				return nil, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: held.Unwrap().(*cacheTestObject).Value*1000000 + target.Unwrap().(*cacheTestObject).Value%1000000})
		},
	}, NodeFunc("rebuiltSlot", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.rebuilds.Add(1))
		var held AnyResult = self
		w.held.Store(&held)
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
	}))

	// A function of a value that is no commit, as a directory is, that returns
	// an object holding it: the value is an input of the call, and a call at
	// another commit that is given an equal one is given a copy that holds it.
	inputHook := &rebindHook{
		returned: func(_ AnyResult, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			held := w.held.Load()
			if held == nil {
				return ReadReturn{}, errors.New("no receiver was held")
			}
			ref, ok := place(*held)
			if !ok {
				return ReadReturn{}, nil
			}
			return ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{ref}, Binding: []byte("input")}, nil
		},
		rebind: func(ctx context.Context, _ *ReadPlanCall, ret ReadReturn, _ AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			held, err := at(ret.Refs[0])
			if err != nil {
				return nil, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(resultID(held))})
		},
	}
	fromInput := hooked("rebuiltInput", inputHook, NodeFunc("rebuiltInput", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		w.rebuilds.Add(1)
		var held AnyResult = self
		w.held.Store(&held)
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(resultID(self))})
	}))
	inputHook.slotless = true

	// A function that is bound as the function of "needs" and "declines" are:
	// to a resource of its session that its call's key does not name, to its
	// decision not to persist, and to an expiry. What it returns is rebuilt.
	bound := hooked("rebuiltBound", &rebindHook{
		returned: func(AnyResult, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			return ReadReturn{Reusable: true, Rebind: true}, nil
		},
		rebind: func(ctx context.Context, call *ReadPlanCall, _ ReadReturn, target AnyResult, _ func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: commitOf(call)*1000000 + target.Unwrap().(*cacheTestObject).Value%1000000})
		},
	}, NodeFunc("rebuiltBound", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.rebuilds.Add(1))
		held, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "holder"})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		if err := RequireSessionResourcesOf(ctx, held); err != nil {
			return Result[*cacheTestObject]{}, err
		}
		DeclinePersistence(ctx)
		ExpireBy(ctx, time.Now().Add(time.Minute).Unix())
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
	}))

	// A function that returns an object that holds what a frontier read made
	// through a handle returned, which the plan makes after the reads that
	// depend on nothing, whatever the order the function made its calls in.
	output := hooked("rebuiltOutput", &rebindHook{
		returned: func(_ AnyResult, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
			held := w.held.Load()
			if held == nil {
				return ReadReturn{}, errors.New("no read was held")
			}
			ref, ok := place(*held)
			if !ok {
				return ReadReturn{}, nil
			}
			return ReadReturn{Reusable: true, Rebind: true, Refs: []ReadStepRef{ref}, Binding: []byte("read")}, nil
		},
		rebind: func(ctx context.Context, _ *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
			held, err := at(ret.Refs[0])
			if err != nil {
				return nil, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: held.Unwrap().(*cacheTestObject).Value*1000000 + target.Unwrap().(*cacheTestObject).Value%1000000})
		},
	}, NodeFunc("rebuiltOutput", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.rebuilds.Add(1))
		d, err := self.Select(ctx, w.srv, Selector{Field: "sub", Args: []NamedInput{{Name: "path", Value: NewString("d")}}})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		read, err := d.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("x")}}})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		w.held.Store(&read)
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
	}))

	// A function that reads a file by the field that knows what it reads, and
	// returns an object that holds that read: what the record returned names
	// the step of the read as the place it takes it from.
	outputHook := output.Spec.ReadMetadata.PlanHook.(*rebindHook)
	leafRef := hooked("rebuiltLeafRef", &rebindHook{returned: outputHook.returned, rebind: outputHook.rebind},
		NodeFunc("rebuiltLeafRef", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ rebindTagged) (Result[*cacheTestObject], error) {
			run := int(w.rebuilds.Add(1))
			leaf, err := self.Select(ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			w.held.Store(&leaf)
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + leaf.Unwrap().(*cacheTestObject).Value})
		}))

	// A function that calls the constructor and reads through its result.
	viaCtor := hooked("viaCtor", &rebindHook{}, NodeFunc("viaCtor", func(ctx context.Context, self ObjectResult[*cacheTestObject], args rebindTagged) (Int, error) {
		run := int(w.uses.Add(1))
		ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
		made, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "ctor", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
		if err != nil {
			return 0, err
		}
		x, err := w.readInt(ctx, made.(AnyObjectResult), "x")
		if err != nil {
			return 0, err
		}
		return NewInt(run*1000 + x), nil
	}))

	// A function that calls the constructor and does nothing with its result.
	useCtor := hooked("useCtor", &rebindHook{}, NodeFunc("useCtor", func(ctx context.Context, self ObjectResult[*cacheTestObject], args rebindTagged) (Int, error) {
		run := int(w.uses.Add(1))
		cctx := context.WithValue(ctx, activeCommit{}, self.Self().Value)
		if _, err := w.srv.Root().Select(cctx, w.srv, Selector{Field: "ctor", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}}); err != nil {
			return 0, err
		}
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return 0, err
		}
		return NewInt(run*1000 + a), nil
	}))

	Fields[*cacheTestObject]{bare, holds, slotted, fromInput, bound, output, leafRef, viaCtor, useCtor}.Install(w.srv)

	// The constructor of the module a function is served from: a call with no
	// receiver, which returns an object of the commit the module is served
	// from, after reading that commit through the handle to it. It is a
	// module function that hands a handle through, as a constructor and a
	// method that returns the module's object do.
	ctorHook := &rebindHook{root: true}
	ctorHook.serveHook = &serveHook{w: w.serveWorld, base: digest.FromString("ctor")}
	ctorHook.returned = func(AnyResult, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
		return ReadReturn{Reusable: true, Rebind: true}, nil
	}
	ctorHook.rebind = func(ctx context.Context, _ *ReadPlanCall, _ ReadReturn, _ AnyResult, _ func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return nil, errors.New("no commit is active")
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: commit})
	}
	// the commit is in the key of the call, as the module the call is of is
	type ctorArgs struct {
		Tag    string
		Commit Optional[Int] `internal:"true"`
	}
	ctor := NodeFuncWithDynamicInputs("ctor", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args ctorArgs) (Result[*cacheTestObject], error) {
		w.ctors.Add(1)
		commit := int(args.Commit.Value)
		cur, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "current"})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		if _, err := w.readInt(ctx, cur.(AnyObjectResult), "c"); err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: commit})
	}, func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ ctorArgs, req *CallRequest) error {
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return errors.New("no commit is active")
		}
		return req.SetArgInput(ctx, "commit", NewInt(commit), false)
	})
	ctor.Spec.ReadMetadata = ReadMetadata{PlanHook: ctorHook, AmbientHandle: true, PassthroughHandle: true}

	// A function that returns an object that holds the workspace that is bound where it
	// is called, which its key says nothing of.
	keepHook := &rebindHook{root: true}
	keepHook.serveHook = &serveHook{w: w.serveWorld, base: digest.FromString("keep")}
	keepHook.returned = func(_ AnyResult, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
		ref, ok := place(*w.held.Load())
		return ReadReturn{Reusable: ok, Rebind: true, Refs: []ReadStepRef{ref}}, nil
	}
	keepHook.rebind = func(ctx context.Context, _ *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
		held, err := at(ret.Refs[0])
		if err != nil {
			return nil, err
		}
		workspace, kept := held.Unwrap().(*cacheTestObject).Value, target.Unwrap().(*cacheTestObject).Value
		if kept/1000 == workspace {
			return target, nil
		}
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: workspace*1000 + kept%1000})
	}
	keep := NodeFunc("keep", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ rebindTagged) (Result[*cacheTestObject], error) {
		run := int(w.keeps.Add(1))
		held, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		w.held.Store(&held)
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: held.Unwrap().(*cacheTestObject).Value*1000 + run})
	})
	keep.Spec.ReadMetadata = ReadMetadata{PlanHook: keepHook}
	Fields[cacheTestQuery]{ctor, keep}.Install(w.srv)
	return w
}

// A function that returns an object that holds the workspace it was called in gives a call
// in another workspace an object that holds that one, though the two calls have one key.
// The object that the last session was given is given as it is in the same workspace.
func TestACallInAnotherWorkspaceIsGivenAnObjectThatHoldsIt(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	keep := func(session string, workspace int) (int, sharedResultID) {
		t.Helper()
		ctx := context.WithValue(w.session(session, false), activeCommit{}, workspace)
		res, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "keep", Args: []NamedInput{{Name: "tag", Value: NewString("t")}}})
		require.NoError(t, err)
		return res.Unwrap().(*cacheTestObject).Value, resultID(res)
	}
	first, made := keep("a", 1)
	require.Equal(t, 1001, first)

	other, copied := keep("b", 2)
	require.Equal(t, 2001, other)
	require.NotEqual(t, made, copied)

	again, entry := keep("c", 2)
	require.Equal(t, 2001, again)
	require.Equal(t, copied, entry)
	again, entry = keep("d", 1)
	require.Equal(t, 1001, again)
	require.NotEqual(t, copied, entry)
	require.EqualValues(t, 1, w.keeps.Load(), "the function ran once")
}

// A function whose value a call at another commit is given a copy of is
// answered at another commit with the copy its hook makes, and not with the
// object it returned. The copy is the call's own result, which a call at a
// third commit is answered from as well.
func TestACallAtAnotherCommitIsGivenTheValueTheHookRebuilds(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 9})
	w.set(4, map[string]int{"a": 5})

	first, err := w.call(1, "rebuiltBare", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)

	second, err := w.call(2, "rebuiltBare", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load(), "the function did not run at the second commit")
	require.Equal(t, 2001005, second.Unwrap().(*cacheTestObject).Value, "the copy is of the second commit")
	require.NotEqual(t, resultID(first), resultID(second), "a copy is a result of its own")

	third, err := w.call(3, "rebuiltBare", "t")
	require.NoError(t, err)
	require.False(t, third.HitCache())
	require.Equal(t, 2009, third.Unwrap().(*cacheTestObject).Value)

	// the first and second commit's records answer the fourth, the newest
	// first: the second's, which is a copy, and is given as one
	fourth, err := w.call(4, "rebuiltBare", "t")
	require.NoError(t, err)
	require.True(t, fourth.HitCache())
	require.EqualValues(t, 2, w.rebuilds.Load())
	require.Equal(t, 4001005, fourth.Unwrap().(*cacheTestObject).Value, "the copy is of the fourth commit, whatever the commit of the record it was made from")
}

// A copy that holds a result of the call's own plan, as an object that keeps
// a handle does, is given the result the plan makes at the commit of the call.
// The step that derives it is kept, though no read goes through it.
func TestACopyIsGivenTheResultsOfTheStepsOfTheCall(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 5})

	first, err := w.call(1, "rebuiltHolding", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)
	require.EqualValues(t, 1, w.subs.Load())

	second, err := w.call(2, "rebuiltHolding", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.EqualValues(t, 2, w.subs.Load(), "the handle was derived at the second commit")
	require.Equal(t, 2001005, second.Unwrap().(*cacheTestObject).Value, "the copy holds the handle of the second commit")

	// and a copy a record holds is given as one at a third commit
	third, err := w.call(3, "rebuiltHolding", "t")
	require.NoError(t, err)
	require.True(t, third.HitCache())
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.EqualValues(t, 3, w.subs.Load())
	require.Equal(t, 3001005, third.Unwrap().(*cacheTestObject).Value)
}

// A call of a module function that hands a handle through is a step of the
// plan whether or not a later step takes its result: it is asked for from the
// cache alone at the other commit, and a function that called one that is not
// answered there is not answered either.
func TestACallOfAModuleFunctionIsAStepWhetherOrNotItsResultIsTaken(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5, "c": 1})
	w.set(2, map[string]int{"a": 5, "c": 1})
	w.set(3, map[string]int{"a": 5, "c": 2})

	first, _ := w.value(1, "useCtor", "t")
	require.Equal(t, 1005, first)
	require.EqualValues(t, 1, w.ctors.Load())

	// the constructor reads what it read at the first commit
	second, res := w.value(2, "useCtor", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.uses.Load())
	require.EqualValues(t, 1, w.ctors.Load(), "the constructor was answered by its own record")

	// where the constructor reads otherwise it is not answered, and nor is the
	// function that called it, which read the same of its own
	third, res := w.value(3, "useCtor", "t")
	require.Equal(t, 2005, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.uses.Load())
	require.EqualValues(t, 2, w.ctors.Load())
}

// What a function reads through the result of a constructor, a call with no
// receiver, is read at the other commit for real: the result carries the
// commit, as that of a call on a slot does.
func TestAReadThroughTheResultOfAConstructorIsMadeAtTheOtherCommit(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"x": 7, "c": 1})
	w.set(2, map[string]int{"x": 7, "c": 1})
	w.set(3, map[string]int{"x": 8, "c": 1})

	first, _ := w.value(1, "viaCtor", "t")
	require.Equal(t, 1007, first)

	second, res := w.value(2, "viaCtor", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.uses.Load())
	require.EqualValues(t, 1, w.ctors.Load(), "the constructor was answered by its own record")

	third, res := w.value(3, "viaCtor", "t")
	require.Equal(t, 2008, third, "what was read through the constructor's result differs at the third commit")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.uses.Load())
}

// A copy that holds the commit its call is made on, which is a slot of the
// call, is given the commit of the call that is answered.
func TestACopyIsGivenTheSlotOfTheCall(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	first, err := w.call(1, "rebuiltSlot", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)

	second, err := w.call(2, "rebuiltSlot", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.Equal(t, 2001005, second.Unwrap().(*cacheTestObject).Value, "the copy holds the commit of the second call")
}

// A copy that holds an input of its call, which carries nothing of the commit,
// is given the input of the call that is answered, an equal one: a place of the
// plan that the call names by its number among its inputs.
func TestACopyIsGivenTheInputOfTheCall(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"src": 4})
	w.set(2, map[string]int{"src": 4})
	// a directory of each commit, which are one class
	dir := func(commit int) AnyObjectResult {
		t.Helper()
		res, err := w.commit(commit).Select(w.ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("src")}}})
		require.NoError(t, err)
		return res.(AnyObjectResult)
	}
	rebuilt := func(from AnyObjectResult) AnyResult {
		t.Helper()
		res, err := from.Select(w.ctx, w.srv, Selector{Field: "rebuiltInput", Args: []NamedInput{{Name: "tag", Value: NewString("t")}}})
		require.NoError(t, err)
		return res
	}
	first, second := dir(1), dir(2)
	require.NotEqual(t, resultID(first), resultID(second))

	require.EqualValues(t, resultID(first), rebuilt(first).Unwrap().(*cacheTestObject).Value)
	answered := rebuilt(second)
	require.True(t, answered.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load())
	// a call on a result is made on the result of its class that the cache
	// picks, which is the same for both directories
	require.EqualValues(t, resultID(first), answered.Unwrap().(*cacheTestObject).Value, "the copy holds the input of the call")
}

// A copy is as bound as the call that made its target was: to the session
// resources that call required, to its decision not to persist, and to the
// expiry of its result.
func TestACopyKeepsWhatItsTargetWasBoundTo(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 5})
	require.NoError(t, w.c.BindSessionResource(w.ctx, "test-session", "dagql-test-client", w.handle, "bound"))

	first, err := w.call(1, "rebuiltBound", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)

	// a session that holds the resource is given a copy that is bound as the
	// target is
	second, err := w.callWith(w.session("holding", true), 2, "rebuiltBound", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.Equal(t, 2001005, second.Unwrap().(*cacheTestObject).Value)
	w.c.egraphMu.RLock()
	required := second.cacheSharedResult().requiredSessionResources
	declined := second.cacheSharedResult().persistDeclined
	expiry := second.cacheSharedResult().expiresAtUnix
	targetExpiry := first.cacheSharedResult().expiresAtUnix
	w.c.egraphMu.RUnlock()
	require.True(t, cacheTestSessionResourceSetContains(required, w.handle), "the copy requires what its target does")
	require.True(t, declined, "the copy is not persisted either")
	require.NotZero(t, expiry)
	require.Equal(t, targetExpiry, expiry, "the copy expires with its target")
	assertCacheRequiredSessionResourcesExact(t, w.c)

	// a session without it is given neither
	third, err := w.callWith(w.session("without", false), 3, "rebuiltBound", "t")
	require.NoError(t, err)
	require.False(t, third.HitCache())
	require.EqualValues(t, 2, w.rebuilds.Load())
	require.Equal(t, 2005, third.Unwrap().(*cacheTestObject).Value)
}

// A copy that holds the result of a frontier read is given the result of the
// step that makes the read at the commit of the call, wherever the plan puts it:
// the steps that take a result of another are made after the ones that take
// none, whatever order the function made its calls in.
func TestACopyIsGivenTheResultOfAReadWhereThePlanPutsIt(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5, "x": 3})
	w.set(2, map[string]int{"a": 5, "x": 3})

	first, err := w.call(1, "rebuiltOutput", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)
	plans, _ := w.plans(digest.FromString("rebuiltOutput"))
	require.Len(t, plans, 1)
	plan := plans[0]
	require.Len(t, plan.Steps, 3)
	require.Equal(t, "dir", plan.Steps[2].Field, "the read through the handle is the last step: it takes the result of another")

	second, err := w.call(2, "rebuiltOutput", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.Equal(t, 3001005, second.Unwrap().(*cacheTestObject).Value, "the copy holds the directory read at the second commit")
}

// A step that a manifest digest answers has no result, so a record whose return
// takes the result of that step is not served: the call is not answered by it,
// and the function runs. The same record is served while the cache holds the
// result.
func TestAStepNoResultHoldsIsNoPlaceTheReturnOfARecordCanTake(t *testing.T) {
	t.Parallel()
	w := newRebindWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	w.set(3, map[string]int{"a": 5, "noise": 2})
	base := digest.FromString("rebuiltLeafRef")

	first, err := w.call(1, "rebuiltLeafRef", "t")
	require.NoError(t, err)
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)
	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 1)
	require.True(t, plan.isLeaf(0), "no later step takes the read")

	second, err := w.call(2, "rebuiltLeafRef", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the cache holds the result of the read, and the return takes it")
	require.EqualValues(t, 1, w.rebuilds.Load())
	require.Equal(t, 5001005, second.Unwrap().(*cacheTestObject).Value)

	w.lose(1)
	third, err := w.call(3, "rebuiltLeafRef", "t")
	require.NoError(t, err)
	require.False(t, third.HitCache(), "no result of the read can be taken")
	require.EqualValues(t, 2, w.rebuilds.Load(), "the function ran")
	require.Equal(t, 2005, third.Unwrap().(*cacheTestObject).Value)
}
