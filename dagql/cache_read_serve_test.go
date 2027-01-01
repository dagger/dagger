package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// serveWorld is a repository whose commits are objects of a server, and whose
// functions read the files of the commit they are called on. A commit is
// numbered, its files are values, and every read, derivation and function run
// is counted, so a test can tell what was made again, what ran and what a
// record answered.
//
// Its functions are fields with a hook: fn reads a, viaSub reads x through the
// handle d, build returns an object, parent reads p and calls child, which
// reads c. Each returns a value that carries the number of times it ran, so a
// call that was answered by a record shows the run it was recorded in.
type serveWorld struct {
	*collectorTest

	mu    sync.Mutex
	files map[int]map[string]int
	slots map[sharedResultID]AnyResult

	reads, subs, fns, builds, parents, children, dirs, derives atomic.Int32
	// manifests is how many reads of a file by its manifest digest ran, and
	// replayed how many of them a plan made again.
	manifests, replayed atomic.Int32

	// evidence is the carrier the next call of fnEvidence reports into.
	evidence *CacheDecision
	// sessionEvidence is the carrier that a call of fnForeign made in a session
	// reports into, by the session's ID, instead of evidence: calls of several
	// sessions run together report apart.
	sessionEvidence sync.Map

	// stamp is whether the field child notes, as its call is built (its
	// dynamic inputs), that it reads the commit from outside the call's
	// inputs.
	stamp atomic.Bool
	// planStamp is whether the hook of child notes the same as it plans a
	// call, which is the cache's own work and no read of a function.
	planStamp atomic.Bool
	// planRead is whether the dynamic inputs of child read a file through the
	// commit it is called on, as the hook of a field that gives a call an
	// argument from the commit does.
	planRead atomic.Bool
	// leafNoContent is whether manifestedObj returns an object with no content
	// digest, whose receiver has one.
	leafNoContent atomic.Bool
	// leafStamp is whether manifestedObj notes, as its call is built, that it
	// reads the commit from outside the call's inputs.
	leafStamp atomic.Bool
	// stepContext, when set, is shown the context the steps of a plan are made
	// again under.
	stepContext func(context.Context)
	// handle is the session resource that needs requires.
	handle SessionResourceHandle

	// currents is how many times the handle to the commit a function runs at
	// was found, and statics how many times the value its implementation
	// fixes was made.
	currents, statics atomic.Int32
	// workspaces is how many times the handle that is keyed to its session
	// was made.
	workspaces atomic.Int32
	// asks is how many times the call that declines reuse of its result, made
	// by the field asksPlain, ran.
	asks atomic.Int32
	// branch is where the branch is that the field branch reads.
	branch atomic.Int32

	// locks is the workspace lock each commit holds, and pinsAt what that lock
	// pins for the names a function looks up.
	locks  map[int]string
	pinsAt map[int]map[string]int
	// pinned is how many times the function that looks up a pin ran, pins how
	// many lookups ran, and lockAsked how many times the lock of a commit was
	// told apart.
	pinned, pins, lockAsked atomic.Int32
	// lockFails is whether the lock of a commit cannot be told apart, and
	// lockOnRead whether the field readPinned reads the lock too.
	lockFails, lockOnRead atomic.Bool

	// gates hold the first calls of a field, by its name, until all of the
	// gate's calls are in (readGate), so that calls a function makes together
	// overlap whichever way the scheduler goes.
	gates sync.Map
	// holdHook, when set, is called with the name of each field that holds, as
	// the call of the field runs, and may park it.
	holdHook func(field string)

	// readHook, when set, is given each read that runs and the value it read,
	// and returns the value it returns.
	readHook func(path string, value int) int
}

// replay is the replay of the plans of a call.
func (w *serveWorld) replay(call *ReadPlanCall) *planReplay {
	return &planReplay{c: w.c, sessionID: "test-session", call: call}
}

// readGate holds the first n calls that reach it until all n are in, as calls
// that a function makes together on a cold cache are when the scheduler lets
// them overlap: each of them has missed, and none has returned. A call after
// those passes at once.
type readGate struct {
	n   int
	mu  sync.Mutex
	in  int
	all chan struct{}
}

// gateWait is how long a gate waits for its calls, which are all in at once
// when the calls overlap. Calls that do not are let go, and the gate says so
// (met), so that a test fails on it and not by a deadlock.
const gateWait = 20 * time.Second

func newReadGate(n int) *readGate {
	return &readGate{n: n, all: make(chan struct{})}
}

func (g *readGate) pass() {
	g.mu.Lock()
	g.in++
	if g.in == g.n {
		close(g.all)
	}
	held := g.in <= g.n
	g.mu.Unlock()
	if !held {
		return
	}
	select {
	case <-g.all:
	case <-time.After(gateWait):
	}
}

// met is whether all the gate's calls were in at once.
func (g *readGate) met() bool {
	select {
	case <-g.all:
		return true
	default:
		return false
	}
}

// gate makes the first n calls of a field wait for each other, and returns
// the gate to ask whether they did.
func (w *serveWorld) gate(field string, n int) *readGate {
	g := newReadGate(n)
	w.gates.Store(field, g)
	return g
}

// hold is called by a field as it runs, to wait at its gate if it has one, and
// to let holdHook, if the test set one, park the call.
func (w *serveWorld) hold(field string) {
	if hook := w.holdHook; hook != nil {
		hook(field)
	}
	if g, ok := w.gates.Load(field); ok {
		g.(*readGate).pass()
	}
}

// evidenceOf is the carrier a call of fnForeign made under ctx reports into:
// the one its session has, or else the world's.
func (w *serveWorld) evidenceOf(ctx context.Context) *CacheDecision {
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
		if ev, ok := w.sessionEvidence.Load(md.SessionID); ok {
			return ev.(*CacheDecision)
		}
	}
	return w.evidence
}

// togetherPair is how many calls the functions that make two of a step at once
// make.
const togetherPair = 2

// together runs do in n goroutines released together, as the parallel tasks of
// a module are, and returns the sum of what they returned and their errors.
func together(n int, do func(i int) (int, error)) (int, error) {
	var (
		start = make(chan struct{})
		wg    sync.WaitGroup
		mu    sync.Mutex
		sum   int
		errs  []error
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			x, err := do(i)
			mu.Lock()
			defer mu.Unlock()
			sum += x
			errs = append(errs, err)
		}()
	}
	close(start)
	wg.Wait()
	return sum, errors.Join(errs...)
}

// hostCommit is the first number of a commit that is a host's: what is read of
// it is live, and no plan can check it.
const hostCommit = 100

// activeCommit is the context value that says which commit the work under it
// runs at, as the module a function is served from does (ActiveModuleCall).
type activeCommit struct{}

// serveHook is the hook of a function of the world. Its slot is the commit the
// function is called on, and its one input that carries nothing of the commit
// is the tag the call is given.
type serveHook struct {
	w    *serveWorld
	base digest.Digest
	// slotless is for a function called on a value that is no commit: the
	// call has no slot.
	slotless bool
	// stamps is for a function whose hook notes that it reads the commit
	// from outside the call's inputs, while the world's planStamp is set.
	stamps bool
}

func (h *serveHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	if h.stamps && h.w.planStamp.Load() {
		MarkAmbientRevision(ctx)
	}
	var id sharedResultID
	if recv := req.Receiver; recv != nil {
		if recv.shared != nil {
			id = recv.shared.id
		} else {
			id = sharedResultID(recv.ResultID)
		}
	}
	var tag string
	for _, arg := range req.Args {
		if arg.Name == "tag" && arg.Value != nil {
			tag = arg.Value.StringValue
		}
	}
	h.w.mu.Lock()
	slot := h.w.slots[id]
	h.w.mu.Unlock()
	var slots []AnyResult
	inputs := []ReadPlanInput{{Digest: digest.FromString(tag)}}
	for _, arg := range req.Args {
		// an argument that the planning of the call filled in
		if arg.Name == "image" && arg.Value != nil {
			inputs = append(inputs, ReadPlanInput{Digest: digest.FromString(fmt.Sprint("image:", arg.Value.IntValue))})
		}
	}
	switch {
	case slot != nil:
		slots = []AnyResult{slot}
	case !h.slotless:
		return nil, fmt.Errorf("the receiver %d is no commit of the world", id)
	default:
		// a receiver that is no commit is an input of the call
		recv, err := h.w.c.loadResultByResultID(ctx, "test-session", h.w.srv, uint64(id))
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, ReadPlanInput{Result: recv})
	}
	call := &ReadPlanCall{
		BaseSelfDigest:        h.base,
		Slots:                 slots,
		NonRevInputs:          inputs,
		Server:                func(context.Context) (*Server, error) { return h.w.srv, nil },
		WorkspaceLockIdentity: h.w.lockIdentity,
		WorkspaceLockPin:      h.w.lockPin,
	}
	commit := -1
	if slot != nil {
		commit = slot.Unwrap().(*cacheTestObject).Value
	}
	call.Context = func(ctx context.Context) context.Context {
		if h.w.stepContext != nil {
			h.w.stepContext(ctx)
		}
		if commit >= 0 {
			ctx = context.WithValue(ctx, activeCommit{}, commit)
		}
		return ctx
	}
	return call, nil
}

func (h *serveHook) Returned(context.Context, AnyResult, func(AnyResult) bool, func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error) {
	return ReadReturn{Reusable: true}, nil
}

func (h *serveHook) Rebind(context.Context, *ReadPlanCall, ReadReturn, AnyResult, func(ReadStepRef) (AnyResult, error)) (AnyResult, error) {
	return nil, errors.New("the hook rebuilds nothing")
}

// serveFields declares that the fields standing for the engine's own follow
// from their inputs. Those standing for a module's, which have a plan hook,
// can differ.
func serveFields[T Typed](fields Fields[T]) Fields[T] {
	for i := range fields {
		if fields[i].Spec.ReadMetadata.PlanHook == nil {
			fields[i].Spec.FollowsFromInputs = true
		}
	}
	return fields
}

