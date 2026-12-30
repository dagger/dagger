package dagql

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/call"
)

// remoteWorld is a serveWorld with a remote outside the engine, whose head the test
// moves and whose files never change, as those of a Git commit don't. Its fields are
// ones that a plan may call again (ReadMetadata.Repeatable), and each counts the calls
// that a replay's client made apart from the others.
type remoteWorld struct {
	*serveWorld

	head atomic.Int32
	down atomic.Bool
	url  string // of the remote, to the functions that look it up by one
	// edits is what the checkout of the remote has besides its head, and status what the
	// owner of a commit has beside it
	edits, status atomic.Int32
	// fetching, when set, is called with each file that is fetched, and may fail the call.
	fetching func(ctx context.Context, n int) error

	repos, heads, fetches       atomic.Int32
	trees, replayTrees          atomic.Int32
	statuses, replayStatuses    atomic.Int32
	listings                    atomic.Int32
	replayHeads, replayFetches  atomic.Int32
	clientsOpened, clientsEnded atomic.Int32
}

// filesTogether is how many files the function versionFilesTogether reads.
const filesTogether = 3

// replayClient is the context value that says a step is made by the client of a replay.
type replayClient struct{}

// remoteHook is the serveHook of a function whose replay has a client of its own.
type remoteHook struct {
	serveHook
	remote *remoteWorld
	// given is whether the function is called with the remote as an argument.
	given bool
}

func (h *remoteHook) Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error) {
	call, err := h.serveHook.Prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	if h.given {
		var remote ObjectResult[*cacheTestObject]
		if err := h.w.srv.Select(ctx, h.w.srv.Root(), &remote, Selector{Field: "remote"}); err != nil {
			return nil, err
		}
		call.NonRevInputs = append(call.NonRevInputs, ReadPlanInput{Result: remote})
	}
	call.Client = func(context.Context) (func(context.Context) (context.Context, error), func() error, error) {
		h.remote.clientsOpened.Add(1)
		as := func(ctx context.Context) (context.Context, error) {
			return context.WithValue(ctx, replayClient{}, true), nil
		}
		done := func() error {
			h.remote.clientsEnded.Add(1)
			return nil
		}
		return as, done, nil
	}
	return call, nil
}