func newServeWorld(t *testing.T) *serveWorld { //nolint:gocyclo // a fixture that sets up one step after another
	t.Helper()
	w := &serveWorld{
		collectorTest: newCollectorTest(t),
		files:         map[int]map[string]int{},
		slots:         map[sharedResultID]AnyResult{},
		locks:         map[int]string{},
		pinsAt:        map[int]map[string]int{},
		handle:        cacheTestVolatileSessionResourceHandle("SERVE"),
	}
	module := func(name string, field Field[*cacheTestObject]) Field[*cacheTestObject] {
		field.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString(name)}
		return field
	}
	slotless := func(name string, field Field[*cacheTestObject]) Field[*cacheTestObject] {
		field.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString(name), slotless: true}
		return field
	}
	type tagged struct{ Tag string }
	type pathed struct{ Path string }

	// reportsEvidence is the dynamic inputs of a field whose call reports what the
	// cache decided for it into the world's evidence.
	reportsEvidence := func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error { //nolint:unparam // signature fixed by the dynamic inputs of a field
		req.CacheEvidence = w.evidence
		req.CacheReported = w.evidence != nil
		return nil
	}

	// declinesReuse is a function that declines reuse of what it returns, as one
	// that asked its user a question does (core's declineOwnerSecretReuse): its
	// result is no one else's, and it is not expired.
	declinesReuse := func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
		DeclineReuse(ctx)
		run := int(w.fns.Add(1))
		a, err := w.readInt(ctx, self, "a")
		if err != nil {
			return 0, err
		}
		return NewInt(run*1000 + a), nil
	}

	// overAsks is the function of a module that reads the file a of its commit
	// and makes the call of the root field asked, which no commit reaches, and
	// returns what the two gave.
	overAsks := func(name, asked string) Field[*cacheTestObject] {
		return NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.parents.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			res, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: asked, Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + a*1000 + int(res.Unwrap().(Int))), nil
		}, reportsEvidence)
	}

	// dirsTogether is a function that finds the commit it runs at by the handle
	// keyed to its session in two goroutines at once, and reads the file a as a
	// directory through each: two directories of one class, each the result of a
	// call of its own. It makes a value from each, in the goroutines when
	// deriveTogether, and one after another once they are back otherwise.
	dirsTogether := func(name string, deriveTogether bool) Field[*cacheTestObject] {
		return NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			tag := []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}
			// a derivation is kept in the plan when a call the plan makes takes
			// its result, so the value is read from it by a function of a module
			derive := func(dir AnyResult) (int, error) {
				derived, err := dir.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "derive", Args: tag})
				if err != nil {
					return 0, err
				}
				taken, err := derived.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "take", Args: tag})
				if err != nil {
					return 0, err
				}
				return int(taken.Unwrap().(Int)), nil
			}
			dirs := make([]AnyResult, togetherPair)
			sum, err := together(togetherPair, func(i int) (int, error) {
				ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				dir, err := ws.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
				if err != nil {
					return 0, err
				}
				if deriveTogether {
					return derive(dir)
				}
				dirs[i] = dir
				return 0, nil
			})
			if err != nil {
				return 0, err
			}
			for _, dir := range dirs {
				if dir == nil {
					continue
				}
				x, err := derive(dir)
				if err != nil {
					return 0, err
				}
				sum += x
			}
			return NewInt(run*1000 + sum), nil
		}, reportsEvidence)
	}

	// current is the handle to the commit the work under the context runs at,
	// as Query.currentModule is: its key holds the commit, which its hook reads.
	type currentArgs struct {
		Commit Optional[Int] `internal:"true"`
	}
	current := NodeFuncWithDynamicInputs("current", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args currentArgs) (Result[*cacheTestObject], error) {
		w.currents.Add(1)
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(args.Commit.Value)})
	}, func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ currentArgs, req *CallRequest) error {
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return fmt.Errorf("no commit is active")
		}
		MarkAmbientRevision(ctx)
		return req.SetArgInput(ctx, "commit", NewInt(commit), false)
	})
	current.Spec.ReadMetadata = ReadMetadata{AmbientHandle: true, PassthroughHandle: true}

	// a commit is a value whose class is its number, so that two calls that
	// make one make two results of one class
	commitOf := func(ctx context.Context, n int) (Result[*cacheTestObject], error) {
		res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: n})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return res.WithContentDigest(ctx, digest.FromString(fmt.Sprintf("commit:%d", n)))
	}

	type loadArgs struct {
		ID ID[*cacheTestObject]
	}
	loadByID := NodeFunc("loadByID", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args loadArgs) (ObjectResult[*cacheTestObject], error) {
		return args.ID.Load(ctx, w.srv)
	})
	loadByID.Spec.ReadMetadata.HandleIdentity = true

	// fixed is a field of the handle that the implementation fixes, as
	// CurrentModule.name is: its value is the same at every commit, and its
	// hook reads the commit from outside the call's inputs, as the hook of
	// CurrentModule.naming does.
	fixed := NodeFuncWithDynamicInputs("fixed", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Result[*cacheTestObject], error) {
		w.statics.Add(1)
		res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: 7})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		return res.WithContentDigest(ctx, digest.FromString("fixed"))
	}, func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}, _ *CallRequest) error {
		MarkAmbientRevision(ctx)
		return nil
	})
	fixed.Spec.ReadMetadata.StaticImplementationField = true

	// workspace is the handle to the commit the work under the context runs
	// at that is keyed to the session, as Query.currentWorkspace is: each call
	// makes its own. A host's is a commit no plan can check.
	workspace := NodeFunc("workspace", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
		w.workspaces.Add(1)
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return Result[*cacheTestObject]{}, fmt.Errorf("no commit is active")
		}
		MarkAmbientRevision(ctx)
		if commit >= hostCommit {
			MarkUncheckableRead(ctx)
		}
		return commitOf(ctx, commit)
	}).WithInput(PerCallInput).AmbientHandle()

	// pin is a lookup that the workspace lock of the commit pins, as a
	// container's tag or a Git ref is: its call is keyed to its session, and its
	// resolver reads the lock, which a host's commit has no plan to check.
	pin := NodeFunc("pin", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args tagged) (Int, error) {
		w.pins.Add(1)
		commit, ok := ctx.Value(activeCommit{}).(int)
		if !ok {
			return 0, fmt.Errorf("no commit is active")
		}
		if commit >= hostCommit {
			MarkUncheckableRead(ctx)
		} else {
			MarkWorkspaceLockRead(ctx)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		return NewInt(w.pinsAt[commit][args.Tag]), nil
	}).WithInput(PerSessionInput).World(WorldInherited)

	pinnedFn := func(name string) Field[*cacheTestObject] {
		return module(name, NodeFunc(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.pinned.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			res, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "pin", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + int(res.Unwrap().(Int))), nil
		}))
	}

	// asksPlain is a call that declines reuse of its result, as one that asked
	// its user a question does, and takes nothing of the commit, which no
	// function reads it through. Every call of it is answered differently.
	asksPlain := NodeFunc("asksPlain", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ tagged) (Int, error) {
		DeclineReuse(ctx)
		return NewInt(int(w.asks.Add(1))), nil
	})
	// viaSession is a resolver keyed to its session that makes that call and
	// doesn't decline reuse of its own result.
	viaSession := NodeFunc("viaSession", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args tagged) (Int, error) {
		asked, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "asksPlain", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
		if err != nil {
			return 0, err
		}
		return asked.Unwrap().(Int), nil
	}).WithInput(PerSessionInput)

	serveFields(Fields[cacheTestQuery]{
		current,
		workspace,
		pin,
		NodeFunc("commit", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args struct{ N Int }) (Result[*cacheTestObject], error) {
			return commitOf(ctx, int(args.N))
		}),
		// another result of the commit, as a call of the same content makes
		NodeFunc("again", func(ctx context.Context, _ ObjectResult[cacheTestQuery], args struct{ N Int }) (Result[*cacheTestObject], error) {
			return commitOf(ctx, int(args.N))
		}),
		// what a function loads from an ID it was given: the result of its
		// class the cache picks for the ID
		loadByID,
		// what a session fetches with a resource it holds: a result that
		// depends on the resource
		NodeFunc("holder", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			leaf, err := cacheTestSessionResourceLeaf(ctx, w.handle)
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1, dependencyResults: []AnyResult{leaf}})
		}),
	}).Install(w.srv)
	// Every run of these gives another answer, so neither follows from its
	// inputs.
	// branch reads where a branch is, which the test moves, once a session.
	branch := NodeFunc("branch", func(context.Context, ObjectResult[cacheTestQuery], tagged) (Int, error) {
		return NewInt(int(w.branch.Load())), nil
	}).WithInput(PerSessionInput).World(WorldExternal)
	Fields[cacheTestQuery]{asksPlain, viaSession, branch}.Install(w.srv)

	sub := NodeFunc("sub", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ pathed) (Result[*cacheTestObject], error) {
		w.hold("sub")
		w.subs.Add(1)
		return NewResultForCurrentCall(ctx, &cacheTestObject{Value: self.Self().Value})
	})
	sub.Spec.ReadMetadata.PassthroughHandle = true

	volatile := Func("volatile", func(_ context.Context, self *cacheTestObject, args pathed) (Int, error) {
		w.reads.Add(1)
		return NewInt(w.file(self.Value, args.Path)), nil
	})
	volatile.Spec.DoNotCache = "the file is read again"

	// a function whose result is good for a minute, however long its call is
	timed := module("timed", NodeFunc("timed", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
		ExpireBy(ctx, time.Now().Add(time.Minute).Unix())
		a, err := w.readInt(ctx, self, "a")
		return NewInt(a), err
	}))

	child := module("child", NodeFuncWithDynamicInputs("child", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
		run := int(w.children.Add(1))
		c, err := w.readInt(ctx, self, "c")
		if err != nil {
			return 0, err
		}
		return NewInt(run*1000 + c), nil
	}, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged, _ *CallRequest) error {
		if w.stamp.Load() {
			MarkAmbientRevision(ctx)
		}
		if w.planRead.Load() {
			_, err := w.readInt(ctx, self, "hook")
			return err
		}
		return nil
	}))
	child.Spec.ReadMetadata.PlanHook.(*serveHook).stamps = true

	// manifested is a read of a file by a field that knows what it reads
	// before it runs, as a read of a Git workspace's file does: its digest is
	// the file's value, and none when the commit has no such file.
	manifested := NodeFuncWithDynamicInputs("manifested", func(ctx context.Context, self ObjectResult[*cacheTestObject], args pathed) (Int, error) {
		w.manifests.Add(1)
		if _, replaying := ctx.Value(activeCommit{}).(int); replaying {
			w.replayed.Add(1)
		}
		return NewInt(w.file(self.Self().Value, args.Path)), nil
	}, func(_ context.Context, self ObjectResult[*cacheTestObject], args pathed, req *CallRequest) error {
		if v := w.file(self.Self().Value, args.Path); v >= 0 {
			req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{
				Label:  call.ExtraDigestLabelManifest,
				Digest: digest.FromString(fmt.Sprintf("file %s %d", args.Path, v)),
			})
		}
		req.CacheEvidence = w.evidence
		req.CacheReported = w.evidence != nil
		return nil
	})

	// manifestedObj is manifested for an object, as a read of a Git workspace's
	// directory or file is: the manifest digest of its call is a digest of the
	// class of the entry it returns. The entry has a content digest, unless
	// leafNoContent is set.
	manifestedObj := NodeFuncWithDynamicInputs("manifestedObj", func(ctx context.Context, self ObjectResult[*cacheTestObject], args pathed) (Result[*cacheTestObject], error) {
		w.manifests.Add(1)
		if _, replaying := ctx.Value(activeCommit{}).(int); replaying {
			w.replayed.Add(1)
		}
		v := w.file(self.Self().Value, args.Path)
		res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: v})
		if err != nil {
			return Result[*cacheTestObject]{}, err
		}
		if w.leafNoContent.Load() {
			return res, nil
		}
		return res.WithContentDigest(ctx, digest.FromString(fmt.Sprintf("file:%s:%d", args.Path, v)))
	}, func(ctx context.Context, self ObjectResult[*cacheTestObject], args pathed, req *CallRequest) error {
		if w.leafStamp.Load() {
			MarkAmbientRevision(ctx)
		}
		if v := w.file(self.Self().Value, args.Path); v >= 0 {
			req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{
				Label:  call.ExtraDigestLabelManifest,
				Digest: digest.FromString(fmt.Sprintf("file %s %d", args.Path, v)),
			})
		}
		return nil
	})

	// valued is a function that returns what a function of a module returns: a
	// result made for its call, a nullable one as the declared type says. It
	// reads the file a, as fn does, and build makes what it returns from it.
	valued := func(name string, declared Typed, nullable bool, build func(ctx context.Context, a int) (Result[Typed], error)) Field[*cacheTestObject] {
		field := NodeFunc(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Result[Typed], error) {
			w.fns.Add(1)
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return Result[Typed]{}, err
			}
			return build(ctx, a)
		})
		field.Spec.Type = declared
		if nullable {
			// a module's nullable result is the value through its nullable
			// view, which the field takes off before the cache is given it
			field.Spec.Type = DynamicNullable{Elem: declared}
			plain := field.Func
			field.Func = func(ctx context.Context, self ObjectResult[*cacheTestObject], args map[string]Input, view call.View) (AnyResult, error) {
				res, err := plain(ctx, self, args, view)
				if err != nil || res == nil {
					return nil, err
				}
				return res.NullableWrapped(), nil
			}
		}
		return module(name, field)
	}
	stringsType := DynamicResultArrayOutput{Elem: String("")}
	gridKids := NodeFunc("gridKids", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Result[Typed], error) {
		w.fns.Add(1)
		rows := [][]string{{"k1", "k2"}, {"k2", "k1"}}
		grid := DynamicResultArrayOutput{Elem: DynamicResultArrayOutput{Elem: &cacheTestObject{}}}
		for _, row := range rows {
			list := DynamicResultArrayOutput{Elem: &cacheTestObject{}}
			for _, path := range row {
				dir, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString(path)}}})
				if err != nil {
					return Result[Typed]{}, err
				}
				list.Values = append(list.Values, dir)
			}
			res, err := NewResultForCurrentCall[Typed](ctx, list)
			if err != nil {
				return Result[Typed]{}, err
			}
			grid.Values = append(grid.Values, res)
		}
		return NewResultForCurrentCall[Typed](ctx, grid)
	})
	gridKids.Spec.Type = DynamicResultArrayOutput{Elem: DynamicResultArrayOutput{Elem: &cacheTestObject{}}}

	serveFields(Fields[*cacheTestObject]{
		manifested,
		manifestedObj,
		// functions that return a list of strings, a list of them, and a
		// string, each made of results as a function of a module returns them
		valued("tags", stringsType, true, func(ctx context.Context, a int) (Result[Typed], error) {
			return serveStringList(ctx, fmt.Sprintf("v%d", a), fmt.Sprintf("w%d", a))
		}),
		valued("tagsNonNull", stringsType, false, func(ctx context.Context, a int) (Result[Typed], error) {
			return serveStringList(ctx, fmt.Sprintf("v%d", a), fmt.Sprintf("w%d", a))
		}),
		// the lists of a grid hold different items, and the last is empty: the
		// first items of two of its lists are two items, and a list with none
		// is a list
		valued("grid", DynamicResultArrayOutput{Elem: stringsType}, false, func(ctx context.Context, a int) (Result[Typed], error) {
			return serveStringGrid(ctx, []string{fmt.Sprintf("v%d", a), fmt.Sprintf("w%d", a)}, []string{fmt.Sprintf("x%d", a), fmt.Sprintf("y%d", a)}, nil)
		}),
		valued("label", String(""), true, func(ctx context.Context, a int) (Result[Typed], error) {
			return NewResultForCurrentCall[Typed](ctx, String(fmt.Sprintf("v%d", a)))
		}),
		Func("read", func(_ context.Context, self *cacheTestObject, args pathed) (Int, error) {
			w.hold("read")
			w.reads.Add(1)
			value := w.file(self.Value, args.Path)
			if w.readHook != nil {
				value = w.readHook(args.Path, value)
			}
			return NewInt(value), nil
		}),
		// a read of a file whose hook also reads the workspace lock, as the hook of
		// a read of a module's source does when the lock pins what the module is
		// made of
		NodeFuncWithDynamicInputs("readPinned", func(_ context.Context, self ObjectResult[*cacheTestObject], args pathed) (Int, error) {
			w.reads.Add(1)
			return NewInt(w.file(self.Self().Value, args.Path)), nil
		}, func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ pathed, _ *CallRequest) error {
			if w.lockOnRead.Load() {
				MarkWorkspaceLockRead(ctx)
			}
			return nil
		}),
		sub,
		fixed,
		volatile,
		timed,
		// functions that look up what the lock pins
		pinnedFn("pinned"),
		pinnedFn("pinnedToo"),
		// a function that reads a file by a field that reads the lock too
		module("viaPinnedRead", NodeFunc("viaPinnedRead", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			res, err := self.Select(ctx, w.srv, Selector{Field: "readPinned", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + int(res.Unwrap().(Int))), nil
		})),
		module("fn", NodeFunc("fn", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		})),
		// a function that reads its file by the field that knows what it reads
		module("fnManifest", NodeFunc("fnManifest", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			res, err := self.Select(ctx, w.srv, Selector{Field: "manifested", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + int(res.Unwrap().(Int))), nil
		})),
		// a function that reports what the cache decided for its call
		module("fnEvidence", NodeFuncWithDynamicInputs("fnEvidence", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads the file its tag names, so that the plan of
		// each tag is another, and reports what the cache decided for its call
		module("readsTag", NodeFuncWithDynamicInputs("readsTag", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, args.Tag)
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads the file its commit's mode names, so that it
		// reads by another plan at each mode, and reports what the cache decided
		// for its call
		module("readsMode", NodeFuncWithDynamicInputs("readsMode", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			mode, err := w.readInt(ctx, self, "mode")
			if err != nil {
				return 0, err
			}
			a, err := w.readInt(ctx, self, fmt.Sprint("f", mode))
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads a file by the field that knows what it reads,
		// and returns what it holds: the read is a leaf of its plan
		module("fnLeaf", NodeFuncWithDynamicInputs("fnLeaf", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			leaf, err := self.Select(ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + leaf.Unwrap().(*cacheTestObject).Value), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads a file by that field twice, giving what it returned a
		// content digest between the reads
		module("fnLeafTaught", NodeFuncWithDynamicInputs("fnLeafTaught", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			read := func() (AnyResult, error) {
				return self.Select(ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			}
			leaf, err := read()
			if err != nil {
				return 0, err
			}
			if err := w.c.TeachContentDigest(ctx, leaf, digest.FromString("taught")); err != nil {
				return 0, err
			}
			again, err := read()
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + again.Unwrap().(*cacheTestObject).Value), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads a file the same way and then makes a value from
		// the object that returned and calls a function with it: the read is
		// taken by the step that derives the value
		module("fnLeafTaken", NodeFuncWithDynamicInputs("fnLeafTaken", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.fns.Add(1))
			leaf, err := self.Select(ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return 0, err
			}
			tag := []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}
			derived, err := leaf.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "derive", Args: tag})
			if err != nil {
				return 0, err
			}
			res, err := derived.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "child2", Args: tag})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + int(res.Unwrap().(Int))), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reads a file by that field, and returns the entry of
		// another call: the directory it also reads
		module("fnLeafForeign", NodeFuncWithDynamicInputs("fnLeafForeign", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResult[*cacheTestObject], error) {
			w.fns.Add(1)
			if _, err := self.Select(ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}}); err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return res.(ObjectResult[*cacheTestObject]), nil
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})),
		// a function that reports what the cache decided for its call, and
		// returns the entry of another call: the directory it reads
		module("fnForeign", NodeFuncWithDynamicInputs("fnForeign", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResult[*cacheTestObject], error) {
			w.fns.Add(1)
			res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return res.(ObjectResult[*cacheTestObject]), nil
		}, func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidenceOf(ctx)
			req.CacheReported = req.CacheEvidence != nil
			return nil
		})),
		// a directory of the commit: a value whose class is its content
		NodeFunc("dir", func(ctx context.Context, self ObjectResult[*cacheTestObject], args pathed) (Result[*cacheTestObject], error) {
			w.hold("dir")
			w.dirs.Add(1)
			v := w.file(self.Self().Value, args.Path)
			res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: v})
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return res.WithContentDigest(ctx, digest.FromString(fmt.Sprintf("dir:%d", v)))
		}),
		// a value made from another, by a call that takes nothing of the commit
		NodeFunc("derive", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Result[*cacheTestObject], error) {
			w.hold("derive")
			w.derives.Add(1)
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: self.Self().Value * 2})
		}),
		// a function that may return no value
		module("maybe", NodeFunc("maybe", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Nullable[Int], error) {
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return Nullable[Int]{}, err
			}
			if a == 0 {
				return Null[Int](), nil
			}
			return NonNull(NewInt(run*1000 + a)), nil
		})),
		// a function that returns a list of objects, each a directory of the
		// commit
		module("kids", NodeFunc("kids", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResultArray[*cacheTestObject], error) {
			w.fns.Add(1)
			var out ObjectResultArray[*cacheTestObject]
			for _, path := range []string{"k1", "k2"} {
				res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString(path)}}})
				if err != nil {
					return nil, err
				}
				out = append(out, res.(ObjectResult[*cacheTestObject]))
			}
			return out, nil
		})),
		// a function that returns a list of lists of objects: directories of the
		// commit, the first of each list another one
		module("gridKids", gridKids),
		// a function that declines to persist what it returns
		module("declines", NodeFunc("declines", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			DeclinePersistence(ctx)
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		})),
		// a function whose result is never reused, as the result of a call that
		// asked its user a question, or read a secret through its owner's host and
		// returned what it built itself, is (core's declineOwnerSecretReuse)
		module("prompted", NodeFuncWithDynamicInputs("prompted", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			DeclinePersistence(ctx)
			ExpireBy(ctx, time.Now().Unix())
			run := int(w.fns.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		}, reportsEvidence)),
		// the same, for a call that returns the entry of another call, as one that
		// asked its user a question does
		module("promptedForeign", NodeFuncWithDynamicInputs("promptedForeign", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResult[*cacheTestObject], error) {
			DeclinePersistence(ctx)
			ExpireBy(ctx, time.Now().Unix())
			w.fns.Add(1)
			res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return res.(ObjectResult[*cacheTestObject]), nil
		}, reportsEvidence)),
		// a function that declines reuse of what it returns
		module("declinesReuse", NodeFuncWithDynamicInputs("declinesReuse", declinesReuse, reportsEvidence)),
		// the same, for a function that is called by another, whose call reports
		// nothing: the evidence is the call's of the function above
		module("declinesReuseChild", NodeFunc("declinesReuseChild", declinesReuse)),
		// the same, for a call that returns the entry of another call
		module("declinesReuseForeign", NodeFuncWithDynamicInputs("declinesReuseForeign", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResult[*cacheTestObject], error) {
			DeclineReuse(ctx)
			w.fns.Add(1)
			res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return res.(ObjectResult[*cacheTestObject]), nil
		}, reportsEvidence)),
		// a function that calls one that declines reuse of what it returns
		module("overDeclinedReuse", NodeFuncWithDynamicInputs("overDeclinedReuse", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.parents.Add(1))
			child, err := self.Select(ctx, w.srv, Selector{Field: "declinesReuseChild", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + int(child.Unwrap().(Int))), nil
		}, reportsEvidence)),
		// a function that reads a file of the commit, and calls what declines reuse
		// of its result without taking anything of the commit, or by a resolver
		// that does, and returns what it was answered
		module("overAsksPlain", overAsks("overAsksPlain", "asksPlain")),
		module("overViaSession", overAsks("overViaSession", "viaSession")),
		module("overBranch", overAsks("overBranch", "branch")),
		// a function that declines to persist what it returns, which is the entry
		// of another call, and expires nothing: a function that read a secret
		// through its owner's host and returned a build that the cache holds
		module("declinesForeign", NodeFunc("declinesForeign", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (ObjectResult[*cacheTestObject], error) {
			DeclinePersistence(ctx)
			w.fns.Add(1)
			res, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
			if err != nil {
				return ObjectResult[*cacheTestObject]{}, err
			}
			return res.(ObjectResult[*cacheTestObject]), nil
		})),
		// a function that used a resource of its session that its call's key
		// does not name
		module("needs", NodeFunc("needs", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			held, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "holder"})
			if err != nil {
				return 0, err
			}
			if err := RequireSessionResourcesOf(ctx, held); err != nil {
				return 0, err
			}
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + a), nil
		})),
		// a function of a module that returns the value of the object it is called on
		slotless("take", NodeFunc("take", func(_ context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			return NewInt(self.Self().Value), nil
		})),
		slotless("child2", NodeFunc("child2", func(_ context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.children.Add(1))
			return NewInt(run*1000 + self.Self().Value), nil
		})),
		module("useDir", NodeFunc("useDir", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.fns.Add(1))
			src, err := self.Select(ctx, w.srv, Selector{Field: "dir", Args: []NamedInput{{Name: "path", Value: NewString("src")}}})
			if err != nil {
				return 0, err
			}
			tag := []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}
			derived, err := src.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "derive", Args: tag})
			if err != nil {
				return 0, err
			}
			res, err := derived.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "child2", Args: tag})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + int(res.Unwrap().(Int))), nil
		})),
		// a function that finds the commit it runs at as a module does
		module("viaCurrent", NodeFunc("viaCurrent", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			cur, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "current"})
			if err != nil {
				return 0, err
			}
			x, err := w.readInt(ctx, cur.(AnyObjectResult), "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + x), nil
		})),
		// a function that finds the commit it runs at by the handle that is
		// keyed to its session
		module("viaWorkspace", NodeFunc("viaWorkspace", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
			if err != nil {
				return 0, err
			}
			x, err := w.readInt(ctx, ws.(AnyObjectResult), "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + x), nil
		})),
		// a function that finds the commit it runs at by the handle that is
		// keyed to its session twice, and reads through each
		module("viaWorkspaceTwice", NodeFunc("viaWorkspaceTwice", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			sum := 0
			for range 2 {
				ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				x, err := w.readInt(ctx, ws.(AnyObjectResult), "a")
				if err != nil {
					return 0, err
				}
				sum += x
			}
			return NewInt(run*1000 + sum), nil
		})),
		// a function that finds the commit it runs at by the handle that is
		// keyed to its session in several goroutines released together, and
		// reads a file through each handle: each call is a result of its own, of
		// one class, made while another call makes the step
		module("viaWorkspaceTogether", NodeFuncWithDynamicInputs("viaWorkspaceTogether", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			sum, err := together(handlesTogether, func(int) (int, error) {
				ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				return w.readInt(ctx, ws.(AnyObjectResult), "a")
			})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + sum), nil
		}, reportsEvidence)),
		// functions that read a file as a directory through the handle that is
		// keyed to its session in two goroutines released together, and make a
		// value from each directory: one in the goroutines, one after them
		module("viaDirsTogether", dirsTogether("viaDirsTogether", false)),
		module("deriveDirsTogether", dirsTogether("deriveDirsTogether", true)),
		// a function that finds a handle of the handle that is keyed to its
		// session in two goroutines released together, which is no handle keyed
		// to its session itself, and reads a file through each
		module("viaSubsTogether", NodeFuncWithDynamicInputs("viaSubsTogether", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			sum, err := together(togetherPair, func(int) (int, error) {
				ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				d, err := ws.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "sub", Args: []NamedInput{{Name: "path", Value: NewString("d")}}})
				if err != nil {
					return 0, err
				}
				return w.readInt(ctx, d.(AnyObjectResult), "x")
			})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + sum), nil
		}, reportsEvidence)),
		// the same, which then finds the handle again through each of the two
		// handles of the commit, and reads through it: the cache returns the entry
		// each call made, and one of them is not the entry the step was made with
		module("viaSubsAgain", NodeFuncWithDynamicInputs("viaSubsAgain", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			sub := []NamedInput{{Name: "path", Value: NewString("d")}}
			workspaces := make([]AnyResult, togetherPair)
			sum, err := together(togetherPair, func(i int) (int, error) {
				ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				workspaces[i] = ws
				d, err := ws.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "sub", Args: sub})
				if err != nil {
					return 0, err
				}
				return w.readInt(ctx, d.(AnyObjectResult), "x")
			})
			if err != nil {
				return 0, err
			}
			for _, ws := range workspaces {
				d, err := ws.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "sub", Args: sub})
				if err != nil {
					return 0, err
				}
				x, err := w.readInt(ctx, d.(AnyObjectResult), "x")
				if err != nil {
					return 0, err
				}
				sum += x
			}
			return NewInt(run*1000 + sum), nil
		}, reportsEvidence)),
		// a function that finds the commit it runs at by that handle again
		// where the commit is another, as when a module is served between the
		// two
		module("viaWorkspaceChanged", NodeFunc("viaWorkspaceChanged", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			sum := 0
			for i := range 2 {
				at := context.WithValue(ctx, activeCommit{}, self.Self().Value+i*10)
				ws, err := w.srv.Root().Select(at, w.srv, Selector{Field: "workspace"})
				if err != nil {
					return 0, err
				}
				x, err := w.readInt(at, ws.(AnyObjectResult), "a")
				if err != nil {
					return 0, err
				}
				sum += x
			}
			return NewInt(run*1000 + sum), nil
		})),
		// a function that calls a function on what the implementation fixes of
		// the handle to its commit, and reads through the handle
		module("viaFixed", NodeFunc("viaFixed", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.fns.Add(1))
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			cur, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "current"})
			if err != nil {
				return 0, err
			}
			x, err := w.readInt(ctx, cur.(AnyObjectResult), "a")
			if err != nil {
				return 0, err
			}
			fixed, err := cur.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "fixed"})
			if err != nil {
				return 0, err
			}
			res, err := fixed.(AnyObjectResult).Select(ctx, w.srv, Selector{Field: "child2", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + int(res.Unwrap().(Int)) + x), nil
		})),
		// a function that reads through what it loads from the ID of the commit
		// it runs at
		module("viaLoad", NodeFunc("viaLoad", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			id, err := self.ID()
			if err != nil {
				return 0, err
			}
			loaded, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "loadByID", Args: []NamedInput{{Name: "id", Value: NewID[*cacheTestObject](id)}}})
			if err != nil {
				return 0, err
			}
			x, err := w.readInt(ctx, loaded.(AnyObjectResult), "a")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + x), nil
		})),
		module("viaSub", NodeFunc("viaSub", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			run := int(w.fns.Add(1))
			d, err := self.Select(ctx, w.srv, Selector{Field: "sub", Args: []NamedInput{{Name: "path", Value: NewString("d")}}})
			if err != nil {
				return 0, err
			}
			x, err := w.readInt(ctx, d.(AnyObjectResult), "x")
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000 + x), nil
		})),
		module("build", NodeFunc("build", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Result[*cacheTestObject], error) {
			run := int(w.builds.Add(1))
			a, err := w.readInt(ctx, self, "a")
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: run*1000 + a})
		})),
		child,
		module("parent", NodeFunc("parent", func(ctx context.Context, self ObjectResult[*cacheTestObject], args tagged) (Int, error) {
			run := int(w.parents.Add(1))
			p, err := w.readInt(ctx, self, "p")
			if err != nil {
				return 0, err
			}
			child, err := self.Select(ctx, w.srv, Selector{Field: "child", Args: []NamedInput{{Name: "tag", Value: NewString(args.Tag)}}})
			if err != nil {
				return 0, err
			}
			return NewInt(run*1000000 + p*10000 + int(child.Unwrap().(Int))), nil
		})),
	}).Install(w.srv)
	return w
}

// setLock gives the workspace lock a commit holds, and what it pins.
func (w *serveWorld) setLock(commit int, lock string, pins map[string]int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.locks[commit] = lock
	w.pinsAt[commit] = pins
}

// lockIdentity tells the workspace lock apart for the commit that is active:
// the answer of the step of a plan that reads it.
func (w *serveWorld) lockIdentity(ctx context.Context) (string, error) {
	w.lockAsked.Add(1)
	commit, ok := ctx.Value(activeCommit{}).(int)
	switch {
	case !ok:
		return "", fmt.Errorf("no commit is active")
	case commit >= hostCommit || w.lockFails.Load():
		return "", fmt.Errorf("the lock of commit %d cannot be told apart", commit)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return lockAnswer(w.locks[commit]), nil
}

// lockPin is what the lock of the commit that is active pins for a lookup.
func (w *serveWorld) lockPin(ctx context.Context, name string) (string, bool, error) {
	commit, ok := ctx.Value(activeCommit{}).(int)
	if !ok {
		return "", false, fmt.Errorf("no commit is active")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	pin, pinned := w.pinsAt[commit][name]
	return strconv.Itoa(pin), pinned, nil
}

// lockAnswer is what the step that reads the workspace lock answers for a lock.
func lockAnswer(lock string) string {
	return digest.FromString("lock:" + lock).String()
}

// file is the value of a file at a commit: -1 when the commit has none.
func (w *serveWorld) file(commit int, path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v, ok := w.files[commit][path]; ok {
		return v
	}
	return -1
}

// set gives the files of a commit.
func (w *serveWorld) set(commit int, files map[string]int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.files[commit] = files
}

// readInt is a read of a file through obj, made with ctx.
func (w *serveWorld) readInt(ctx context.Context, obj AnyObjectResult, path string) (int, error) {
	res, err := obj.Select(ctx, w.srv, Selector{Field: "read", Args: []NamedInput{{Name: "path", Value: NewString(path)}}})
	if err != nil {
		return 0, err
	}
	return int(res.Unwrap().(Int)), nil
}

// commit is the object that stands for a commit: the slot of the calls made on
// it.
func (w *serveWorld) commit(n int) AnyObjectResult {
	w.t.Helper()
	return w.commitIn(w.ctx, n)
}

// commitIn is commit, made in the session of ctx.
func (w *serveWorld) commitIn(ctx context.Context, n int) AnyObjectResult {
	w.t.Helper()
	res, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "commit", Args: []NamedInput{{Name: "n", Value: NewInt(n)}}})
	require.NoError(w.t, err)
	obj := res.(AnyObjectResult)
	w.mu.Lock()
	w.slots[resultID(res)] = obj
	w.mu.Unlock()
	return obj
}

// session is a session of the world's cache, one that has bound the world's
// session resource or one that has not.
func (w *serveWorld) session(name string, bound bool) context.Context {
	w.t.Helper()
	sctx := ContextWithCache(engine.ContextWithClientMetadata(w.t.Context(), &engine.ClientMetadata{
		ClientID:  name + "-client",
		SessionID: name,
	}), w.c)
	if bound {
		require.NoError(w.t, w.c.BindSessionResource(sctx, name, name+"-client", w.handle, "bound"))
	}
	w.t.Cleanup(func() { _ = w.c.ReleaseSession(context.WithoutCancel(sctx), name) })
	return sctx
}

// older makes a result of the class of the commit, which the commit's own
// result, made after it, is not: an ID of the commit's result is resolved to
// this one, the lowest of its class.
func (w *serveWorld) older(n int) AnyResult {
	w.t.Helper()
	res, err := w.srv.Root().Select(w.ctx, w.srv, Selector{Field: "again", Args: []NamedInput{{Name: "n", Value: NewInt(n)}}})
	require.NoError(w.t, err)
	return res
}