func newRemoteWorld(t *testing.T) *remoteWorld {
	t.Helper()
	w := &remoteWorld{serveWorld: newServeWorld(t)}
	type tagged struct{ Tag string }
	w.installReads()

	selInt := func(ctx context.Context, sels ...Selector) (int, error) {
		var out Int
		err := w.srv.Select(ctx, w.srv.Root(), &out, sels...)
		return int(out), err
	}
	remote := Selector{Field: "remote"}
	tree := Selector{Field: "tree", Args: []NamedInput{{Name: "n", Value: NewInt(0)}}}
	fetch := func(n int) Selector {
		return Selector{Field: "fetch", Args: []NamedInput{{Name: "n", Value: NewInt(n)}}}
	}
	functionOf := func(name string, run func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error)) Field[*cacheTestObject] {
		field := NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			runs := int(w.fns.Add(1))
			n, err := run(ctx, self)
			return NewInt(runs*1000 + n), err
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})
		field.Spec.ReadMetadata.PlanHook = &remoteHook{serveHook: serveHook{w: w.serveWorld, base: digest.FromString(name)}, remote: w}
		return field
	}
	// timedOf is a function that is given the remote, and whose author says how long its
	// result stands.
	timedOf := func(name string, run func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error)) Field[*cacheTestObject] {
		field := NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Int, error) {
			runs := int(w.fns.Add(1))
			n, err := run(ctx, self)
			return NewInt(runs*1000 + n), err
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.TTL = 3600
			return nil
		})
		field.Spec.ReadMetadata.PlanHook = &remoteHook{serveHook: serveHook{w: w.serveWorld, base: digest.FromString(name)}, remote: w, given: true}
		return field
	}
	function := func(name string, run func(ctx context.Context) (int, error)) Field[*cacheTestObject] {
		return functionOf(name, func(ctx context.Context, _ ObjectResult[*cacheTestObject]) (int, error) { return run(ctx) })
	}
	// list is a read of the commit that no plan makes again.
	list := func(ctx context.Context, on AnyObjectResult) (int, error) { return w.selectInt(ctx, on, "listing") }
	// objectOf is a function that returns an object.
	objectOf := func(name string, run func(ctx context.Context, self ObjectResult[*cacheTestObject]) (ObjectResult[*cacheTestObject], error)) Field[*cacheTestObject] {
		field := NodeFuncWithDynamicInputs(name, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ tagged) (Result[*cacheTestObject], error) {
			w.fns.Add(1)
			res, err := run(ctx, self)
			return res.Result, err
		}, func(_ context.Context, _ ObjectResult[*cacheTestObject], _ tagged, req *CallRequest) error {
			req.CacheEvidence = w.evidence
			req.CacheReported = w.evidence != nil
			return nil
		})
		field.Spec.ReadMetadata.PlanHook = &remoteHook{serveHook: serveHook{w: w.serveWorld, base: digest.FromString(name)}, remote: w}
		return field
	}
	hasCheckout := func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
		if _, err := self.Select(ctx, w.srv, Selector{Field: "checkout"}); err != nil {
			return 0, nil //nolint:nilerr // what the function says
		}
		return 1, nil
	}
	// treePlus gives the files at the remote's head to a read of the commit.
	treePlus := func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
		var files ObjectResult[*cacheTestObject]
		if err := w.srv.Select(ctx, w.srv.Root(), &files, remote, tree); err != nil {
			return 0, err
		}
		id, err := files.ID()
		if err != nil {
			return 0, err
		}
		var n Int
		err = w.srv.Select(ctx, self, &n, Selector{Field: "plus", Args: []NamedInput{{Name: "id", Value: NewID[*cacheTestObject](id)}}})
		return int(n), err
	}
	Fields[*cacheTestObject]{
		functionOf("treeHereSize", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			var n Int
			err := w.srv.Select(ctx, self, &n, Selector{Field: "treeHere"}, Selector{Field: "size"})
			return int(n), err
		}),
		// has the files at the remote's head
		timedOf("timedTreeSize", func(ctx context.Context, _ ObjectResult[*cacheTestObject]) (int, error) {
			return selInt(ctx, remote, tree, Selector{Field: "size"})
		}),
		timedOf("timedTreePlus", treePlus),
		// does so only on a commit whose file says so, which it reads through a handle
		timedOf("timedTreePlusIfNamed", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			ctx = context.WithValue(ctx, activeCommit{}, self.Self().Value)
			ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
			if err != nil {
				return 0, err
			}
			if named, err := w.readInt(ctx, ws.(AnyObjectResult), "named"); err != nil || named != 1 {
				return named, err
			}
			return treePlus(ctx, self)
		}),

		// has the files at the head
		function("treeSize", func(ctx context.Context) (int, error) {
			return selInt(ctx, remote, tree, Selector{Field: "size"})
		}),
		// asks for the files at the head, and reads none
		function("treeUnread", func(ctx context.Context) (int, error) {
			var res ObjectResult[*cacheTestObject]
			return 5, w.srv.Select(ctx, w.srv.Root(), &res, remote, tree)
		}),
		function("versionAt", func(ctx context.Context) (int, error) {
			return selInt(ctx, Selector{Field: "remoteAt", Args: []NamedInput{{Name: "url", Value: NewString(w.url)}}}, Selector{Field: "head"})
		}),
		function("versionOf", func(ctx context.Context) (int, error) {
			return selInt(ctx, remote, Selector{Field: "headOf", Args: []NamedInput{{Name: "url", Value: NewString(w.url)}}})
		}),
		function("version", func(ctx context.Context) (int, error) {
			return selInt(ctx, remote, Selector{Field: "head"})
		}),
		// reads the head, and then the files there: which files it reads follows from
		// what the first call returned, and the calls take nothing of each other
		function("versionFiles", func(ctx context.Context) (int, error) {
			n, err := selInt(ctx, remote, Selector{Field: "head"})
			if err != nil {
				return 0, err
			}
			return selInt(ctx, remote, fetch(n))
		}),
		// reads the head, and then some of the files there, all at once
		function("versionFilesTogether", func(ctx context.Context) (int, error) {
			n, err := selInt(ctx, remote, Selector{Field: "head"})
			if err != nil {
				return 0, err
			}
			return together(filesTogether, func(i int) (int, error) { return selInt(ctx, remote, fetch(n+i)) })
		}),
		// asks the remote for its head only on a commit whose file says so
		functionOf("versionIfNamed", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			n, err := w.readInt(ctx, self, "a")
			if err != nil || n != 1 {
				return n, err
			}
			return selInt(ctx, remote, Selector{Field: "head"})
		}),
		// calls that one only on a commit whose file says so
		functionOf("versionIfEnabled", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			enabled, err := w.readInt(ctx, self, "enabled")
			if err != nil || enabled != 1 {
				return enabled, err
			}
			return w.selectInt(ctx, self, "versionIfNamed")
		}),
		// reads the tag of a commit only if a file of it says so
		functionOf("tagIfNamed", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			n, err := w.readInt(ctx, self, "a")
			if err != nil || n != 1 {
				return n, err
			}
			return w.selectInt(ctx, self, "tagged")
		}),
		// lists its commit, and then reads the head
		functionOf("listingVersion", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			n, err := list(ctx, self)
			if err != nil {
				return 0, err
			}
			head, err := selInt(ctx, remote, Selector{Field: "head"})
			return n*10 + head, err
		}),
		// lists its commit, and reads something that nothing compares
		functionOf("listingUnchecked", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			MarkUnverifiableRead(ctx)
			return list(ctx, self)
		}),
		// lists its commit, and reads a file of the workspace that it finds
		functionOf("listingAndWorkspace", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			n, err := list(ctx, self)
			if err != nil {
				return 0, err
			}
			ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
			if err != nil {
				return 0, err
			}
			file, err := w.readInt(ctx, ws.(AnyObjectResult), "x")
			return n*10 + file, err
		}),
		// lists the workspace that it finds
		functionOf("listingOfWorkspace", func(ctx context.Context, _ ObjectResult[*cacheTestObject]) (int, error) {
			ws, err := w.srv.Root().Select(ctx, w.srv, Selector{Field: "workspace"})
			if err != nil {
				return 0, err
			}
			return list(ctx, ws.(AnyObjectResult))
		}),
		// lists its commit, and returns the head as a checkout has it, with its edits
		objectOf("listingCheckout", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (res ObjectResult[*cacheTestObject], err error) {
			if _, err := list(ctx, self); err != nil {
				return res, err
			}
			return res, w.srv.Select(ctx, w.srv.Root(), &res, remote, Selector{Field: "checkedOut"})
		}),
		// reads the head, and returns its commit
		objectOf("commitAtHead", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (ObjectResult[*cacheTestObject], error) {
			_, err := selInt(ctx, remote, Selector{Field: "head"})
			return self, err
		}),
		// say whether their commit has a checkout, and read nothing through it
		functionOf("hasCheckout", hasCheckout),
		timedOf("timedHasCheckout", hasCheckout),
		// reads what the owner of its commit has
		functionOf("statusOf", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			return w.selectInt(ctx, self, "status")
		}),
		// reads the head that is checked out, and its edits only for a head that is even
		function("checkedOutHead", func(ctx context.Context) (int, error) {
			n, err := selInt(ctx, remote, Selector{Field: "checkedOut"}, Selector{Field: "name"})
			if err != nil || n%2 != 0 {
				return n, err
			}
			return selInt(ctx, remote, Selector{Field: "checkedOut"}, Selector{Field: "dirt"})
		}),
		// reads something that nothing compares
		function("unchecked", func(ctx context.Context) (int, error) {
			MarkUnverifiableRead(ctx)
			return selInt(ctx, remote, Selector{Field: "head"})
		}),
		// has what another function found, and reads nothing of the remote itself
		functionOf("nextVersion", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			var n Int
			err := w.srv.Select(ctx, self, &n, Selector{Field: "version", Args: []NamedInput{{Name: "tag", Value: NewString("inner")}}})
			return int(n)%1000 + 1, err
		}),
		functionOf("versionSeen", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			return selInt(context.WithValue(ctx, activeCommit{}, self.Self().Value), remote, Selector{Field: "headSeen"})
		}),
		functionOf("seesRepo", func(ctx context.Context, _ ObjectResult[*cacheTestObject]) (int, error) {
			var repo ObjectResult[*cacheTestObject]
			return 5, w.srv.Select(ctx, w.srv.Root(), &repo, remote, Selector{Field: "repoSeen"})
		}),
		// has what that one found
		functionOf("nextVersionSeen", func(ctx context.Context, self ObjectResult[*cacheTestObject]) (int, error) {
			var n Int
			err := w.srv.Select(ctx, self, &n, Selector{Field: "versionSeen", Args: []NamedInput{{Name: "tag", Value: NewString("inner")}}})
			return int(n)%1000 + 1, err
		}),
		// makes nothing of the head but one more read, for a head that is even
		function("evenFiles", func(ctx context.Context) (int, error) {
			n, err := selInt(ctx, remote, Selector{Field: "head"})
			if err != nil || n%2 != 0 {
				return n, err
			}
			return selInt(ctx, remote, fetch(n))
		}),
	}.Install(w.srv)
	return w
}

// installReads installs the fields that the world's functions read: the remote, and what
// they find there and on a commit.
func (w *remoteWorld) installReads() {
	type at struct{ N Int }

	noted := func(ctx context.Context, runs, replays *atomic.Int32) {
		runs.Add(1)
		if ctx.Value(replayClient{}) != nil {
			replays.Add(1)
		}
	}
	readRemote := func(ctx context.Context, runs, replays *atomic.Int32, read func() int) (Int, error) {
		noted(ctx, runs, replays)
		if w.down.Load() {
			return 0, errors.New("the remote is down")
		}
		return NewInt(read()), nil
	}

	Fields[cacheTestQuery]{
		NodeFunc("remote", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{}) (Result[*cacheTestObject], error) {
			w.repos.Add(1)
			res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1})
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return res.WithContentDigest(ctx, digest.FromString("remote"))
		}).Repeatable(),
		NodeFunc("remoteAt", func(ctx context.Context, _ ObjectResult[cacheTestQuery], _ struct{ URL string }) (Result[*cacheTestObject], error) {
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1})
		}).Repeatable(),
	}.Install(w.srv)

	Fields[*cacheTestObject]{
		NodeFunc("head", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			return readRemote(ctx, &w.heads, &w.replayHeads, func() int { return int(w.head.Load()) })
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable(),
		NodeFunc("fetch", func(ctx context.Context, _ ObjectResult[*cacheTestObject], args at) (Int, error) {
			w.hold("fetch")
			if w.fetching != nil {
				if err := w.fetching(ctx, int(args.N)); err != nil {
					return 0, err
				}
			}
			return readRemote(ctx, &w.fetches, &w.replayFetches, func() int { return int(args.N) * 10 })
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable(),
		// a value made from a file of the commit, whose resolver runs for each call
		NodeFunc("listing", func(_ context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			w.listings.Add(1)
			return NewInt(w.file(self.Self().Value, "a")), nil
		}).DoNotCache("it is listed each time").World(WorldInherited),
		// the head of the remote that a commit has, or 0 for one that has none, for which
		// nothing outside is asked
		NodeFunc("tagged", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{ Tag string }) (Int, error) {
			if w.file(self.Self().Value, "origin") != 1 {
				return 0, nil
			}
			MarkExternalRead(ctx)
			return readRemote(ctx, &w.heads, &w.replayHeads, func() int { return int(w.head.Load()) })
		}).WithInput(PerSessionInput).World(WorldInherited).Repeatable(),
		// what the owner of the receiver has, which its key says nothing of
		NodeFunc("status", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			return readRemote(ctx, &w.statuses, &w.replayStatuses, func() int { return int(w.status.Load()) })
		}).WithInput(PerClientInput).World(WorldExternal).ReadsOwner(),
		// a handle that some commits have and others don't
		NodeFunc("checkout", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Result[*cacheTestObject], error) {
			if w.file(self.Self().Value, "checkout") != 1 {
				return Result[*cacheTestObject]{}, errors.New("there is no checkout")
			}
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: self.Self().Value})
		}).ReadsOwner().PassthroughHandle(),
		// the head as a checkout has it, with its edits: a plan compares the head alone
		NodeFunc("checkedOut", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Nullable[Result[*cacheTestObject]], error) {
			head := int(w.head.Load())
			if head == 0 {
				return Null[Result[*cacheTestObject]](), nil
			}
			res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: head*100 + int(w.edits.Load())})
			return NonNull(res), err
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable().ReadAnswer(func(val Typed) (string, bool) {
			obj, ok := UnwrapAs[*cacheTestObject](val)
			if !ok {
				return "", false
			}
			return strconv.Itoa(obj.Value / 100), true
		}),
		NodeFunc("name", func(_ context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			return NewInt(self.Self().Value / 100), nil
		}),
		NodeFunc("dirt", func(_ context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			return NewInt(self.Self().Value % 100), nil
		}),
		NodeFunc("headOf", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{ URL string }) (Int, error) {
			return readRemote(ctx, &w.heads, &w.replayHeads, func() int { return int(w.head.Load()) })
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable(),
		// the head, and with it a file of the commit that the caller runs at, which nothing
		// that the call is given says
		NodeFunc("headSeen", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Int, error) {
			MarkAmbientRevision(ctx)
			commit, ok := ctx.Value(activeCommit{}).(int)
			if !ok {
				return 0, errors.New("the caller runs at no commit")
			}
			return readRemote(ctx, &w.heads, &w.replayHeads, func() int { return int(w.head.Load())*10 + w.file(commit, "seen") })
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable(),
		// the same as a handle, which no plan compares
		NodeFunc("repoSeen", func(ctx context.Context, _ ObjectResult[*cacheTestObject], _ struct{}) (Result[*cacheTestObject], error) {
			MarkAmbientRevision(ctx)
			return NewResultForCurrentCall(ctx, &cacheTestObject{Value: 1})
		}).WithInput(PerSessionInput).World(WorldExternal).Repeatable().PassthroughHandle(),
		// the files at the head, which its hook reads and names the result by
		NodeFuncWithDynamicInputs("tree", func(ctx context.Context, _ ObjectResult[*cacheTestObject], args at) (ObjectResult[*cacheTestObject], error) {
			w.trees.Add(1)
			return NewObjectResultForCurrentCall(ctx, w.srv, &cacheTestObject{Value: int(args.N)})
		}, func(ctx context.Context, self ObjectResult[*cacheTestObject], _ at, req *CallRequest) error {
			var n Int
			if err := w.srv.Select(ctx, self, &n, Selector{Field: "head"}); err != nil {
				return err
			}
			req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{
				Label:  call.ExtraDigestLabelManifest,
				Digest: digest.FromString(fmt.Sprint("the tree at ", n)),
			})
			return req.SetArgInput(ctx, "n", n, false)
		}).PlannedReads(),
		Func("size", func(_ context.Context, self *cacheTestObject, _ struct{}) (Int, error) {
			return NewInt(self.Value), nil
		}),
		// the files of a commit, which its hook names only where the commit has a name for
		// them, as it does those of a Git tree with .git
		NodeFuncWithDynamicInputs("treeHere", func(ctx context.Context, self ObjectResult[*cacheTestObject], _ struct{}) (Result[*cacheTestObject], error) {
			noted(ctx, &w.trees, &w.replayTrees)
			files := w.file(self.Self().Value, "a")
			res, err := NewResultForCurrentCall(ctx, &cacheTestObject{Value: files})
			if err != nil {
				return Result[*cacheTestObject]{}, err
			}
			return res.WithContentDigest(ctx, digest.FromString(fmt.Sprint("the files ", files)))
		}, func(_ context.Context, self ObjectResult[*cacheTestObject], _ struct{}, req *CallRequest) error {
			if w.file(self.Self().Value, "named") == 1 {
				req.ExtraDigests = append(req.ExtraDigests, call.ExtraDigest{
					Label:  call.ExtraDigestLabelManifest,
					Digest: digest.FromString(fmt.Sprint("the tree of ", w.file(self.Self().Value, "a"))),
				})
			}
			return nil
		}).PlannedReads(),
		NodeFunc("plus", func(ctx context.Context, self ObjectResult[*cacheTestObject], args struct{ ID ID[*cacheTestObject] }) (Int, error) {
			other, err := args.ID.Load(ctx, w.srv)
			if err != nil {
				return 0, err
			}
			return NewInt(w.file(self.Self().Value, "a") + other.Self().Value), nil
		}),
	}.Install(w.srv)
}