// lose makes the cache hold no result of the read of the file a at the commit,
// as an engine that was sent what the function read and not what its reads
// returned holds none. What names the read, its class and its digests, stays: the records that have the read as an answer
// hold the class.
func (w *serveWorld) lose(commit int) {
	w.t.Helper()
	res, err := w.commit(commit).Select(w.ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
	require.NoError(w.t, err)
	require.True(w.t, res.HitCache(), "the read was made")
	mergeTestExpire(w.c, res.cacheSharedResult())
}

// call is the call of a function on a commit.
func (w *serveWorld) call(commit int, field, tag string) (AnyResult, error) {
	return w.callWith(w.ctx, commit, field, tag)
}

func (w *serveWorld) callWith(ctx context.Context, commit int, field, tag string) (AnyResult, error) {
	return w.commitIn(ctx, commit).Select(ctx, w.srv, Selector{Field: field, Args: []NamedInput{{Name: "tag", Value: NewString(tag)}}})
}

// valueIn is value for a call made in a session of its own, as a client of
// another session is served the workspace of another commit.
func (w *serveWorld) valueIn(ctx context.Context, commit int, field, tag string) (int, AnyResult) {
	w.t.Helper()
	res, err := w.callWith(ctx, commit, field, tag)
	require.NoError(w.t, err)
	return int(res.Unwrap().(Int)), res
}

// value is what a call returned, as the number it holds.
func (w *serveWorld) value(commit int, field, tag string) (int, AnyResult) {
	w.t.Helper()
	res, err := w.call(commit, field, tag)
	require.NoError(w.t, err)
	return int(res.Unwrap().(Int)), res
}

// serveStringList is the list of strings a function of a module returns, as
// ListType.ConvertFromSDKResult makes it: an item is a result of the call that
// has no row, and no call of its own.
func serveStringList(ctx context.Context, values ...string) (Result[Typed], error) {
	list := DynamicResultArrayOutput{Elem: String("")}
	for _, value := range values {
		item, err := NewResultForCurrentCall(ctx, String(value))
		if err != nil {
			return Result[Typed]{}, err
		}
		list.Values = append(list.Values, item)
	}
	return NewResultForCurrentCall[Typed](ctx, list)
}

// serveStringGrid is a list of such lists, as a function of a module returns
// them: each list is a result of the call, and holds its items as one does.
func serveStringGrid(ctx context.Context, rows ...[]string) (Result[Typed], error) {
	grid := DynamicResultArrayOutput{Elem: DynamicResultArrayOutput{Elem: String("")}}
	for _, row := range rows {
		list, err := serveStringList(ctx, row...)
		if err != nil {
			return Result[Typed]{}, err
		}
		grid.Values = append(grid.Values, list)
	}
	return NewResultForCurrentCall[Typed](ctx, grid)
}

// serveText is a value as text: a list as its items, a missing item as nil, an
// object as the number it holds.
func serveText(val Typed) string {
	switch val := val.(type) {
	case DynamicResultArrayOutput:
		items := make([]string, len(val.Values))
		for i, item := range val.Values {
			items[i] = "nil"
			if item != nil && item.Unwrap() != nil {
				items[i] = serveText(item.Unwrap())
			}
		}
		return fmt.Sprint(items)
	case *cacheTestObject:
		return fmt.Sprint(val.Value)
	}
	return fmt.Sprint(val)
}

// serveItems reads the items of a list as a client that selects them does
// (Result.NthValue), at every depth: each item, then the items of the list it
// is. It returns the entry of each in the order it was read, and what it
// holds as text.
func (w *serveWorld) serveItems(res AnyResult) ([]sharedResultID, []string) {
	w.t.Helper()
	var rows []sharedResultID
	var texts []string
	ctx := ContextWithServer(w.ctx, w.srv)
	var read func(list AnyResult)
	read = func(list AnyResult) {
		enum, ok := list.Unwrap().(Enumerable)
		if !ok {
			return
		}
		for i := 1; i <= enum.Len(); i++ {
			item, err := list.NthValue(ctx, i)
			require.NoError(w.t, err)
			require.NotNil(w.t, item, "item %d", i)
			rows = append(rows, item.cacheSharedResult().id)
			texts = append(texts, serveText(item.Unwrap()))
			read(item)
		}
	}
	read(w.valueOf(res))
	return rows, texts
}

// serveHeldItems are the entries that the items a list holds have: none, for
// a list of a module, whose items stay in it until a read gives one a row.
func serveHeldItems(res AnyResult) []sharedResultID {
	var rows []sharedResultID
	if list, ok := res.Unwrap().(DynamicResultArrayOutput); ok {
		for _, item := range list.Values {
			if item == nil {
				continue
			}
			rows = append(rows, item.cacheSharedResult().id)
			rows = append(rows, serveHeldItems(item)...)
		}
	}
	return rows
}

// valueOf is the value of the result of a call, which a nullable result holds
// through its view.
func (w *serveWorld) valueOf(res AnyResult) AnyResult {
	w.t.Helper()
	deref, ok := res.DerefValue()
	require.True(w.t, ok, "the call returned a value")
	return deref
}

// decodeLater leaves the entry of res as an engine holds it after a restart,
// or when a merge installed it: its value is a stored payload, which the next
// call that is answered by it decodes.
func (w *serveWorld) decodeLater(res AnyResult) {
	w.t.Helper()
	record, err := w.c.CapturePersistedRecord(w.ctx, res)
	require.NoError(w.t, err)
	row := res.cacheSharedResult()
	row.payloadMu.Lock()
	defer row.payloadMu.Unlock()
	row.hasValue, row.self = false, nil
	row.persistedEnvelope = &record.Envelope
	row.payloadRevision++
}

// depsOf is the entries a result depends on.
func (w *serveWorld) depsOf(res AnyResult) resultIDSet {
	w.t.Helper()
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	return slices.Clone(res.cacheSharedResult().deps)
}

// holdsOnlyItsOwn is the error that saving the entry of res as it stands, and
// importing it into another cache, would meet: a record that names an entry
// its row does not depend on is refused by the import, and the engine that
// meets it starts again with no cache.
func (w *serveWorld) holdsOnlyItsOwn(res AnyResult) error {
	w.t.Helper()
	record, err := w.c.CapturePersistedRecord(w.ctx, res)
	require.NoError(w.t, err)
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	row := res.cacheSharedResult()
	return validateStoredOwnership(&sharedResult{id: row.id, deps: slices.Clone(row.deps), persistedEnvelope: &record.Envelope, resultCall: row.loadResultCall()})
}

// A function that returned a list of strings is answered with a list of the
// call's own, as the function would have returned it: the value, not the view
// of it that a decoded row presents. The list holds its items inline, as the
// function's list does, and an item gets a row only when a client reads it,
// which names the item by the call's list and its place in it. So the first
// items of two lists of a list of lists are two items, and the call depends on
// nothing of the call the target was made for. It is so whether the target was
// made by this engine or is a payload that is decoded now, as after a restart
// or a merge, and whether the type is nullable.
func TestACallThatReturnedAListOfStringsIsAnsweredWithAListOfItsOwn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		// self is what the entry of a result of the call holds
		self    Typed
		decoded bool
		want    string
		// items are the items a client reads, in the order it reads them
		items []string
	}{
		{"tags", DynamicResultArrayOutput{}, false, "[v5 w5]", []string{"v5", "w5"}},
		{"tags", DynamicResultArrayOutput{}, true, "[v5 w5]", []string{"v5", "w5"}},
		{"tagsNonNull", DynamicResultArrayOutput{}, false, "[v5 w5]", []string{"v5", "w5"}},
		{"tagsNonNull", DynamicResultArrayOutput{}, true, "[v5 w5]", []string{"v5", "w5"}},
		{"grid", DynamicResultArrayOutput{}, false, "[[v5 w5] [x5 y5] []]", []string{"[v5 w5]", "v5", "w5", "[x5 y5]", "x5", "y5", "[]"}},
		{"grid", DynamicResultArrayOutput{}, true, "[[v5 w5] [x5 y5] []]", []string{"[v5 w5]", "v5", "w5", "[x5 y5]", "x5", "y5", "[]"}},
		{"label", String(""), false, "v5", nil},
		{"label", String(""), true, "v5", nil},
	} {
		name := fmt.Sprintf("%s made here", tc.field)
		if tc.decoded {
			name = fmt.Sprintf("%s decoded", tc.field)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"a": 5})
			w.set(2, map[string]int{"a": 5})

			first, err := w.call(1, tc.field, "t")
			require.NoError(t, err)
			require.Equal(t, tc.want, serveText(w.valueOf(first).Unwrap()))
			require.EqualValues(t, 1, w.fns.Load())
			require.NoError(t, w.holdsOnlyItsOwn(first))
			for _, row := range serveHeldItems(w.valueOf(first)) {
				require.Zero(t, row, "an item of the list has no row until a client reads it")
			}
			firstRows, firstItems := w.serveItems(first)
			require.Equal(t, tc.items, firstItems)
			if tc.decoded {
				w.decodeLater(first)
			}

			second, err := w.call(2, tc.field, "t")
			require.NoError(t, err)
			require.True(t, second.HitCache())
			require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
			require.Equal(t, tc.want, serveText(w.valueOf(second).Unwrap()), "the value the function returned")
			require.NotEqual(t, first.cacheSharedResult().id, second.cacheSharedResult().id, "a list of the call's own")

			// what the cache would save of it names what it depends on, and
			// holds the items inline: none of them is a reference to a row
			require.NoError(t, w.holdsOnlyItsOwn(second))
			record, err := w.c.CapturePersistedRecord(w.ctx, second)
			require.NoError(t, err)
			requireNoItemRows(t, record.Envelope)
			// and what it holds is the value, as a function returns it
			require.IsType(t, tc.self, second.cacheSharedResult().loadSelf())
			for _, row := range serveHeldItems(w.valueOf(second)) {
				require.Zero(t, row, "an item of the list has no row until a client reads it")
			}

			// a client reads each item at its own place, as an entry of the
			// call's list and none of the call that made the target
			secondRows, secondItems := w.serveItems(second)
			require.Equal(t, tc.items, secondItems, "each item at its own place")
			require.Len(t, secondRows, len(firstRows))
			seen := map[sharedResultID]bool{}
			for _, row := range secondRows {
				require.NotZero(t, row, "every item a client reads is an entry")
				require.NotContains(t, firstRows, row, "an item of the call that made the target")
				require.False(t, seen[row], "an entry for each item")
				seen[row] = true
			}
			deps := w.depsOf(second)
			require.False(t, deps.has(first.cacheSharedResult().id), "the call depends on the result of the call that made the target")
			for _, row := range firstRows {
				require.False(t, deps.has(row), "the call depends on an item of the call that made the target")
			}
			if !tc.decoded {
				// the list of the call that made the target is as it was
				require.Equal(t, tc.want, serveText(w.valueOf(first).Unwrap()))
				again, againItems := w.serveItems(first)
				require.Equal(t, firstRows, again)
				require.Equal(t, tc.items, againItems)
			}
		})
	}
}

// requireNoItemRows asserts that a saved list holds its items in itself, at
// every depth: no item is a reference to a row.
func requireNoItemRows(t *testing.T, env PersistedResultEnvelope) {
	t.Helper()
	for i, item := range env.Items {
		require.NotEqual(t, persistedResultKindRef, item.Kind, "item %d is a row", i+1)
		requireNoItemRows(t, item)
	}
}

// A function that returned a list of lists of objects is answered with that
// list, as a list of objects is, and its items are at their own places: the
// first item of its second list is not the first item of its first. It is so
// whether the target was made by this engine or is a payload that is decoded
// now, as after a restart or a merge.
func TestACallThatReturnedAListOfListsOfObjectsIsAnsweredWithTheList(t *testing.T) {
	t.Parallel()
	for _, decoded := range []bool{false, true} {
		name := "made here"
		if decoded {
			name = "decoded"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"k1": 1, "k2": 2})
			w.set(2, map[string]int{"k1": 1, "k2": 2})
			w.set(3, map[string]int{"k1": 1, "k2": 9})
			want := []string{"[1 2]", "1", "2", "[2 1]", "2", "1"}

			first, err := w.call(1, "gridKids", "t")
			require.NoError(t, err)
			require.EqualValues(t, 1, w.fns.Load())
			require.Equal(t, "[[1 2] [2 1]]", serveText(w.valueOf(first).Unwrap()))
			firstRows, firstItems := w.serveItems(first)
			require.Equal(t, want, firstItems)
			if decoded {
				w.decodeLater(first)
			}

			second, err := w.call(2, "gridKids", "t")
			require.NoError(t, err)
			require.True(t, second.HitCache())
			require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
			require.Equal(t, resultID(first), resultID(second), "the list the function returned")
			secondRows, secondItems := w.serveItems(second)
			require.Equal(t, want, secondItems, "each item at its own place")
			require.Equal(t, firstRows, secondRows, "the entries of the list the function returned")

			third, err := w.call(3, "gridKids", "t")
			require.NoError(t, err)
			require.False(t, third.HitCache())
			require.EqualValues(t, 2, w.fns.Load())
			require.NotEqual(t, resultID(first), resultID(third))
			_, thirdItems := w.serveItems(third)
			require.Equal(t, []string{"[1 9]", "1", "9", "[9 1]", "9", "1"}, thirdItems)
		})
	}
}

// A copy of a list of scalars is made of results of its own, which hold no row
// and no call of their own, and holds nothing of the list it was made from.
func TestACopyOfAListOfScalarsHoldsNothingOfTheList(t *testing.T) {
	t.Parallel()
	frame := func(field string, val Typed) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(val.Type())}
	}
	inner := DynamicResultArrayOutput{Elem: String("")}
	source := DynamicResultArrayOutput{Elem: inner}
	nested := DynamicResultArrayOutput{Elem: String("")}
	for i, v := range []string{"a", "b"} {
		item, err := NewResultForCall(String(v), frame(fmt.Sprintf("item-%d", i), String("")))
		require.NoError(t, err)
		nested.Values = append(nested.Values, item)
	}
	nestedRes, err := NewResultForCall[Typed](nested, frame("nested", nested))
	require.NoError(t, err)
	source.Values = []AnyResult{nestedRes, nestedRes, nil}
	sourceItems := slices.Clone(source.Values)

	call := frame("copy", source)
	copied, err := copyReadServedValue(source, call)
	require.NoError(t, err)
	require.Equal(t, "[[a b] [a b] nil]", serveText(copied.Unwrap()))

	list := copied.Unwrap().(DynamicResultArrayOutput)
	require.Len(t, list.Values, 3)
	require.Nil(t, list.Values[2], "a missing item stays missing")
	require.Equal(t, sourceItems, source.Values, "the list it was made from is as it was")
	require.NotSame(t, nestedRes.cacheSharedResult(), list.Values[0].cacheSharedResult())
	require.NotSame(t, list.Values[0].cacheSharedResult(), list.Values[1].cacheSharedResult(), "a result for each item")
	// the frame of an item is the call's: it names no position
	requireFramedByCall := func(item AnyResult) {
		t.Helper()
		require.Zero(t, item.cacheSharedResult().id, "an item of a list has no row")
		itemCall := item.cacheSharedResult().loadResultCall()
		require.Zero(t, itemCall.Nth, "an item has no call of its own")
		require.Equal(t, call.Field, itemCall.Field)
		require.Equal(t, call.Type, itemCall.Type)
	}
	for _, own := range list.Values[:2] {
		requireFramedByCall(own)
		items := own.Unwrap().(DynamicResultArrayOutput).Values
		require.Len(t, items, 2)
		for j, item := range items {
			require.NotSame(t, nested.Values[j].cacheSharedResult(), item.cacheSharedResult())
			requireFramedByCall(item)
		}
	}

	_, err = copyReadServedValue(source, nil)
	require.Error(t, err, "a call with no frame has nothing to frame the items by")
}

// A function called with many sets of inputs that read by another plan each is
// answered at the next commit for every one of them. The plans a call tries are
// those of its own inputs, so a ninth set of inputs displaces no other's plan,
// and each call checks the one plan it has.
func TestACallIsAnsweredByThePlanOfItsOwnInputsWhateverOtherInputsHave(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	files := map[string]int{}
	for i := range 9 {
		files[fmt.Sprint("k", i)] = i + 1
	}
	w.set(1, files)
	w.set(2, files)

	for i := range 9 {
		w.evidence = NewCacheDecision()
		w.value(1, "readsTag", fmt.Sprint("k", i))
		require.Zero(t, w.evidence.ReadPlansEvicted, "tag %d", i)
	}
	require.EqualValues(t, 9, w.fns.Load())

	for i := range 9 {
		w.evidence = NewCacheDecision()
		_, res := w.value(2, "readsTag", fmt.Sprint("k", i))
		require.True(t, res.HitCache(), "the call of tag %d is answered by its record", i)
		require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
		require.Equal(t, 1, w.evidence.ReadPlansChecked, "the one plan of tag %d", i)
		require.Zero(t, w.evidence.ReadPlansEvicted)
	}
	require.EqualValues(t, 9, w.fns.Load(), "none ran at the second commit")
}