// A function that read where a remote is runs again in another session only when it is
// somewhere else: the plan of what it read makes the read again and compares the
// answer, though the read takes nothing that the function was called on. The read is
// made by a client of the replay's own, which is opened for it.
func TestAFunctionThatReadARemoteIsAnsweredWhileItReadsTheSame(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)

	first, _ := w.valueIn(w.session("a", false), 1, "version", "t")
	require.Equal(t, 1001, first)
	require.Zero(t, w.clientsOpened.Load(), "there was no plan to make again")

	same, res := w.valueIn(w.session("b", false), 1, "version", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.replayHeads.Load(), "the head was read again")
	require.EqualValues(t, 1, w.clientsOpened.Load())
	require.EqualValues(t, 1, w.clientsEnded.Load())

	w.head.Store(2)
	moved, res := w.valueIn(w.session("c", false), 1, "version", "t")
	require.Equal(t, 2002, moved)
	require.False(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())

	w.head.Store(1)
	back, res := w.valueIn(w.session("d", false), 1, "version", "t")
	require.Equal(t, first, back, "what it returned when the head was last there")
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// A function can read the world by a call whose planning does, and names the result by what
// it read. A plan that is made again only plans the call, by its own client: it has the
// result that the cache holds for the name, or, where nothing was read of it, the name.
func TestAReadOfACallsPlanningIsMadeAgainWithoutTheCall(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"treeSize", "treeUnread"} {
		w := newRemoteWorld(t)
		w.head.Store(1)
		w.evidence = NewCacheDecision()
		first, _ := w.valueIn(w.session("a", false), 1, field, "t")
		require.Empty(t, w.evidence.ReadUnrecorded, w.evidence.ReadUnrecordedCall)
		w.evidence = nil

		answered := func(session string) {
			t.Helper()
			same, res := w.valueIn(w.session(session, false), 1, field, "t")
			require.Equal(t, first, same, field)
			require.True(t, res.HitCache(), field)
		}
		answered("b")
		require.EqualValues(t, 1, w.replayHeads.Load())
		require.EqualValues(t, 1, w.trees.Load())

		w.head.Store(2)
		moved, _ := w.valueIn(w.session("c", false), 1, field, "t")
		require.NotEqual(t, first, moved)
		require.EqualValues(t, 2, w.fns.Load())
		require.EqualValues(t, 2, w.trees.Load(), "the function's own call made it")

		w.head.Store(1)
		answered("d")
		require.EqualValues(t, 2, w.trees.Load())
		require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
	}
}