// A function that reads otherwise at each commit has a plan for each, and keeps
// the eight used last for the same inputs. The call whose record is one too many
// says that it evicted a plan, and the commit that read as the evicted plan's
// did is not answered.
func TestACallThatMadeOneRecordTooManyReportsThePlanItEvicted(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for i := 1; i <= 9; i++ {
		w.set(i, map[string]int{"mode": i, fmt.Sprint("f", i): i * 10})
	}
	w.set(12, map[string]int{"mode": 1, "f1": 10})
	w.set(13, map[string]int{"mode": 5, "f5": 50})

	var evicted []int
	for i := 1; i <= 9; i++ {
		w.evidence = NewCacheDecision()
		w.value(i, "readsMode", "t")
		evicted = append(evicted, w.evidence.ReadPlansEvicted)
	}
	require.Equal(t, []int{0, 0, 0, 0, 0, 0, 0, 0, 1}, evicted, "the ninth plan evicted the first")
	require.EqualValues(t, 9, w.fns.Load())

	w.evidence = NewCacheDecision()
	_, res := w.value(13, "readsMode", "t")
	require.True(t, res.HitCache(), "the plan of mode 5 is held")
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Zero(t, w.evidence.ReadPlansEvicted, "the call's own record is the one held, whose plan answered it")
	require.EqualValues(t, 9, w.fns.Load())

	w.evidence = NewCacheDecision()
	_, res = w.value(12, "readsMode", "t")
	require.False(t, res.HitCache(), "the plan of mode 1 was evicted with its record")
	require.EqualValues(t, 10, w.fns.Load())
	require.Equal(t, 1, w.evidence.ReadPlansEvicted, "and its record evicted the plan used longest ago")
}

// A function that read the same at another commit is not run there: its call
// is answered by what it returned at the commit it read the same at. The reads
// it made are made again, at the commit of the call, because that is how it is
// known they are the same.
func TestACallAtAnotherCommitIsAnsweredByTheRecordOfTheOneItReadTheSameAt(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})

	atA, resA := w.value(1, "fn", "t")
	require.Equal(t, 1005, atA)
	require.EqualValues(t, 1, w.fns.Load())
	require.EqualValues(t, 1, w.reads.Load())
	require.False(t, resA.HitCache())

	atB, resB := w.value(2, "fn", "t")
	require.Equal(t, atA, atB, "the value the function returned at the other commit")
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run at the second commit")
	require.EqualValues(t, 2, w.reads.Load(), "the plan's read was made at the second commit")
	require.True(t, resB.HitCache(), "the call was answered, not run")
	require.NotEqual(t, resultID(resA), resultID(resB), "a value is the call's own copy")

	// and the same call again is a hit like any other
	again, resAgain := w.value(2, "fn", "t")
	require.Equal(t, atA, again)
	require.True(t, resAgain.HitCache())
	require.EqualValues(t, 2, w.reads.Load())
	require.EqualValues(t, 1, w.fns.Load())
}

// A commit where a file the function read differs is a commit the function
// runs at, and what it returns there is what a later commit that reads the
// same is answered by.
func TestACallAtACommitThatReadsOtherwiseRunsAndItsRecordAnswersLaterCommits(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 6})
	w.set(3, map[string]int{"a": 6})
	w.set(4, map[string]int{"a": 5})

	first, _ := w.value(1, "fn", "t")
	second, res := w.value(2, "fn", "t")
	require.Equal(t, 1005, first)
	require.Equal(t, 2006, second, "the function ran again")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	third, res := w.value(3, "fn", "t")
	require.Equal(t, 2006, third, "the second commit's record answers the third")
	require.True(t, res.HitCache())
	fourth, res := w.value(4, "fn", "t")
	require.Equal(t, 1005, fourth, "and the first commit's answers the fourth")
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// An input of the call that carries nothing of the commit is part of what the
// record answers: a call given another one is another call.
func TestACallGivenAnotherInputIsNotAnsweredByTheRecordOfTheFirst(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	w.value(1, "fn", "one")
	other, res := w.value(2, "fn", "two")
	require.Equal(t, 2005, other, "the function ran for the other tag")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	same, res := w.value(2, "fn", "one")
	require.Equal(t, 1005, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A function that reads through a handle is checked through it: the handle is
// derived at the new commit, and the read through it is compared.
func TestACallThatReadThroughAHandleIsAnsweredWhenTheReadThroughItIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"x": 7})
	w.set(2, map[string]int{"x": 7})
	w.set(3, map[string]int{"x": 8})

	first, _ := w.value(1, "viaSub", "t")
	require.Equal(t, 1007, first)
	require.EqualValues(t, 1, w.subs.Load())

	second, res := w.value(2, "viaSub", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.subs.Load(), "the handle was derived at the second commit, as the function derived it")

	third, res := w.value(3, "viaSub", "t")
	require.Equal(t, 2008, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A function that returns an object is answered with that object, as it is.
func TestACallThatReturnsAnObjectIsAnsweredWithTheObject(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 9})

	first, err := w.call(1, "build", "t")
	require.NoError(t, err)
	second, err := w.call(2, "build", "t")
	require.NoError(t, err)
	require.Equal(t, resultID(first), resultID(second), "the object is the one the function returned")
	require.EqualValues(t, 1, w.builds.Load())
	require.Equal(t, 1005, first.Unwrap().(*cacheTestObject).Value)

	third, err := w.call(3, "build", "t")
	require.NoError(t, err)
	require.NotEqual(t, resultID(first), resultID(third))
	require.EqualValues(t, 2, w.builds.Load())
}

// A function that calls another is answered by the record of the first only if
// what the second returns is the same, and the second is asked for from the
// cache alone: when it is not answered, nothing of it runs, and the first
// function runs as it would have.
func TestACallThatCallsAFunctionIsAnsweredWhenThatFunctionIsToo(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"p": 1, "c": 3})
	w.set(2, map[string]int{"p": 1, "c": 3})
	w.set(3, map[string]int{"p": 1, "c": 4})

	first, _ := w.value(1, "parent", "t")
	require.Equal(t, 1*1000000+1*10000+1003, first)
	require.EqualValues(t, 1, w.parents.Load())
	require.EqualValues(t, 1, w.children.Load())

	second, res := w.value(2, "parent", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.parents.Load(), "the parent did not run")
	require.EqualValues(t, 1, w.children.Load(), "nor did the child, which the parent's plan asked for from the cache alone")

	third, res := w.value(3, "parent", "t")
	require.Equal(t, 2*1000000+1*10000+2004, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.parents.Load())
	require.EqualValues(t, 2, w.children.Load(), "the child ran once, for the parent that ran: the check of the plan ran none")
}

// The callers of one call share one check: what a call is answered by is
// worked out once, and none of them runs the function.
func TestCallersOfOneCallShareOneAnswer(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	first, _ := w.value(1, "fn", "t")
	w.commit(2)

	const callers = 8
	var wg sync.WaitGroup
	results := make([]AnyResult, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = w.call(2, "fn", "t")
		}()
	}
	wg.Wait()
	for i := range callers {
		require.NoError(t, errs[i])
		require.Equal(t, first, int(results[i].Unwrap().(Int)))
		require.Equal(t, resultID(results[0]), resultID(results[i]), "one result for them all")
	}
	require.EqualValues(t, 1, w.fns.Load())
}

// A call that is answered is as old as the call that answered it: a call
// answered by a record that expires at a time does not outlive it.
func TestACallAnsweredByARecordExpiresWithIt(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	_, first := w.value(1, "timed", "t")
	_, second := w.value(2, "timed", "t")
	require.True(t, second.HitCache())

	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	expiry := first.cacheSharedResult().expiresAtUnix
	require.NotZero(t, expiry)
	require.Equal(t, expiry, second.cacheSharedResult().expiresAtUnix)
}

// addFunctions installs functions of a module on the commits of the world. Each reads
// what run reads, and returns its value with the number of times that a function of the
// world ran. One that no other function calls reports into the world's evidence.
func (w *serveWorld) addFunctions(functions map[string]func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error)) {
	type tagged struct{ Tag string }
	fields := make(Fields[*cacheTestObject], 0, len(functions))
	for name, run := range functions {
		field := NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			runs := int(w.fns.Add(1))
			v, err := run(ctx, self)
			return NewInt(runs*1000 + v), err
		}, func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			if runFactsFrom(ctx) == nil {
				req.CacheEvidence, req.CacheReported = w.evidence, w.evidence != nil
			}
			return nil
		})
		field.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString(name)}
		fields = append(fields, field)
	}
	fields.Install(w.srv)
}

// selectInt is the value of a field of the object, called with the tag t if tagged.
func (w *serveWorld) selectInt(ctx context.Context, obj AnyObjectResult, field string) (int, error) {
	res, err := obj.Select(ctx, w.srv, Selector{Field: field, Args: []NamedInput{{Name: "tag", Value: NewString("t")}}})
	if err != nil {
		return 0, err
	}
	return int(res.Unwrap().(Int)), nil
}

// A call that a record answers stands no longer than what the plan's steps returned as
// they were made for it. They can stand for less time there than where the record was
// made, though they returned the same.
func TestACallAnsweredByARecordExpiresWithTheStepsMadeForIt(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.addFunctions(map[string]func(context.Context, ObjectResult[*cacheTestObject]) (int, error){
		"overGoodFor": func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			return w.selectInt(ctx, self, "goodFor")
		},
	})
	goodFor := NodeFunc("goodFor", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{ Tag string }) (Int, error) {
		seconds, err := w.readInt(ctx, self, "seconds")
		ExpireBy(ctx, time.Now().Unix()+int64(seconds))
		return NewInt(7), err
	})
	goodFor.Spec.ReadMetadata.PlanHook = &serveHook{w: w, base: digest.FromString("goodFor")}
	Fields[*cacheTestObject]{goodFor}.Install(w.srv)
	w.set(1, map[string]int{"seconds": 3600})
	w.set(2, map[string]int{"seconds": 60})

	first, _ := w.value(1, "overGoodFor", "t")
	w.value(2, "goodFor", "t")
	second, res := w.value(2, "overGoodFor", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	left := res.cacheSharedResult().expiresAtUnix - time.Now().Unix()
	require.True(t, left > 0 && left <= 60, "%d seconds left", left)
}

// A function that calls another has no record if that one read what no later call can
// compare, though a plan could make the call again: the call answers no other session,
// and would be answered by nothing that was compared.
func TestACallThatReadWhatNothingComparesIsNoStep(t *testing.T) {
	t.Parallel()
	for name, mark := range map[string]func(context.Context){"unverifiable": MarkUnverifiableRead, "live": MarkLiveRead} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"a": 5})
			w.set(2, map[string]int{"a": 5})
			w.addFunctions(map[string]func(context.Context, ObjectResult[*cacheTestObject]) (int, error){
				"unsure": func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
					mark(ctx)
					return w.readInt(ctx, self, "a")
				},
				"overUnsure": func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
					n, err := w.selectInt(ctx, self, "unsure")
					return n % 1000, err
				},
			})
			w.evidence = NewCacheDecision()
			w.value(1, "overUnsure", "t")
			require.Equal(t, ReadUnrecordedWorldRead, w.evidence.ReadUnrecorded)
			require.Empty(t, w.c.reads.terms)
			_, res := w.value(2, "overUnsure", "t")
			require.False(t, res.HitCache())
		})
	}
}

// The record of a call is its entry's own when the call made the entry's value, whether
// or not the call's key finds the entry: it is sent with the entry.
func TestTheRecordOfACallIsOfTheEntryItMade(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	for field, want := range map[string]int{
		"fn":              1,
		"viaWorkspace":    1, // read its session's workspace, so its key finds nothing
		"declinesForeign": 0, // returns an entry that another call made
	} {
		res, err := w.call(1, field, "t")
		require.NoError(t, err)
		w.c.egraphMu.RLock()
		reads := len(w.c.captureOwnReadsLocked(res.cacheSharedResult().id, time.Now().Unix()))
		w.c.egraphMu.RUnlock()
		require.Equal(t, want, reads, field)
	}
}

// The target of a record is claimed only while the record is there: the entry can have
// another value by then, which the calls that read as the record says never returned.
func TestTheTargetOfARecordThatIsGoneIsNotClaimed(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	res, err := w.call(1, "build", "t")
	require.NoError(t, err)
	target := res.cacheSharedResult()

	w.c.egraphMu.Lock()
	defer w.c.egraphMu.Unlock()
	require.Len(t, w.c.reads.terms, 1)
	for _, term := range w.c.reads.terms {
		claim, now := readClaim{term: term.id, target: term.targetID}, time.Now().Unix()
		term.expiresAtUnix = now + 60
		claimed, expiresAt := w.c.claimableLocked(claim, now)
		require.Same(t, target, claimed)
		require.Equal(t, now+60, expiresAt, "as the record stands now")
		claimed, _ = w.c.claimableLocked(claim, now+60)
		require.Nil(t, claimed)
		w.c.removeReadTermsOfResultLocked(target.id)
		claimed, _ = w.c.claimableLocked(claim, now)
		require.Nil(t, claimed)
	}
}

// A call asked to be answered from the cache alone is answered by what the
// cache holds, or fails with a miss, and nothing runs for it: a call of a
// field that is not cached never is.
func TestACallAskedForFromTheCacheAloneRunsNothing(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	commit := w.commit(1)
	read := func(field string, noExec bool) (AnyResult, error) {
		return commit.Select(w.ctx, w.srv, Selector{
			Field:            field,
			Args:             []NamedInput{{Name: "path", Value: NewString("a")}},
			ReadVerifyNoExec: noExec,
		})
	}

	_, err := read("read", true)
	require.ErrorIs(t, err, ErrReadVerifyMiss)
	require.EqualValues(t, 0, w.reads.Load())

	res, err := read("read", false)
	require.NoError(t, err)
	require.EqualValues(t, 5, res.Unwrap())
	require.EqualValues(t, 1, w.reads.Load())

	res, err = read("read", true)
	require.NoError(t, err, "the call is cached now")
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.reads.Load())

	_, err = read("volatile", true)
	require.ErrorIs(t, err, ErrReadVerifyMiss, "a call that is never cached has nothing to answer from")
	require.EqualValues(t, 1, w.reads.Load())
	_, err = read("volatile", false)
	require.NoError(t, err)
	require.EqualValues(t, 2, w.reads.Load())
}

// A call of a module function that is asked to be answered from the cache alone
// and is not answered ran nothing, so what the cache decided for it is none, and
// not that it executed. One that a record answers is a hit by that record.
func TestAModuleFunctionAskedForFromTheCacheAloneThatIsNotAnsweredIsNotExecuted(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	ask := func(commit int) (AnyResult, error) {
		return w.commit(commit).Select(w.ctx, w.srv, Selector{
			Field:            "fnEvidence",
			Args:             []NamedInput{{Name: "tag", Value: NewString("t")}},
			ReadVerifyNoExec: true,
		})
	}

	w.evidence = NewCacheDecision()
	_, err := ask(1)
	require.ErrorIs(t, err, ErrReadVerifyMiss, "nothing answers it")
	require.EqualValues(t, 0, w.fns.Load())
	require.Empty(t, w.evidence.Outcome, "nothing ran, so the cache did not decide to execute")

	w.value(1, "fnEvidence", "t")
	require.EqualValues(t, 1, w.fns.Load())

	w.evidence = NewCacheDecision()
	res, err := ask(2)
	require.NoError(t, err, "the record of the call at the other commit answers it")
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.Equal(t, CacheOutcomeHit, w.evidence.Outcome)
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
}