// A call can be planned without a name for its result, as that of a Git tree without .git
// is. A plan makes such a call, and compares what it returns. Where that is something else,
// the function has what the plan's call made.
func TestACallWhosePlanningNamesNothingIsMadeAgain(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.set(1, map[string]int{"a": 5, "named": 1})
	w.set(2, map[string]int{"a": 5})
	w.set(3, map[string]int{"a": 5, "other": 1})
	w.set(4, map[string]int{"a": 6})

	first, _ := w.valueIn(w.session("a", false), 1, "treeHereSize", "t")
	require.Equal(t, 1005, first)
	require.EqualValues(t, 1, w.trees.Load())

	for i, session := range []string{"b", "c"} {
		same, res := w.valueIn(w.session(session, false), 2+i, "treeHereSize", "t")
		require.Equal(t, first, same)
		require.True(t, res.HitCache())
		require.EqualValues(t, 1+i, w.replayTrees.Load())
	}
	other, res := w.valueIn(w.session("d", false), 4, "treeHereSize", "t")
	require.Equal(t, 2006, other)
	require.False(t, res.HitCache())
	require.EqualValues(t, 4, w.trees.Load())
	require.EqualValues(t, 3, w.replayTrees.Load(), "the function made none of its own")
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// A function with a TTL is answered at another commit whatever the world says there, so its
// plan makes no read of it. Where a read of the commit takes what a call that read the world
// returned, the plan has to plan that call again, which its own client does.
func TestThePlanOfAFunctionWithATTLReadsTheWorldOnlyForAReadOfTheCommit(t *testing.T) {
	t.Parallel()
	for field, replayed := range map[string]int32{"timedTreeSize": 0, "timedTreePlus": 1} {
		w := newRemoteWorld(t)
		w.head.Store(7)
		w.set(1, map[string]int{"a": 5})
		w.set(2, map[string]int{"a": 5, "other": 1})
		first, _ := w.valueIn(w.session("a", false), 1, field, "t")
		heads := w.heads.Load()

		same, res := w.valueIn(w.session("b", false), 2, field, "t")
		require.Equal(t, first, same, field)
		require.True(t, res.HitCache(), field)
		require.Equal(t, replayed, w.replayHeads.Load(), field)
		require.Equal(t, heads+replayed, w.heads.Load(), "%s: no other client asked", field)
		require.Equal(t, replayed, w.clientsOpened.Load(), field)
		require.Equal(t, replayed, w.clientsEnded.Load(), field)
		require.EqualValues(t, 1, w.trees.Load(), field)
	}
}

// The plan of a function with a TTL makes a call that read the world after the reads of the
// commit that the function made before it, as any plan does: it asks no remote for a commit
// that the function would ask none for.
func TestThePlanOfAFunctionWithATTLReadsTheWorldAfterWhatTheFunctionReadFirst(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(7)
	w.set(1, map[string]int{"a": 5, "named": 1})
	w.set(2, map[string]int{"a": 5, "named": 1, "other": 1})
	w.set(3, map[string]int{"a": 5, "named": 0})
	const field = "timedTreePlusIfNamed"
	first, _ := w.valueIn(w.session("a", false), 1, field, "t")

	same, res := w.valueIn(w.session("b", false), 2, field, "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.replayHeads.Load())

	unnamed, _ := w.valueIn(w.session("c", false), 3, field, "t")
	require.Equal(t, 2000, unnamed)
	require.EqualValues(t, 1, w.replayHeads.Load(), "the function asks no remote on this commit")
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// A function that read what the owner of its receiver has is answered in another session
// while that is the same. The client that calls the function makes the read again, and no
// client of the replay's own, since the owner is asked whoever makes it.
func TestAFunctionThatReadWhatAnOwnerHasIsAnsweredWhileItIsTheSame(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.status.Store(1)

	first, _ := w.valueIn(w.session("a", false), 1, "statusOf", "t")
	require.Equal(t, 1001, first)
	same, res := w.valueIn(w.session("b", false), 2, "statusOf", "t")
	require.Equal(t, first, same, "the commit is not what the function read")
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.statuses.Load())

	w.status.Store(2)
	changed, _ := w.valueIn(w.session("c", false), 1, "statusOf", "t")
	require.Equal(t, 2002, changed)
	require.EqualValues(t, 2, w.fns.Load())
	require.Zero(t, w.clientsOpened.Load())
	require.Zero(t, w.replayStatuses.Load())
}

// A function that only looked whether what an owner has is there is answered where it is, and
// not where it isn't, though nothing was read through it and the call that found it read
// nothing of the world.
func TestAFunctionThatOnlyFoundAHandleRunsWhereThereIsNone(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"hasCheckout", "timedHasCheckout"} {
		w := newRemoteWorld(t)
		w.set(1, map[string]int{"checkout": 1})
		w.set(2, map[string]int{"checkout": 1, "other": 1})
		w.set(3, map[string]int{"checkout": 0})

		first, _ := w.valueIn(w.session("a", false), 1, field, "t")
		require.Equal(t, 1001, first, field)
		same, res := w.valueIn(w.session("b", false), 2, field, "t")
		require.Equal(t, first, same, field)
		require.True(t, res.HitCache(), field)
		none, _ := w.valueIn(w.session("c", false), 3, field, "t")
		require.Equal(t, 2000, none, field)
	}
}

// A plan compares only the part of a result that its field says (ReadMetadata.ReadAnswer).
// What the function read of the rest is compared by itself.
func TestAPlanComparesThePartOfAResultThatItsFieldSays(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	called := 0
	value := func(head, edits int32) (int, bool) {
		t.Helper()
		w.head.Store(head)
		w.edits.Store(edits)
		called++
		n, res := w.valueIn(w.session(strconv.Itoa(called), false), 1, "checkedOutHead", "t")
		return n, res.HitCache()
	}

	odd, hit := value(1, 5)
	require.False(t, hit)
	require.Equal(t, 1001, odd)
	again, hit := value(1, 6)
	require.True(t, hit, "the function did not read the edits")
	require.Equal(t, odd, again)

	even, hit := value(2, 5)
	require.False(t, hit, "the head is another one")
	require.Equal(t, 2005, even)
	again, hit = value(2, 5)
	require.True(t, hit)
	require.Equal(t, even, again)
	other, hit := value(2, 6)
	require.False(t, hit, "the function read the edits")
	require.Equal(t, 3006, other)
}

// A function that called another one is answered while that one is, though the read is not
// its own: the plan calls the other function again, whose own plan makes the read again.
func TestAFunctionIsAnsweredWhileTheFunctionItCalledReadsTheSame(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)

	first, _ := w.valueIn(w.session("a", false), 1, "nextVersion", "t")
	require.EqualValues(t, 2, w.fns.Load())

	same, res := w.valueIn(w.session("b", false), 1, "nextVersion", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.EqualValues(t, 1, w.replayHeads.Load())

	w.head.Store(2)
	moved, _ := w.valueIn(w.session("c", false), 1, "nextVersion", "t")
	require.NotEqual(t, first, moved)
	require.EqualValues(t, 4, w.fns.Load())
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// A read of the world can read the commit that its caller runs at as well, as loading a
// module does that runs a function of its SDK. A plan that makes the read again for another
// commit reads that one, and compares what it makes of both. So neither the function that
// made the read nor one that called it, which found it answered, is kept to its commit.
func TestAReadThatIsMadeAgainReadsTheCommitItIsMadeAgainFor(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)
	for commit, seen := range map[int]int{1: 4, 2: 4, 3: 5} {
		w.set(commit, map[string]int{"seen": seen, "commit": commit})
	}

	first, _ := w.valueIn(w.session("a", false), 1, "versionSeen", "inner")
	require.Equal(t, 1014, first)
	same, res := w.valueIn(w.session("b", false), 2, "versionSeen", "inner")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.replayHeads.Load())
	other, _ := w.valueIn(w.session("c", false), 3, "versionSeen", "inner")
	require.Equal(t, 2015, other)

	next, _ := w.valueIn(w.session("d", false), 1, "nextVersionSeen", "t")
	require.Equal(t, 3015, next)
	require.EqualValues(t, 3, w.fns.Load(), "the function that it called is answered")
	again, res := w.valueIn(w.session("e", false), 2, "nextVersionSeen", "t")
	require.Equal(t, next, again)
	require.True(t, res.HitCache())
	require.EqualValues(t, 3, w.fns.Load())
}

// Where the read returns a handle, the plan doesn't compare what it made of the commit. So
// the function that made it has no record.
func TestAHandleThatIsMadeOfTheCommitItIsReadAtLeavesNoRecord(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	for i := range 2 {
		w.evidence = NewCacheDecision()
		got, res := w.valueIn(w.session(strconv.Itoa(i), false), 1, "seesRepo", "t")
		require.Equal(t, (i+1)*1000+5, got)
		require.False(t, res.HitCache())
		require.Equal(t, ReadUnrecordedAmbientRevision, w.evidence.ReadUnrecorded)
		require.Equal(t, "CacheTestObject.repoSeen", w.evidence.ReadUnrecordedCall)
		require.False(t, w.evidence.ReuseRecorded)
	}
	require.Zero(t, w.clientsOpened.Load())
}

// A call that is answered by what the same call read in an earlier session has the entry
// that one returned, as it would by its key: the cache doesn't get one more for each
// session. A call on another commit has a value of its own, since the entry keeps the
// commit it was made at, and that value answers the call from then on.
func TestACallAnsweredByItsOwnRecordHasTheEntryItReturned(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)

	first, res := w.valueIn(w.session("a", false), 1, "version", "t")
	made := res.cacheSharedResult()
	entryOf := func(session string, commit int) sharedResultID {
		t.Helper()
		again, res := w.valueIn(w.session(session, false), commit, "version", "t")
		require.Equal(t, first, again)
		require.True(t, res.HitCache())
		return res.cacheSharedResult().id
	}
	require.Equal(t, made.id, entryOf("b", 1))
	require.Equal(t, made.id, entryOf("c", 1))

	other := entryOf("d", 2)
	require.NotEqual(t, made.id, other)
	require.Equal(t, other, entryOf("e", 2))
	require.Equal(t, made.id, entryOf("f", 1), "the other commit's entry is newer")
	mergeTestExpire(w.c, made)
	require.Equal(t, other, entryOf("g", 2), "the first commit's entry isn't needed")
	require.EqualValues(t, 1, w.fns.Load())
}

// A call whose key doesn't say all that it read says to the remote cache that its record can
// answer a later call: when it ran, when its record answered it, and when it returned another
// call's entry, whose record its span has. A call that the session's own answer was given to
// says nothing, and neither does one with no record.
func TestACallSaysThatItsRecordCanAnswerALaterOne(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)
	decided := func(session, field string) *CacheDecision {
		t.Helper()
		w.evidence = NewCacheDecision()
		report := NewCallReport()
		w.valueIn(ContextWithCallReport(w.session(session, false), report), 1, field, "t")
		require.True(t, report.ReuseDeclined())
		return w.evidence
	}
	ran := decided("a", "version")
	require.Equal(t, CacheOutcomeExecuted, ran.Outcome)
	require.True(t, ran.ReuseRecorded)
	require.Empty(t, ran.CallReads, "the entry carries the record")

	inSession := decided("a", "version")
	require.Equal(t, CacheHitRouteScope, inSession.HitRoute)
	require.False(t, inSession.ReuseRecorded)

	answered := decided("b", "version")
	require.Equal(t, CacheHitRouteReadRecord, answered.HitRoute)
	require.True(t, answered.ReuseRecorded)
	require.Empty(t, answered.CallReads)

	unrecorded := decided("a", "unchecked")
	require.NotEmpty(t, unrecorded.ReadUnrecorded)
	require.False(t, unrecorded.ReuseRecorded)
}

// A read that was made after another came back is made again after it, and not at all
// where the first gets another answer: the function can have made it for that answer.
func TestAReadIsMadeAgainAfterThoseThatHadReturnedBeforeIt(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)

	first, _ := w.valueIn(w.session("a", false), 1, "versionFiles", "t")
	require.Equal(t, 1030, first)
	same, res := w.valueIn(w.session("b", false), 1, "versionFiles", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.replayFetches.Load())
	require.EqualValues(t, 1, w.clientsOpened.Load(), "one client makes both reads")

	w.head.Store(4)
	moved, _ := w.valueIn(w.session("c", false), 1, "versionFiles", "t")
	require.Equal(t, 2040, moved)
	require.EqualValues(t, 1, w.replayFetches.Load(), "the files of the old head were not asked for")
}

// The same goes for a read of the world that was made after one of the commit: a call at
// a commit whose file says something else doesn't wait for a remote that it won't ask.
func TestARemoteIsNotAskedForACommitThatReadsSomethingElse(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.set(1, map[string]int{"a": 1})
	w.set(2, map[string]int{"a": 1})
	w.set(3, map[string]int{"a": 2})

	first, _ := w.valueIn(w.session("a", false), 1, "versionIfNamed", "t")
	require.Equal(t, 1003, first)
	same, res := w.valueIn(w.session("b", false), 2, "versionIfNamed", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.replayHeads.Load())

	other, _ := w.valueIn(w.session("c", false), 3, "versionIfNamed", "t")
	require.Equal(t, 2002, other)
	require.EqualValues(t, 1, w.replayHeads.Load(), "the remote was not asked")
	require.EqualValues(t, 1, w.clientsOpened.Load(), "nor was a client opened to ask it")
}

// Nor does a function that it calls ask one there, though the function asked none at the
// commit that the plan is of: what it read at a third commit can answer it here.
func TestAFunctionThatWouldNotBeCalledAsksNoRemote(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.set(1, map[string]int{"enabled": 1, "a": 2})
	w.set(2, map[string]int{"a": 1})
	w.set(3, map[string]int{"enabled": 0, "a": 1})

	first, _ := w.valueIn(w.session("a", false), 1, "versionIfEnabled", "t")
	require.Equal(t, 2, first%1000)
	asked, _ := w.valueIn(w.session("b", false), 2, "versionIfNamed", "t")
	require.Equal(t, 3, asked%1000)

	other, _ := w.valueIn(w.session("c", false), 3, "versionIfEnabled", "t")
	require.Equal(t, 0, other%1000)
	require.Zero(t, w.replayHeads.Load())
	require.Zero(t, w.clientsOpened.Load())
}