// A call whose field names its result by the files it reads is found by that
// name from a call on another commit, and runs only when no call read the same.
// A caller that asks to be answered by the name alone gets a miss, not a run,
// when nothing has it; a call whose field gives no name is not asked for it.
func TestACallThatNamesItsFilesIsFoundByThemFromAnotherCommit(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5, "b": 1})
	w.set(2, map[string]int{"a": 5, "b": 2})
	w.set(3, map[string]int{"a": 6})
	ask := func(commit int, path string, byManifest bool) (AnyResult, error) {
		return w.commit(commit).Select(w.ctx, w.srv, Selector{
			Field:              "manifested",
			Args:               []NamedInput{{Name: "path", Value: NewString(path)}},
			ReadVerifyManifest: byManifest,
		})
	}

	_, err := ask(1, "a", true)
	require.ErrorIs(t, err, ErrReadVerifyMiss, "no call has read the file")
	require.EqualValues(t, 0, w.manifests.Load())

	w.evidence = NewCacheDecision()
	res, err := ask(1, "a", false)
	require.NoError(t, err)
	require.EqualValues(t, 5, res.Unwrap())
	require.EqualValues(t, 1, w.manifests.Load())
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)

	w.evidence = NewCacheDecision()
	res, err = ask(2, "a", true)
	require.NoError(t, err, "the commit has the file the first read")
	require.EqualValues(t, 5, res.Unwrap())
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.manifests.Load(), "nothing ran")
	require.Equal(t, CacheOutcomeHit, w.evidence.Outcome)
	require.Equal(t, CacheHitRouteDigest, w.evidence.HitRoute)

	_, err = ask(3, "a", true)
	require.ErrorIs(t, err, ErrReadVerifyMiss, "the commit's file is one no call has read")
	require.EqualValues(t, 1, w.manifests.Load())

	_, err = ask(2, "b", true)
	require.ErrorIs(t, err, ErrReadVerifyMiss, "another file of the commit has no read either")

	res, err = ask(2, "b", false)
	require.NoError(t, err)
	require.EqualValues(t, 2, res.Unwrap())
	require.EqualValues(t, 2, w.manifests.Load())

	_, err = ask(3, "none", true)
	require.NoError(t, err, "a file the commit lacks has no name to be looked for by, so the call runs")
	require.EqualValues(t, 3, w.manifests.Load())

	// a call whose field gives no name is no call to be asked for by it
	w.set(4, map[string]int{"a": 7})
	read, err := w.commit(4).Select(w.ctx, w.srv, Selector{
		Field:              "read",
		Args:               []NamedInput{{Name: "path", Value: NewString("a")}},
		ReadVerifyManifest: true,
	})
	require.NoError(t, err)
	require.EqualValues(t, 7, read.Unwrap())
	require.EqualValues(t, 1, w.reads.Load())
}

// A plan whose step reads a file by a name the cache knows is made again
// without running the read, and a plan whose step finds none is dropped without
// running it: the function runs, and the one read that runs is its own.
func TestAPlanStepThatNamesItsFilesIsMadeAgainFromTheCacheAlone(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	w.set(3, map[string]int{"a": 6})

	atA, _ := w.value(1, "fnManifest", "t")
	require.Equal(t, 1005, atA)
	require.EqualValues(t, 1, w.fns.Load())
	require.EqualValues(t, 1, w.manifests.Load())

	atB, resB := w.value(2, "fnManifest", "t")
	require.Equal(t, atA, atB, "the function's record answers it")
	require.True(t, resB.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.EqualValues(t, 1, w.manifests.Load(), "the plan's read found its files by their name, and ran nothing")

	atC, resC := w.value(3, "fnManifest", "t")
	require.Equal(t, 2006, atC, "the function ran at the commit whose file differs")
	require.False(t, resC.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.EqualValues(t, 2, w.manifests.Load(), "only the function's own read ran")
	// The function's read is the same call as the step's, so it would find what
	// a step that ran had read: the count that tells the two apart is the
	// reads that the plan made.
	require.Zero(t, w.replayed.Load(), "the plan's read found no files by their name, and was not run")
}

// The steps of a plan that take what the commit changes are made as the
// function made them. What a step takes from a read already compared is not.
func TestAStepTakesTheCommitFromASlotOrAStepThatHasNotBeenCompared(t *testing.T) {
	t.Parallel()
	step := func(recv ReadStepRef, args ...ReadStepRef) ReadStep {
		out := ReadStep{Kind: ReadStepCall, Receiver: recv, Field: "f"}
		for _, arg := range args {
			out.Args = append(out.Args, ReadStepArg{Name: "a", Value: arg})
		}
		return out
	}
	slot := ReadStepRef{Kind: ReadRefSlot}
	prior := func(i uint16) ReadStepRef { return ReadStepRef{Kind: ReadRefStep, Index: i} }
	tainted := []bool{true, false}

	require.True(t, step(slot).takesTainted(tainted))
	require.True(t, step(prior(0)).takesTainted(tainted))
	require.False(t, step(prior(1)).takesTainted(tainted), "a step the plan compared is matched")
	require.True(t, step(prior(1), prior(0)).takesTainted(tainted), "one tainted argument is enough")
	require.False(t, step(ReadStepRef{Kind: ReadRefRoot}, ReadStepRef{Kind: ReadRefInput}).takesTainted(tainted))
	require.False(t, step(ReadStepRef{Kind: ReadRefRoot}, prior(9)).takesTainted(tainted), "no step to take it from")
}

// A step that takes only what the plan has compared, and the inputs of the call,
// is a call that was already made for the other commit: it is asked for from
// the cache alone, and so is the module function that takes its result. What
// the commit changes is made again.
func TestAValueDerivedFromAReadIsTakenFromTheCacheWhenTheReadIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"src": 4})
	w.set(2, map[string]int{"src": 4})
	w.set(3, map[string]int{"src": 5})

	first, _ := w.value(1, "useDir", "t")
	require.Equal(t, 1*1000000+1000+8, first)
	require.EqualValues(t, 1, w.dirs.Load())
	require.EqualValues(t, 1, w.derives.Load())

	second, res := w.value(2, "useDir", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.dirs.Load(), "the read of the directory was made at the second commit")
	require.EqualValues(t, 1, w.derives.Load(), "the value made from it was not: the cache had it")
	require.EqualValues(t, 1, w.children.Load())

	third, res := w.value(3, "useDir", "t")
	require.Equal(t, 2*1000000+2000+10, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.EqualValues(t, 2, w.derives.Load(), "the function made it, for the directory that is another")
	require.EqualValues(t, 2, w.children.Load(), "and its call of the other function ran: its receiver is another")
}

// A call answered by a record reports it: the lookup found it, by what the
// function read, and it is a hit.
func TestACallAnsweredByARecordSaysSo(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})

	for _, tc := range []struct {
		commit        int
		hit           bool
		plans, checks int
	}{{1, false, 0, 0}, {2, true, 1, 1}, {3, false, 1, 1}} {
		w.evidence = NewCacheDecision()
		_, res := w.value(tc.commit, "fnEvidence", "t")
		require.Equal(t, tc.hit, res.HitCache(), "commit %d", tc.commit)
		require.Equal(t, tc.plans, w.evidence.ReadPlansChecked, "the plans made again for commit %d", tc.commit)
		require.Equal(t, tc.checks, w.evidence.ReadStepsChecked, "the steps they made for commit %d", tc.commit)
		if tc.hit {
			require.Equal(t, CacheOutcomeHit, w.evidence.Outcome)
			require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
		} else {
			require.NotEqual(t, CacheOutcomeHit, w.evidence.Outcome, "commit %d", tc.commit)
			require.Empty(t, w.evidence.HitRoute, "commit %d", tc.commit)
		}
	}
}

// A plan holds a recipe for each result it names that is no place of the plan,
// and a replay does not make it: a recipe is the result of the cache that has
// it, or none, and nothing runs for a recipe that is not held, unless its field says
// that a plan may call it (Repeatable).
func TestAReplayTakesALiteralOnlyFromWhatTheCacheHolds(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	held := h.published("held", 3)
	entries := func() int {
		h.c.egraphMu.RLock()
		defer h.c.egraphMu.RUnlock()
		return len(h.c.resultsByID)
	}
	before := entries()
	replay := &planReplay{c: h.c, sessionID: "test-session", call: &ReadPlanCall{
		Server: func(context.Context) (*Server, error) { return h.srv, nil },
	}}

	res, err := replay.literalResult(h.ctx, &ResultCallRef{Call: cacheTestIntCall("held")})
	require.NoError(t, err)
	require.Equal(t, resultID(held), resultID(res))

	_, err = replay.literalResult(h.ctx, &ResultCallRef{Call: cacheTestIntCall("absent")})
	require.Error(t, err)
	_, err = replay.literalResult(h.ctx, nil)
	require.Error(t, err)
	require.Equal(t, before, entries(), "nothing was made")

	lit, err := replay.literal(h.ctx, &ResultCallLiteral{
		Kind:      ResultCallLiteralKindList,
		ListItems: []*ResultCallLiteral{{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: cacheTestIntCall("held")}}},
	})
	require.NoError(t, err)
	require.Equal(t, uint64(resultID(held)), lit.ListItems[0].ResultRef.ResultID, "a recipe inside a list is the result as well")
	_, err = replay.literal(h.ctx, &ResultCallLiteral{
		Kind:      ResultCallLiteralKindList,
		ListItems: []*ResultCallLiteral{{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: cacheTestIntCall("absent")}}},
	})
	require.Error(t, err, "and one the cache does not hold fails the literal")
}

// A call answered by a record is a hit on an entry that came from where its
// target did: from another engine, when the target is an entry a merge
// installed.
func TestACallAnsweredByARecordSaysWhereItsTargetCameFrom(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 5})

	w.evidence = NewCacheDecision()
	w.value(1, "fnEvidence", "t")
	require.False(t, w.evidence.HitRemote)

	w.evidence = NewCacheDecision()
	_, second := w.value(2, "fnEvidence", "t")
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.False(t, w.evidence.HitRemote, "the target was made here")

	// a target a merge installed: the call that was answered last is the
	// record the next call finds first
	w.c.egraphMu.Lock()
	second.cacheSharedResult().imported = true
	w.c.egraphMu.Unlock()
	w.set(4, map[string]int{"a": 5})
	w.evidence = NewCacheDecision()
	_, third := w.value(4, "fnEvidence", "t")
	require.True(t, third.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.True(t, w.evidence.HitRemote, "the target was installed by a merge")
}

// A null is a value like any other: a call that returned none is answered with
// none, and one that returned a value with a copy of it. A Void is one of
// these, a null.
func TestACallThatReturnedNullIsAnsweredWithNull(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 0})
	w.set(2, map[string]int{"a": 0})
	w.set(3, map[string]int{"a": 7})
	w.set(4, map[string]int{"a": 7})

	// a null is a result that holds nothing
	isNull := func(res AnyResult) bool { return res == nil || res.Unwrap() == nil }

	first, err := w.call(1, "maybe", "t")
	require.NoError(t, err)
	require.True(t, isNull(first))
	require.EqualValues(t, 1, w.fns.Load())

	second, err := w.call(2, "maybe", "t")
	require.NoError(t, err)
	require.True(t, isNull(second), "the null the function returned")
	require.True(t, second.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")

	third, err := w.call(3, "maybe", "t")
	require.NoError(t, err)
	require.Equal(t, Int(2007), third.Unwrap())
	require.False(t, third.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	fourth, err := w.call(4, "maybe", "t")
	require.NoError(t, err)
	require.Equal(t, Int(2007), fourth.Unwrap(), "the value the function returned")
	require.True(t, fourth.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A function that returned a list of objects is answered with that list, as it
// is: it is made of results that stand for more than a copy of it would.
func TestACallThatReturnedAListOfObjectsIsAnsweredWithTheList(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"k1": 1, "k2": 2})
	w.set(2, map[string]int{"k1": 1, "k2": 2})
	w.set(3, map[string]int{"k1": 1, "k2": 9})

	first, err := w.call(1, "kids", "t")
	require.NoError(t, err)
	require.EqualValues(t, 1, w.fns.Load())

	second, err := w.call(2, "kids", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.Equal(t, resultID(first), resultID(second), "the list the function returned")

	third, err := w.call(3, "kids", "t")
	require.NoError(t, err)
	require.False(t, third.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.NotEqual(t, resultID(first), resultID(third))
}

// A hook is given the result a reference names for its own session, as the
// call's lookup gives a result: one that requires session resources the
// session has not bound is refused, and the plan the hook would have made is
// not made, rather than the call being planned with it.
func TestAHookIsNotGivenAResultThatRequiresResourcesItsSessionHasNotBound(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	require.NoError(t, w.c.BindSessionResource(w.ctx, "test-session", "dagql-test-client", w.handle, "bound"))
	// the result of a function that used the session's resource
	held, err := w.call(1, "needs", "t")
	require.NoError(t, err)
	ref, err := resultCallRefFromResult(w.ctx, held)
	require.NoError(t, err)

	got, err := ResultOfRef(w.session("holding", true), w.srv, ref)
	require.NoError(t, err)
	require.Equal(t, resultID(held), resultID(got), "a session that holds the resource is given the result")

	_, err = ResultOfRef(w.session("without", false), w.srv, ref)
	require.ErrorContains(t, err, "has not bound the session resources")
}

// A call answered with a copy is as bound as the call that made its target
// was: to the session resources that call required, so a session without them
// is not served the copy, and to its decision not to persist its result.
func TestACallAnsweredByARecordKeepsWhatItsTargetWasBoundTo(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 5})

	session := w.session
	require.NoError(t, w.c.BindSessionResource(w.ctx, "test-session", "dagql-test-client", w.handle, "bound"))

	value := func(ctx context.Context, commit int, field string) (int, AnyResult) {
		t.Helper()
		res, err := w.callWith(ctx, commit, field, "t")
		require.NoError(t, err)
		return int(res.Unwrap().(Int)), res
	}

	first, _ := value(w.ctx, 1, "needs")
	require.Equal(t, 1005, first)

	// a session holding the resource is answered
	holding := session("holding", true)
	second, copied := value(holding, 2, "needs")
	require.Equal(t, first, second)
	require.True(t, copied.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	w.c.egraphMu.RLock()
	required := copied.cacheSharedResult().requiredSessionResources
	w.c.egraphMu.RUnlock()
	require.True(t, cacheTestSessionResourceSetContains(required, w.handle), "the copy requires what its target does")
	assertCacheRequiredSessionResourcesExact(t, w.c)

	// a session without it is answered by neither the target nor the copy
	without := session("without", false)
	third, res := value(without, 2, "needs")
	require.Equal(t, 2005, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	assertCacheRequiredSessionResourcesExact(t, w.c)

	// the decision not to persist is the target's, and is kept by the copy
	_, declined := value(w.ctx, 1, "declines")
	_, declinedCopy := value(w.ctx, 2, "declines")
	require.True(t, declinedCopy.HitCache())
	_, kept := value(w.ctx, 1, "fn")
	_, keptCopy := value(w.ctx, 2, "fn")
	require.True(t, keptCopy.HitCache())
	w.c.egraphMu.RLock()
	defer w.c.egraphMu.RUnlock()
	require.True(t, declined.cacheSharedResult().persistDeclined)
	require.True(t, declinedCopy.cacheSharedResult().persistDeclined, "the copy is not persisted either")
	require.False(t, kept.cacheSharedResult().persistDeclined)
	require.False(t, keptCopy.cacheSharedResult().persistDeclined, "and one that was persisted is")
}

// A call whose result expires as it is made is not answered by its record at
// another commit, whether it returns a value of its own or the entry of another
// call: a record's target is found by the lookup that passes an expired entry
// by, as an ordinary call's is, so the record needs no rule of its own for it.
// A call that declines reuse of its result expires nothing, and has a rule of
// its own (TestACallThatDeclinedReuseIsNotAnsweredByARecordAtAnotherCommit).
func TestACallWhoseResultExpiresAsItIsMadeIsNotAnsweredByARecordAtAnotherCommit(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"prompted", "promptedForeign"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"a": 5})
			w.set(2, map[string]int{"a": 5})

			w.evidence = NewCacheDecision()
			_, err := w.call(1, field, "t")
			require.NoError(t, err)
			require.EqualValues(t, 1, w.fns.Load())
			require.Empty(t, w.evidence.ReadUnrecorded, "the function has a record (the call that ended it: %q)", w.evidence.ReadUnrecordedCall)

			// the function reads the same at the second commit: its record is
			// checked, its target is passed by, and it runs again
			second, err := w.call(2, field, "t")
			require.NoError(t, err)
			require.False(t, second.HitCache(), "the call was run, not answered")
			require.EqualValues(t, 2, w.fns.Load())
			require.Equal(t, 1, w.evidence.ReadPlansChecked, "the record was checked")

			// and the same call at the first commit again is no hit either
			third, err := w.call(1, field, "t")
			require.NoError(t, err)
			require.False(t, third.HitCache())
			require.EqualValues(t, 3, w.fns.Load())
		})
	}
}