// Nor does a read that asked none there because that commit has no remote.
func TestAReadThatWouldNotBeMadeAsksNoRemote(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.set(1, map[string]int{"a": 1})
	w.set(2, map[string]int{"a": 2, "origin": 1})
	w.set(3, map[string]int{"a": 1, "origin": 1})

	first, _ := w.valueIn(w.session("a", false), 1, "tagIfNamed", "t")
	require.Equal(t, 1000, first)
	other, _ := w.valueIn(w.session("b", false), 2, "tagIfNamed", "t")
	require.Equal(t, 2002, other)
	require.Zero(t, w.replayHeads.Load())
	require.Zero(t, w.clientsOpened.Load())

	asked, _ := w.valueIn(w.session("c", false), 3, "tagIfNamed", "t")
	require.Equal(t, 3003, asked)
	require.EqualValues(t, 1, w.replayHeads.Load())
}

// A function that does something with its commit that no plan makes again is answered in
// another session all the same, at that commit, while what it read of the world is as it was.
// A plan of its own keeps nothing but that. At another commit it runs, whatever it reads there.
func TestAFunctionThatNoPlanMakesAgainAtAnotherCommitIsAnsweredAtItsOwn(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "other": 1})

	w.evidence = NewCacheDecision()
	first, _ := w.valueIn(w.session("a", false), 1, "listingVersion", "t")
	require.Equal(t, 1053, first)
	require.Equal(t, ReadUnrecordedNotCachedUnderOwnKey, w.evidence.ReadUnrecorded)
	require.Equal(t, "CacheTestObject.listing", w.evidence.ReadUnrecordedCall)
	require.True(t, w.evidence.ReuseRecorded)

	w.evidence = NewCacheDecision()
	same, res := w.valueIn(w.session("b", false), 1, "listingVersion", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Equal(t, 1, w.evidence.ReadStepsChecked)
	require.EqualValues(t, 1, w.replayHeads.Load())
	require.EqualValues(t, 1, w.listings.Load(), "the commit is the same")

	other, res := w.valueIn(w.session("c", false), 2, "listingVersion", "t")
	require.Equal(t, 2053, other)
	require.False(t, res.HitCache())

	w.head.Store(4)
	moved, res := w.valueIn(w.session("d", false), 1, "listingVersion", "t")
	require.Equal(t, 3054, moved)
	require.False(t, res.HitCache())

	argument, _ := w.valueIn(w.session("e", false), 1, "listingVersion", "another")
	require.Equal(t, 4054, argument, "a call with another argument is another one")
	w.head.Store(3)
	back, res := w.valueIn(w.session("f", false), 1, "listingVersion", "t")
	require.Equal(t, first, back)
	require.True(t, res.HitCache())
	require.EqualValues(t, 4, w.fns.Load())
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// Such a function has no record where it read something that nothing compares, or listed
// what it found and was not given, or returned what a plan compares only a part of.
func TestAFunctionThatNoPlanMakesAgainRunsWhereNothingComparesWhatItRead(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"listingUnchecked", "listingOfWorkspace", "listingCheckout"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			w := newRemoteWorld(t)
			w.head.Store(3)
			w.set(1, map[string]int{"a": 5})
			for i := range 2 {
				w.evidence = NewCacheDecision()
				ctx := context.WithValue(w.session(strconv.Itoa(i), false), activeCommit{}, 1)
				res, err := w.callWith(ctx, 1, field, "t")
				require.NoError(t, err)
				require.False(t, res.HitCache())
				require.NotEmpty(t, w.evidence.ReadUnrecorded)
				require.False(t, w.evidence.ReuseRecorded)
			}
		})
	}
}