// A call that declines reuse of its result, as one that asked its user a
// question does, leaves no record of what its function read, whether it returns
// a value of its own or the entry of another call: its result is live, and a
// record that named it as its target would answer a call at another commit with
// what the user answered the first.
func TestACallThatDeclinedReuseIsNotAnsweredByARecordAtAnotherCommit(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"declinesReuse", "declinesReuseForeign"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"a": 5})
			w.set(2, map[string]int{"a": 5})

			w.evidence = NewCacheDecision()
			_, err := w.call(1, field, "t")
			require.NoError(t, err)
			require.EqualValues(t, 1, w.fns.Load())
			unrecorded, unrecordedCall, reads := w.evidence.ReadUnrecorded, w.evidence.ReadUnrecordedCall, w.evidence.CallReads

			// the function reads the same at the second commit: there is no record
			// to check, and it runs again
			second, err := w.call(2, field, "t")
			require.NoError(t, err)
			require.False(t, second.HitCache(), "the call was run, not answered")
			require.EqualValues(t, 2, w.fns.Load())
			require.Zero(t, w.evidence.ReadPlansChecked, "there was no record to check")

			// and the same call at the first commit again is no hit either
			third, err := w.call(1, field, "t")
			require.NoError(t, err)
			require.False(t, third.HitCache())
			require.EqualValues(t, 3, w.fns.Load())

			// the first call said why it left no record, and reported none
			require.Equal(t, ReadUnrecordedReuseDeclined, unrecorded)
			require.Empty(t, unrecordedCall, "its own result ended it")
			require.Empty(t, reads)
		})
	}
}

// A function that made a call that declined reuse of its result keeps no
// record, whatever the call is: a function of a module, a call that takes
// nothing of the commit, or a call that a resolver keyed to its session made. A
// record answers a call at another commit with the value the function
// returned, which can come from a result that no call may be answered with:
// the call at the second commit is run, and answered anew.
func TestAFunctionThatMadeACallThatDeclinedReuseLeavesNoRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, field string
		// unrecorded is why the function has no record, and call the call that
		// ended it.
		unrecorded, call string
	}{
		{"a function of a module", "overDeclinedReuse", ReadUnrecordedReuseDeclined, "declinesReuseChild"},
		{"a call that takes nothing of the commit", "overAsksPlain", ReadUnrecordedReuseDeclined, "asksPlain"},
		{"a call that a resolver keyed to its session made", "overViaSession", ReadUnrecordedUncheckableRead, "viaSession"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			w.set(1, map[string]int{"a": 5})
			w.set(2, map[string]int{"a": 5})

			w.evidence = NewCacheDecision()
			first, _ := w.value(1, tc.field, "t")
			require.EqualValues(t, 1, w.parents.Load())
			unrecorded, unrecordedCall := w.evidence.ReadUnrecorded, w.evidence.ReadUnrecordedCall

			// the function reads the same at the second commit, and there is no
			// record to check
			second, res := w.value(2, tc.field, "t")
			require.False(t, res.HitCache(), "the call was run, not answered")
			require.EqualValues(t, 2, w.parents.Load())
			require.NotEqual(t, first, second, "and answered anew")
			require.Zero(t, w.evidence.ReadPlansChecked, "there was no record to check")

			require.Equal(t, tc.unrecorded, unrecorded, "the function has no record")
			require.Contains(t, unrecordedCall, tc.call, "the call that ended it")
		})
	}
}

// A call that declines to persist the entry of another call, and expires
// nothing, is answered by its record at another commit where the read is the
// same, as a recipe lookup would answer it: core's rule for a held result that
// carries a secret is that it requires the session resource, which a record's
// target is checked against as an ordinary hit is (see
// TestACallAnsweredByARecordKeepsWhatItsTargetWasBoundTo).
func TestACallThatDeclinedPersistenceOfAHeldResultIsAnsweredByARecordAtAnotherCommit(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	_, err := w.call(1, "declinesForeign", "t")
	require.NoError(t, err)
	require.EqualValues(t, 1, w.fns.Load())

	second, err := w.call(2, "declinesForeign", "t")
	require.NoError(t, err)
	require.True(t, second.HitCache(), "the call was answered by its record")
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run again")
}

// A target with a part that no source can supply is not an answer: the call
// runs, as it does for a lookup that passes the entry by.
func TestACallIsNotAnsweredByATargetWithAPartNoSourceHas(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	_, first := w.value(1, "fn", "t")
	w.c.egraphMu.Lock()
	first.cacheSharedResult().unavailableParts = map[string]struct{}{"part": {}}
	w.c.egraphMu.Unlock()

	_, second := w.value(2, "fn", "t")
	require.False(t, second.HitCache())
	require.EqualValues(t, 2, w.fns.Load(), "the function ran")
}

// The steps of a plan are made without the scopes of the call, which asked for
// none of what they do: what a step declines, borrows or limits is a fact of
// the step.
func TestTheStepsOfAPlanAreMadeWithoutTheScopesOfTheCall(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})

	var made, scoped atomic.Int32
	w.stepContext = func(ctx context.Context) {
		made.Add(1)
		b, _ := ctx.Value(borrowedResultsKey{}).(*borrowedResults)
		if runFactsFrom(ctx) != nil || b != nil || CurrentReadCollector(ctx) != nil {
			scoped.Add(1)
		}
	}
	w.value(1, "fn", "t")
	_, res := w.value(2, "fn", "t")
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, made.Load(), "the steps of the plan were given the context, which the first call, with no plan to make again, did not need")
	require.Zero(t, scoped.Load())
}

// A step that is a module function's call is one of the plan, asked for from
// the cache alone: it takes the commit from nothing but its inputs. A step
// whose call reads the commit from outside them (as its field notes when the
// call is built), as the plan did not, is not a read the plan compared: the
// plan is not made again, and the function runs.
func TestAPlanWhoseStepReadsTheCommitFromOutsideItsInputsIsNotAnAnswer(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"p": 1, "c": 3})
	w.set(2, map[string]int{"p": 1, "c": 3})
	w.set(3, map[string]int{"p": 1, "c": 3})

	w.value(1, "parent", "t")
	_, res := w.value(2, "parent", "t")
	require.True(t, res.HitCache(), "a module function's step is no stamp")
	require.EqualValues(t, 1, w.parents.Load())

	w.stamp.Store(true)
	_, res = w.value(3, "parent", "t")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.parents.Load(), "the function ran")
}

// What the hook of a module function does to plan its call is the cache's own
// work, and no read of a plan: a hook that notes the commit it reads, as it
// plans the call of a step, neither leaves the function that makes the call
// without a record (the plan is made at the first commit) nor makes a plan
// fail when it is made again (the second commit).
func TestAHookThatNotesTheCommitItReadsIsNoReadOfTheCallsAround(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"p": 1, "c": 3})
	w.set(2, map[string]int{"p": 1, "c": 3})
	w.planStamp.Store(true)

	first, _ := w.value(1, "parent", "t")
	second, res := w.value(2, "parent", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the plan was made again at the second commit")
	require.EqualValues(t, 1, w.parents.Load(), "the function did not run")
}

// What the dynamic inputs of a call read to plan it are the cache's own work,
// and no read of the function that makes the call: the function's plan does
// not hold them. Its plan is made again from what the function read, and the
// call is planned again at the other commit, by the same hook.
func TestWhatTheDynamicInputsOfACallReadAreNoStepOfTheFunctionAround(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"p": 1, "c": 3, "hook": 7})
	w.set(2, map[string]int{"p": 1, "c": 3, "hook": 8})
	w.planRead.Store(true)

	first, _ := w.value(1, "parent", "t")
	plan := w.onlyPlan(&readHook{base: digest.FromString("parent")})
	var fields []string
	for _, step := range plan.Steps {
		fields = append(fields, step.Field)
	}
	require.Equal(t, []string{"read", "child"}, fields, "the function's read of p, and its call of child")

	second, res := w.value(2, "parent", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "what the planning read is not what the function read")
}

// A function that reads through the handle to the commit it runs at is
// compared at another commit by the same steps: the handle is found there, by
// the plan's making the call again where the other commit is active.
func TestACallThatReadThroughTheHandleToItsCommitIsAnsweredWhenTheReadIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})

	first, _ := w.value(1, "viaCurrent", "t")
	require.Equal(t, 1005, first)
	require.EqualValues(t, 1, w.currents.Load())

	second, res := w.value(2, "viaCurrent", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.currents.Load(), "the handle was found for the second commit, where it is active")

	third, res := w.value(3, "viaCurrent", "t")
	require.Equal(t, 2006, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A handle to the commit that is keyed to its session, as the workspace a
// session was given is, is a step like any other: a call of the field that
// reads the same at another commit is answered, and the handle is made again at
// the commit it is called at, not taken from the first.
func TestACallThatReadThroughAHandleKeyedToItsSessionIsAnsweredWhenTheReadIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})

	first, _ := w.value(1, "viaWorkspace", "t")
	require.Equal(t, 1005, first)
	require.EqualValues(t, 1, w.workspaces.Load())

	second, res := w.value(2, "viaWorkspace", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.workspaces.Load(), "the handle was made for the second commit, where it is active")

	third, res := w.value(3, "viaWorkspace", "t")
	require.Equal(t, 2006, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A function that finds the commit by the handle keyed to its session more than
// once gets a result of its own for each call, all of one class: the plan has
// one step for the handle, which every call that takes one of them takes.
func TestACallThatMakesAHandleKeyedToItsSessionTwiceIsAnsweredWhenTheReadIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})

	first, _ := w.value(1, "viaWorkspaceTwice", "t")
	require.Equal(t, 1010, first)
	require.EqualValues(t, 2, w.workspaces.Load(), "the function made the handle twice")

	second, res := w.value(2, "viaWorkspaceTwice", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")

	third, res := w.value(3, "viaWorkspaceTwice", "t")
	require.Equal(t, 2012, third)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// handlesTogether is how many calls of the handle a function makes at once.
const handlesTogether = 8

// A function that finds the commit by the handle keyed to its session in
// several goroutines at once, as parallel tasks of a module do, has a record as
// one that finds it one call after another does: whichever call makes the
// step, the others are results of its class, and each takes the step. Each
// function call is made at the first commit and answered at the second. The
// first function reads on a cold cache, where the reads through the handles
// are made together (the gate holds them until all are in), and the others
// find the reads made, so the functions are many, as the calls of a module are.
func TestCallsOfAHandleKeyedToItsSessionMadeAtOnceAreAnsweredWhenTheReadsAreTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	gate := w.gate("read", handlesTogether)

	const functions = 40
	var unanswered []int
	for i := range functions {
		tag := fmt.Sprintf("t%d", i)
		w.evidence = NewCacheDecision()
		first, _ := w.value(1, "viaWorkspaceTogether", tag)
		ran := w.fns.Load()
		require.Equal(t, int(ran)*1000+5*handlesTogether, first, "the function ran, and every handle read the file")
		require.Empty(t, w.evidence.ReadUnrecorded, "function %d: its record is kept (the call that ended it: %q)", i, w.evidence.ReadUnrecordedCall)
		_, res := w.value(2, "viaWorkspaceTogether", tag)
		if !res.HitCache() || w.fns.Load() != ran {
			unanswered = append(unanswered, i)
		}
	}
	require.True(t, gate.met(), "the reads of the first function were made together")
	require.Empty(t, unanswered, "the function calls with no record: a read of the handle returned differently when the calls were made at once")
}

// A step that the calls of a function made twice together, and that returned
// two entries, is one step when the entries are of one class: the cache keeps
// an entry for each recipe, and a call made through each of two results of one
// class has a recipe of its own, so calls that run together on a cold cache
// each make one. The function keeps its record whichever kind of step it is,
// and a call at the other commit that reads the same is answered by it. Each
// field's gate holds its calls until both are in, so that the calls overlap in
// every run.
func TestAStepMadeTwiceTogetherThatReturnedTwoEntriesOfOneClassIsOneStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		field  string
		gates  map[string]int
		value  int
		fields []string
	}{
		{
			name:   "a read of a value",
			field:  "viaWorkspaceTogether",
			gates:  map[string]int{"read": handlesTogether},
			value:  1*1000 + 5*handlesTogether,
			fields: []string{"workspace", "read"},
		},
		{
			name:   "a read of an object, taken by the step that derives from it",
			field:  "viaDirsTogether",
			gates:  map[string]int{"dir": togetherPair},
			value:  1*1000 + 10*togetherPair,
			fields: []string{"workspace", "dir", "derive", "take"},
		},
		{
			name:   "a derivation, made from the objects two reads returned",
			field:  "deriveDirsTogether",
			gates:  map[string]int{"dir": togetherPair, "derive": togetherPair},
			value:  1*1000 + 10*togetherPair,
			fields: []string{"workspace", "dir", "derive", "take"},
		},
		{
			name:   "a handle that is not keyed to its session",
			field:  "viaSubsTogether",
			gates:  map[string]int{"sub": togetherPair},
			value:  1*1000 + 7*togetherPair,
			fields: []string{"workspace", "sub", "read"},
		},
		{
			name:   "a handle that the cache returns again after the calls that made it",
			field:  "viaSubsAgain",
			gates:  map[string]int{"sub": togetherPair},
			value:  1*1000 + 7*2*togetherPair,
			fields: []string{"workspace", "sub", "read"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			for _, commit := range []int{1, 2} {
				w.set(commit, map[string]int{"a": 5, "x": 7})
			}
			gates := map[string]*readGate{}
			for field, n := range tc.gates {
				gates[field] = w.gate(field, n)
			}

			w.evidence = NewCacheDecision()
			first, _ := w.value(1, tc.field, "t")
			require.Equal(t, tc.value, first)
			for field, gate := range gates {
				require.True(t, gate.met(), "the calls of %s were made together", field)
			}
			require.Empty(t, w.evidence.ReadUnrecorded, "the function keeps its record (the call that ended it: %q)", w.evidence.ReadUnrecordedCall)
			plan := w.onlyPlan(&readHook{base: digest.FromString(tc.field)})
			var fields []string
			for _, step := range plan.Steps {
				fields = append(fields, step.Field)
			}
			require.Equal(t, tc.fields, fields, "each step of the plan is one, however many calls made it")

			w.evidence = NewCacheDecision()
			second, res := w.value(2, tc.field, "t")
			require.Equal(t, first, second)
			require.True(t, res.HitCache(), "the call at the second commit is answered by the record")
			require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
			require.EqualValues(t, 1, w.fns.Load(), "the function did not run again")
		})
	}
}

// A value that a step read two ways in one function is two reads, however its
// entries are held: the calls of one step take results of one class, so their
// entries are of one class whatever they returned, and the plan has one answer
// for the step.
func TestAReadThatReturnedTwoValuesWhenMadeTwiceTogetherLeavesNoRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	gate := w.gate("read", handlesTogether)
	var reads atomic.Int32
	w.readHook = func(path string, value int) int {
		// the first of the reads that run together reads another value
		if reads.Add(1) == 1 {
			return value + 1
		}
		return value
	}

	w.evidence = NewCacheDecision()
	w.value(1, "viaWorkspaceTogether", "t")
	require.True(t, gate.met(), "the reads were made together")
	require.Equal(t, ReadUnrecordedReadDiffersWhenRepeated, w.evidence.ReadUnrecorded)
	require.Equal(t, "CacheTestObject.read", w.evidence.ReadUnrecordedCall)

	_, res := w.value(2, "viaWorkspaceTogether", "t")
	require.False(t, res.HitCache(), "the function has no record to answer by")
	require.EqualValues(t, 2, w.fns.Load())
}