// What such a function read through a workspace that it found is compared, since its key
// says nothing of which one that is.
func TestTheRecordOfOneCallComparesWhatWasReadThroughTheWorkspaceItFound(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.set(1, map[string]int{"a": 5, "x": 7})
	in := func(session string) context.Context {
		return context.WithValue(w.session(session, false), activeCommit{}, 1)
	}
	first, _ := w.valueIn(in("a"), 1, "listingAndWorkspace", "t")
	require.Equal(t, 1057, first)
	reads := w.reads.Load()

	w.evidence = NewCacheDecision()
	same, res := w.valueIn(in("b"), 1, "listingAndWorkspace", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.Equal(t, 2, w.evidence.ReadStepsChecked, "the workspace, and the file that was read of it")
	require.Equal(t, reads, w.reads.Load())
	require.EqualValues(t, 1, w.listings.Load())
}

// A function that returned its commit, or what holds it, is answered at that commit alone.
func TestAFunctionThatReturnedItsCommitIsAnsweredAtThatCommit(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.evidence = NewCacheDecision()
	call := func(session string, commit int) (int, bool) {
		t.Helper()
		res, err := w.callWith(w.session(session, false), commit, "commitAtHead", "t")
		require.NoError(t, err)
		return res.Unwrap().(*cacheTestObject).Value, res.HitCache()
	}
	commit, _ := call("a", 1)
	require.Equal(t, 1, commit)
	require.Equal(t, ReadUnrecordedReturnedCommitValue, w.evidence.ReadUnrecorded)
	require.True(t, w.evidence.ReuseRecorded || w.evidence.CallReads != "")
	w.evidence = nil

	commit, hit := call("b", 1)
	require.True(t, hit)
	require.Equal(t, 1, commit)
	commit, hit = call("c", 2)
	require.False(t, hit)
	require.Equal(t, 2, commit)
	w.head.Store(4)
	_, hit = call("d", 1)
	require.False(t, hit)
	require.EqualValues(t, 3, w.fns.Load())
}

// Reads that a function made at once are made again at once, and waited for as long as the
// slowest of them: after the read that came back before the function made them, and not at
// all where that one gets another answer.
func TestReadsThatWereMadeAtOnceAreMadeAgainAtOnce(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)

	made := w.gate("fetch", filesTogether)
	first, _ := w.valueIn(w.session("a", false), 1, "versionFilesTogether", "t")
	require.Equal(t, 1000+30+40+50, first)
	require.True(t, made.met())
	plans, _ := w.plans(digest.FromString("versionFilesTogether"))
	require.Len(t, plans, 1)
	var fields []string
	var withPrevious []bool
	for _, step := range plans[0].Steps {
		fields, withPrevious = append(fields, step.Field), append(withPrevious, step.WithPrevious)
	}
	require.Equal(t, []string{"head", "fetch", "fetch", "fetch"}, fields)
	require.Equal(t, []bool{false, false, true, true}, withPrevious)

	again := w.gate("fetch", filesTogether)
	same, res := w.valueIn(w.session("b", false), 1, "versionFilesTogether", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.True(t, again.met())
	require.EqualValues(t, filesTogether, w.replayFetches.Load())
	require.EqualValues(t, 1, w.clientsOpened.Load(), "one client makes them all")
	require.EqualValues(t, 1, w.clientsEnded.Load())

	w.head.Store(4)
	moved, _ := w.valueIn(w.session("c", false), 1, "versionFilesTogether", "t")
	require.Equal(t, 2000+40+50+60, moved)
	require.EqualValues(t, filesTogether, w.replayFetches.Load(), "the files of the old head were not asked for")
}

// Where one of the reads that are made again at once fails, the others are stopped, and the
// function runs.
func TestAReadThatFailsStopsThoseThatAreMadeAgainWithIt(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(3)
	w.gate("fetch", filesTogether)
	first, _ := w.valueIn(w.session("a", false), 1, "versionFilesTogether", "t")
	require.Equal(t, 1000+30+40+50, first)

	again := w.gate("fetch", filesTogether)
	stopped := make(chan bool, filesTogether-1)
	w.fetching = func(ctx context.Context, n int) error {
		switch {
		case ctx.Value(replayClient{}) == nil:
			return nil
		case n == 4:
			return errors.New("the file can't be read")
		}
		select {
		case <-ctx.Done():
			stopped <- true
			return context.Cause(ctx)
		case <-time.After(gateWait):
			stopped <- false
			return errors.New("nothing stopped the read")
		}
	}
	ran, res := w.valueIn(w.session("b", false), 1, "versionFilesTogether", "t")
	require.Equal(t, 2000+30+40+50, ran)
	require.False(t, res.HitCache())
	require.True(t, again.met())
	late := time.After(gateWait)
	for range filesTogether - 1 {
		select {
		case was := <-stopped:
			require.True(t, was, "the read was stopped")
		case <-late:
			t.Fatal("the read was not made again")
		}
	}
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// A step that fails ends the replay, since no other plan can be the function's, and one that
// was only stopped, or that found no answer, doesn't.
func TestAReplayIsOverOnceAStepFailsByItself(t *testing.T) {
	t.Parallel()
	replay := &planReplay{call: &ReadPlanCall{}}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	replay.failed(stopped, stopped.Err())
	replay.failed(t.Context(), fmt.Errorf("the step: %w", ErrReadVerifyMiss))
	require.False(t, replay.isOver())
	replay.failed(t.Context(), errors.New("the remote is down"))
	require.True(t, replay.isOver())
}

// A plan keeps no URL with a credential in it: a password, or a user of anything but SSH,
// which can be a token. The function that names a remote by one runs in each session,
// whether the URL is of the call that reads the remote or of the one that made a handle to
// it, which can be there from before.
func TestAPlanKeepsNoCredentialOfAURL(t *testing.T) {
	t.Parallel()
	for url, kept := range map[string]bool{
		"https://host.invalid/repository":                true,
		"https://host.invalid/user@example/repository":   true,
		"ssh://git@host.invalid/repository":              true,
		"git@host.invalid:repository":                    true,
		"https://token@host.invalid/repository":          false,
		"https://user:secret@host.invalid/repository#v1": false,
		"ssh://git:secret@host.invalid/repository":       false,
	} {
		for _, field := range []string{"versionAt", "versionOf"} {
			t.Run(field+" "+url, func(t *testing.T) {
				t.Parallel()
				w := newRemoteWorld(t)
				w.head.Store(1)
				w.url = url
				_, err := w.srv.Root().Select(w.session("a", false), w.srv, Selector{Field: "remoteAt", Args: []NamedInput{{Name: "url", Value: NewString(url)}}})
				require.NoError(t, err)

				w.evidence = NewCacheDecision()
				first, _ := w.valueIn(w.session("b", false), 1, field, "t")
				require.Equal(t, kept, w.evidence.ReadUnrecorded == "", w.evidence.ReadUnrecorded)
				plans, _ := w.plans(digest.FromString(field))
				require.Equal(t, kept, len(plans) == 1)

				w.evidence = nil
				again, res := w.valueIn(w.session("c", false), 1, field, "t")
				require.Equal(t, kept, res.HitCache())
				require.Equal(t, kept, first == again)
			})
		}
	}
}

// Where a read of a plan fails, the function runs, and no other plan makes the read
// once more before it does.
func TestAReadThatFailsAsItIsMadeAgainIsMadeOnce(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	for i, head := range []int32{1, 2} {
		w.head.Store(head)
		w.valueIn(w.session(string(rune('a'+i)), false), 1, "evenFiles", "t")
	}
	plans, _ := w.plans(digest.FromString("evenFiles"))
	require.Len(t, plans, 2, "a head that is even leads to one more read")
	replayed := w.replayHeads.Load()

	w.down.Store(true)
	_, err := w.callWith(w.session("c", false), 1, "evenFiles", "t")
	require.ErrorContains(t, err, "the remote is down")
	require.EqualValues(t, 3, w.fns.Load(), "the function ran, and says what is wrong")
	require.Equal(t, replayed+1, w.replayHeads.Load())
	require.Equal(t, w.clientsOpened.Load(), w.clientsEnded.Load())
}

// The handle that a read goes through is made again when the cache has lost it, since
// it is made of nothing but calls that a plan may make.
func TestAReadIsMadeAgainThroughAHandleTheCacheHasLost(t *testing.T) {
	t.Parallel()
	w := newRemoteWorld(t)
	w.head.Store(1)
	first, _ := w.valueIn(w.session("a", false), 1, "version", "t")

	repo, err := w.srv.Root().Select(w.ctx, w.srv, Selector{Field: "remote"})
	require.NoError(t, err)
	require.True(t, repo.HitCache())
	mergeTestExpire(w.c, repo.cacheSharedResult())

	same, res := w.valueIn(w.session("b", false), 1, "version", "t")
	require.Equal(t, first, same)
	require.True(t, res.HitCache())
	require.EqualValues(t, 2, w.repos.Load(), "the handle was made again")
	require.EqualValues(t, 1, w.fns.Load())
}

// The plans of one call run no more steps than a bound, whatever they hold.
func TestAReplayRunsABoundedNumberOfSteps(t *testing.T) {
	t.Parallel()
	replay := &planReplay{call: &ReadPlanCall{}}
	for range maxRepeatedSteps {
		_, err := replay.repeat(t.Context())
		require.NoError(t, err)
	}
	require.False(t, replay.isOver())
	_, err := replay.repeat(t.Context())
	require.Error(t, err)
	require.True(t, replay.isOver())
}