// Two calls of the handle that return the commit of another class, as they do
// when the modules a session serves changed between them, are not one place in
// a plan: the function has no record.
func TestACallThatMakesAHandleKeyedToItsSessionTwiceOfAnotherClassIsNotAnswered(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for _, n := range []int{1, 2, 11, 12} {
		w.set(n, map[string]int{"a": 5})
	}

	first, _ := w.value(1, "viaWorkspaceChanged", "t")
	require.Equal(t, 1010, first)
	second, res := w.value(2, "viaWorkspaceChanged", "t")
	require.Equal(t, 2010, second, "the function ran at the other commit, which no record of the first answers")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A handle that is a host's reads what no plan made again at another commit can
// check: the function has no record, whatever the field declares of the commit.
func TestACallThatReadThroughAHandleOfAHostIsNotAnsweredAtAnotherCommit(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(hostCommit, map[string]int{"a": 5})
	w.set(hostCommit+1, map[string]int{"a": 5})

	first, _ := w.value(hostCommit, "viaWorkspace", "t")
	require.Equal(t, 1005, first)
	second, res := w.value(hostCommit+1, "viaWorkspace", "t")
	require.Equal(t, 2005, second, "the function ran at the other commit, which no record of the first answers")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	// a call at the commit it ran at is still a hit, as for any function
	again, res := w.value(hostCommit, "viaWorkspace", "t")
	require.Equal(t, first, again)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A record made at a commit that is held by its content is not an answer for a
// call whose handle is a host's: the plan makes the handle again in the session
// of the call, finds what no plan can check, and the function runs.
func TestACallThatReadThroughAHandleOfAHostIsNotAnsweredByTheRecordOfAnotherCommit(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(hostCommit, map[string]int{"a": 5})

	first, _ := w.value(1, "viaWorkspace", "t")
	require.Equal(t, 1005, first)
	second, res := w.value(hostCommit, "viaWorkspace", "t")
	require.Equal(t, 2005, second, "the function ran at the host's commit, which the record of the first cannot answer")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A field of the handle that the implementation fixes is made again at another
// commit, and not taken from the cache alone, as the handle's own field is read
// from it: what it reads of the commit from outside its inputs is covered by
// the step, and the value it returns carries nothing of the commit, so a call
// of a function on it is asked for from the cache alone.
func TestAFieldTheImplementationFixesIsMadeAgainAndItsValueIsNoSlot(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 6})

	first, _ := w.value(1, "viaFixed", "t")
	require.Equal(t, 1001012, first)
	require.EqualValues(t, 1, w.statics.Load())
	require.EqualValues(t, 1, w.children.Load())

	second, res := w.value(2, "viaFixed", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the call was answered, not run")
	require.EqualValues(t, 1, w.fns.Load(), "the function did not run")
	require.EqualValues(t, 2, w.statics.Load(), "the field was made again at the second commit, whose handle takes what the commit changes")
	require.EqualValues(t, 1, w.children.Load(), "the function called on its value was asked for from the cache alone")

	_, res = w.value(3, "viaFixed", "t")
	require.False(t, res.HitCache(), "the read through the handle is not the same at the third commit")
	require.EqualValues(t, 2, w.fns.Load())
}

// The result of a step of a field the implementation fixes carries nothing of
// what the commit changes, so the steps that take it are asked for from the
// cache alone, unlike those that take the handle it was made from.
func TestTheResultOfAFieldTheImplementationFixesIsNotWhatTheCommitChanges(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5})
	w.value(1, "viaFixed", "t")
	plan := w.onlyPlan(&readHook{base: digest.FromString("viaFixed")})

	call := &ReadPlanCall{Server: func(context.Context) (*Server, error) { return w.srv, nil }, Context: func(ctx context.Context) context.Context {
		return context.WithValue(ctx, activeCommit{}, 2)
	}}
	results := make([]AnyResult, len(plan.Steps))
	tainted := make([]bool, len(plan.Steps))
	var seen []string
	for i, step := range plan.Steps {
		if step.Field != "current" && step.Field != "fixed" {
			continue
		}
		res, resultTainted, _, err := w.replay(call).step(call.Context(w.ctx), step, results, step.takesTainted(tainted))
		require.NoError(t, err, step.Field)
		results[i], tainted[i] = res, resultTainted
		seen = append(seen, step.Field)
		require.Equal(t, step.Field == "current", resultTainted, "the result of the %s step", step.Field)
	}
	require.Equal(t, []string{"current", "fixed"}, seen)
}

// A function that loads a result from the ID it is given is handed the result
// of the ID's class that the cache picks, which can be an older one than the
// result the ID names. What it reads through it is a read of the commit the ID
// named, and the plan makes it again at another commit.
func TestAResultLoadedFromTheIDOfTheCommitIsReadAsTheCommit(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 6})
	older1, older2 := w.older(1), w.older(2)

	first, res := w.value(1, "viaLoad", "t")
	require.Equal(t, 1005, first)
	require.NotEqual(t, resultID(older1), resultID(w.commit(1)), "the commit's result is a newer one of its class")
	plan := w.onlyPlan(&readHook{base: digest.FromString("viaLoad")})
	require.Len(t, plan.Steps, 1, "the read through what the load returned")
	require.Equal(t, "read", plan.Steps[0].Field)
	require.Equal(t, ReadStepRef{Kind: ReadRefSlot, Index: 0}, plan.Steps[0].Receiver)
	require.NotEqual(t, resultID(res), resultID(older2))

	second, res := w.value(2, "viaLoad", "t")
	require.Equal(t, 2006, second, "the read at the second commit is another")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
}

// A function whose lookups the workspace lock pins is answered at a commit that
// is served the same lock, and runs where the lock is another, whatever the
// lookups return: a lock is what the function read, and the plan's step is the
// one that reads it. A client's workspace is one commit for the whole of its
// session, so each commit is served in a session of its own.
func TestACallThatLookedUpWhatTheLockPinsIsAnsweredWhereTheLockIsTheSame(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for commit, lock := range map[int]string{1: "a", 2: "a", 3: "b", 4: "a", 5: "b"} {
		w.setLock(commit, lock, map[string]int{"t": 5})
	}
	base := digest.FromString("pinned")
	in := func(commit int) context.Context { return w.session(fmt.Sprint("s", commit), false) }

	first, res := w.valueIn(in(1), 1, "pinned", "t")
	require.Equal(t, 1005, first)
	require.False(t, res.HitCache())
	require.EqualValues(t, 1, w.pins.Load())
	require.EqualValues(t, 1, w.lockAsked.Load(), "the lock was told apart once, for the lookup")

	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 1, "the lookup takes no commit: the lock is the one thing the function read of it")
	require.Equal(t, ReadStepWorkspaceLock, plan.Steps[0].Kind)
	require.True(t, plan.Steps[0].Frontier)
	require.Empty(t, plan.Steps[0].Field)
	tagInput := []string{digest.FromString("t").String()}
	require.Len(t, w.findWith(base, plan, tagInput, lockAnswer("a")), 1, "the term is the lock it was recorded with")
	require.Empty(t, w.findWith(base, plan, tagInput, lockAnswer("b")))

	second, res := w.valueIn(in(2), 2, "pinned", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the lock at the second commit is the first's")
	require.EqualValues(t, 1, w.pinned.Load(), "the function did not run")
	require.EqualValues(t, 1, w.pins.Load(), "no lookup was made")
	require.EqualValues(t, 2, w.lockAsked.Load(), "the plan told the lock apart once")

	third, res := w.valueIn(in(3), 3, "pinned", "t")
	require.Equal(t, 2005, third, "the function ran where the lock is another, though its lookup is answered the same")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.pinned.Load())

	// each lock's record answers the later commits that are served that lock
	fourth, res := w.valueIn(in(4), 4, "pinned", "t")
	require.Equal(t, first, fourth)
	require.True(t, res.HitCache())
	fifth, res := w.valueIn(in(5), 5, "pinned", "t")
	require.Equal(t, third, fifth)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.pinned.Load())
	plans, _ := w.plans(base)
	require.Len(t, plans, 1, "both locks are terms of one plan")
	require.NotEmpty(t, w.findWith(base, plans[0], tagInput, lockAnswer("a")))
	require.NotEmpty(t, w.findWith(base, plans[0], tagInput, lockAnswer("b")))
}

// A lookup that the session already made leaves the function that finds it
// the lock it read, as the lookup that made it did: a function that is the
// second to look up in a session is answered, and run, by the lock as the
// first is.
func TestACallThatFoundWhatTheLockPinsAlreadyLookedUpInItsSessionStillReadTheLock(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for commit, lock := range map[int]string{1: "a", 2: "a", 3: "b"} {
		w.setLock(commit, lock, map[string]int{"t": 5})
	}
	base := digest.FromString("pinnedToo")
	s1 := w.session("s1", false)

	w.valueIn(s1, 1, "pinned", "t")
	require.EqualValues(t, 1, w.pins.Load())
	first, res := w.valueIn(s1, 1, "pinnedToo", "t")
	require.Equal(t, 2005, first)
	require.False(t, res.HitCache())
	require.EqualValues(t, 1, w.pins.Load(), "the session already had the lookup")

	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 1)
	require.Equal(t, ReadStepWorkspaceLock, plan.Steps[0].Kind)

	second, res := w.valueIn(w.session("s2", false), 2, "pinnedToo", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.pinned.Load())

	third, res := w.valueIn(w.session("s3", false), 3, "pinnedToo", "t")
	require.Equal(t, 3005, third, "the lock at the third commit is another")
	require.False(t, res.HitCache())
	require.EqualValues(t, 3, w.pinned.Load())
}

// A lock that cannot be told apart, because it is a file of a host or because
// the engine cannot say, leaves no record, and a record made at another commit
// is no answer for a commit whose lock cannot be told apart: the function runs
// and the cache does not fail it.
func TestACallWhoseLockCannotBeToldApartIsNotAnsweredAndLeavesNoRecord(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for _, commit := range []int{1, 2, 3, 4, 5, hostCommit} {
		w.setLock(commit, "a", map[string]int{"t": 5})
	}
	base := digest.FromString("pinned")
	in := func(commit int) context.Context { return w.session(fmt.Sprint("s", commit), false) }

	// the engine cannot tell the lock as the function runs
	w.lockFails.Store(true)
	first, _ := w.valueIn(in(1), 1, "pinned", "t")
	require.Equal(t, 1005, first)
	plans, _ := w.plans(base)
	require.Empty(t, plans, "the function has no record")
	w.lockFails.Store(false)

	second, res := w.valueIn(in(2), 2, "pinned", "t")
	require.Equal(t, 2005, second, "no record answers the call")
	require.False(t, res.HitCache())
	_, terms := w.plans(base)
	require.Equal(t, []int{1}, terms, "the function that ran where it could be told has one")

	// the engine cannot tell the lock the call is made again for
	w.lockFails.Store(true)
	third, res := w.valueIn(in(3), 3, "pinned", "t")
	require.Equal(t, 3005, third)
	require.False(t, res.HitCache(), "the plan is not made again, and the function runs")
	w.lockFails.Store(false)
	_, terms = w.plans(base)
	require.Equal(t, []int{1}, terms)

	// a host's lock is no lock a plan can check, as a call records it or finds
	// it
	host, res := w.valueIn(in(hostCommit), hostCommit, "pinned", "t")
	require.Equal(t, 4005, host)
	require.False(t, res.HitCache())
	_, terms = w.plans(base)
	require.Equal(t, []int{1}, terms, "the function that ran at the host's commit left no record")

	// the record there is still answers a commit whose lock it is
	fourth, res := w.valueIn(in(4), 4, "pinned", "t")
	require.Equal(t, second, fourth)
	require.True(t, res.HitCache())
}

// What a step of a plan reads of the lock is the plan's own step that reads it,
// so a plan that has one is made again, and one that has none is not: a step
// that reads the lock at the commit it is made again for reads what the plan did
// not compare.
func TestAStepThatReadsTheLockIsMadeAgainOnlyByAPlanThatHasTheLockStep(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	for commit := 1; commit <= 3; commit++ {
		w.set(commit, map[string]int{"a": 5})
		w.setLock(commit, "a", nil)
	}
	in := func(commit int) context.Context { return w.session(fmt.Sprint("s", commit), false) }
	base := digest.FromString("viaPinnedRead")

	// a function that read the lock by a step has the plan's step for it, and
	// the step made again is no read of what the plan did not compare
	w.lockOnRead.Store(true)
	first, _ := w.valueIn(in(1), 1, "viaPinnedRead", "t")
	require.Equal(t, 1005, first)
	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 2)
	kinds := []ReadStepKind{plan.Steps[0].Kind, plan.Steps[1].Kind}
	require.ElementsMatch(t, []ReadStepKind{ReadStepCall, ReadStepWorkspaceLock}, kinds)
	second, res := w.valueIn(in(2), 2, "viaPinnedRead", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache(), "the plan has the step that reads the lock")
	require.EqualValues(t, 1, w.fns.Load())

	// a plan recorded where the step read none is not made again where it does
	w2 := newServeWorld(t)
	for commit := 1; commit <= 3; commit++ {
		w2.set(commit, map[string]int{"a": 5})
		w2.setLock(commit, "a", nil)
	}
	in2 := func(commit int) context.Context { return w2.session(fmt.Sprint("s", commit), false) }
	one, _ := w2.valueIn(in2(1), 1, "viaPinnedRead", "t")
	require.Equal(t, 1005, one)
	for _, step := range w2.onlyPlan(&readHook{base: base}).Steps {
		require.Equal(t, ReadStepCall, step.Kind, "the function read no lock")
	}
	w2.lockOnRead.Store(true)
	two, res := w2.valueIn(in2(2), 2, "viaPinnedRead", "t")
	require.Equal(t, 2005, two, "the step read the lock where the plan has no step for it")
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w2.fns.Load())

	// the function that ran there read it, and its record answers the next
	three, res := w2.valueIn(in2(3), 3, "viaPinnedRead", "t")
	require.Equal(t, two, three)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w2.fns.Load())
	plans, terms := w2.plans(base)
	require.Len(t, plans, 2, "the plan with no step for the lock, and the one the run at the second commit recorded")
	require.ElementsMatch(t, []int{1, 2}, terms, "the call answered at the third commit is a term of the plan that answered it")
}

// A record is of the run of an object input that the function was given. A call
// on another run of the same call is another call, also where the input is a
// step that follows from the run.
func TestACallOnAnotherRunOfItsInputIsNotAnsweredByTheRecordOfTheFirst(t *testing.T) {
	t.Parallel()
	for name, follow := range map[string]bool{"the run": false, "a step over the run": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newServeWorld(t)
			var rolls atomic.Int32
			Fields[cacheTestQuery]{
				NodeFunc("roll", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
					return NewResultForCurrentCall(ctx, &cacheTestObject{Value: int(rolls.Add(1))})
				}),
			}.Install(w.srv)
			serveFields(Fields[*cacheTestObject]{
				NodeFunc("follow", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Result[*cacheTestObject], error) {
					return NewResultForCurrentCall(ctx, &cacheTestObject{Value: self.Self().Value})
				}),
			}).Install(w.srv)
			// take runs the step that can differ, or finds it, and calls a
			// function of a module on it
			take := func() (int, AnyResult, AnyResult) {
				run, err := w.srv.Root().Select(w.ctx, w.srv, Selector{Field: "roll"})
				require.NoError(t, err)
				input := run.(AnyObjectResult)
				if follow {
					followed, err := input.Select(w.ctx, w.srv, Selector{Field: "follow"})
					require.NoError(t, err)
					input = followed.(AnyObjectResult)
				}
				res, err := input.Select(w.ctx, w.srv, Selector{Field: "take", Args: []NamedInput{{Name: "tag", Value: NewString("t")}}})
				require.NoError(t, err)
				return int(res.Unwrap().(Int)), res, run
			}

			first, _, run := take()
			require.Equal(t, 1, first)

			mergeTestExpire(w.c, run.cacheSharedResult())
			second, res, other := take()
			require.NotEqual(t, resultID(run), resultID(other), "the step ran again")
			require.Equal(t, 2, second, "the function was given the second run")
			require.False(t, res.HitCache())
		})
	}
}
