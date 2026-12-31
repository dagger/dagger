package core

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// A check whose inputs hold observed directories is reused as an exec over
// them is. Its run keeps with its result what its work read of each, and a
// later run that differs only in those directories takes the earlier one's
// pass, without running, when what was read holds in its own.

// checkObservation is what one run of a check's function observes. A nil one
// observes nothing.
type checkObservation struct {
	cache *dagql.Cache
	// call is the one that runs the check's function.
	call *dagql.ResultCall
	// key is the run's identity without the observed directories its inputs
	// hold.
	key digest.Digest
	// inputs are those, in the order the key stands in for them.
	inputs    []checkObservedInput
	collector *dagql.ObservedCollector
	services  dagql.ServicesMark
}

type checkObservedInput struct {
	dir    dagql.ObjectResult[*ObservedDirectory]
	source digest.Digest
}

// observeCheck returns what the run of a check function of mod under ctx
// observes: nil unless the objects given to it hold observed directories.
func observeCheck(ctx context.Context, mod dagql.ObjectResult[*Module]) (*checkObservation, error) {
	current := dagql.CurrentCall(ctx)
	if current == nil {
		return nil, nil
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	if sources, err := cache.ObservedInputs(ctx, current); err != nil || len(sources) == 0 {
		return nil, err
	}
	o, err := keyCheckRun(ctx, cache, mod, current)
	if err != nil || len(o.inputs) == 0 {
		return nil, err
	}
	o.call = current
	return o, nil
}

// keyCheckRun keys the call that runs a check function of mod without the
// observed directories its inputs hold. A @batch argument is no part of the
// call, so it is left out already.
func keyCheckRun(ctx context.Context, cache *dagql.Cache, mod dagql.ObjectResult[*Module], run *dagql.ResultCall) (*checkObservation, error) {
	o := &checkObservation{cache: cache}
	var err error
	o.key, err = cache.CallDigestReplacing(run, func(ref *dagql.ResultCallRef) (digest.Digest, bool, error) {
		return o.standIn(ctx, mod, ref)
	})
	if err != nil {
		return nil, err
	}
	return o, nil
}

// CompareCheckRuns reports whether running a would do what running b does,
// where the two differ only in what a check's run leaves out of its identity:
// @batch arguments, and observed directories where a run's record holds for
// both. It is false for checks that have neither, which the cache compares as
// they are. When it is false, read is what a run whose record holds for a's
// observed directories read of each of them, if one does, and nil if none
// could be used. An error comes with the read that was found before it.
func CompareCheckRuns(ctx context.Context, a, b dagql.AnyResult) (same bool, read []dagql.ObservedReads, _ error) {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return false, nil, err
	}
	var checks [2]*Check
	// Whether either has anything to leave out, before the work of keying.
	var leavesOut bool
	for i, res := range []dagql.AnyResult{a, b} {
		check, ok := dagql.UnwrapAs[*Check](res)
		if !ok || check.Receiver.Self() == nil {
			return false, nil, nil
		}
		fn, ok := check.Receiver.Self().TypeDef.FunctionByName(check.Function)
		if !ok {
			return false, nil, nil
		}
		checks[i] = check
		leavesOut = leavesOut || cache.DependsOnObserved(ctx, res) ||
			slices.ContainsFunc(fn.Args, func(arg dagql.ObjectResult[*FunctionArg]) bool { return arg.Self().Batch })
	}
	if !leavesOut {
		return false, nil, nil
	}
	var runs [2]*checkObservation
	for i, check := range checks {
		runCtx, srv, _, selector, err := check.runSelection(ctx)
		if err != nil {
			return false, nil, err
		}
		// The receiver's objects load from its module's server.
		runCtx = dagql.ContextWithServer(runCtx, srv)
		run, err := srv.SelectorCall(runCtx, check.Receiver, selector)
		if err != nil {
			return false, nil, err
		}
		runs[i], err = keyCheckRun(runCtx, cache, check.Receiver.Self().Module, run)
		if err != nil {
			return false, nil, err
		}
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return false, nil, err
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return false, nil, err
	}
	comparable := runs[0].key == runs[1].key && len(runs[0].inputs) == len(runs[1].inputs)
	if comparable && slices.EqualFunc(runs[0].inputs, runs[1].inputs, func(a, b checkObservedInput) bool {
		return a.source == b.source
	}) {
		return true, nil, nil
	}
	for _, candidate := range cache.ObservedCandidates(ctx, runs[0].key) {
		held, ok, err := runs[0].check(ctx, candidate.Record)
		if err != nil {
			return false, read, err
		}
		if !ok {
			continue
		}
		// Only a pass a run in this session could take counts, as such a run
		// reads what this session's resources let it.
		if _, ok, err = cache.LoadObserved(ctx, metadata.SessionID, srv, candidate); err != nil {
			return false, read, err
		} else if !ok {
			continue
		}
		if read == nil {
			read = held.Reads
		}
		if !comparable {
			break
		}
		// One record has to hold for both: two that each hold for one side say
		// nothing about the other.
		if _, ok, err = runs[1].check(ctx, candidate.Record); err != nil {
			return false, read, err
		} else if ok {
			return true, nil, nil
		}
	}
	return false, read, nil
}

// ObservedChanges lists the paths that differ between the observed directories
// the handles a and b load, which a client can't read of them: where read has
// every path a run read of a's, those of them it read, and otherwise all of
// them.
func ObservedChanges(ctx context.Context, srv *dagql.Server, a, b string, read []dagql.ObservedReads) ([]string, error) {
	var dirs [2]dagql.ObjectResult[*ObservedDirectory]
	for i, handle := range []string{a, b} {
		var id call.ID
		if err := id.Decode(handle); err != nil {
			return nil, err
		}
		res, err := srv.Load(ctx, &id)
		if err != nil {
			return nil, err
		}
		dir, ok := res.(dagql.ObjectResult[*ObservedDirectory])
		if !ok {
			return nil, fmt.Errorf("observed directory is a %T", res)
		}
		dirs[i] = dir
	}
	source, err := dirs[0].ContentPreferredDigest(ctx)
	if err != nil {
		return nil, err
	}
	before, err := dirs[0].Self().Directory.ID()
	if err != nil {
		return nil, err
	}
	changes := dagql.Selector{Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*Directory](before)}}}
	var all, touched []string
	i := slices.IndexFunc(read, func(reads dagql.ObservedReads) bool { return reads.Source == source && reads.Complete })
	for _, field := range []string{"addedPaths", "removedPaths", "modifiedPaths"} {
		var paths dagql.Array[dagql.String]
		if err := srv.Select(ctx, dirs[1].Self().Directory, &paths, changes, dagql.Selector{Field: field}); err != nil {
			return nil, fmt.Errorf("%s of observed directories: %w", field, err)
		}
		for _, p := range paths {
			all = append(all, string(p))
			if i < 0 {
				continue
			}
			// A listing sees an entry come, go or change its type.
			entry := field != "modifiedPaths"
			if !entry && !readsTouch(read[i], string(p), false) && readsTouch(read[i], string(p), true) {
				if entry, err = typeChanged(ctx, srv, dirs[0], dirs[1], string(p)); err != nil {
					return nil, err
				}
			}
			if readsTouch(read[i], string(p), entry) {
				touched = append(touched, string(p))
			}
		}
	}
	if i < 0 {
		return all, nil
	}
	return touched, nil
}

// typeChanged reports whether p, which both a and b have, is another kind of
// file in b than in a.
func typeChanged(ctx context.Context, srv *dagql.Server, a, b dagql.ObjectResult[*ObservedDirectory], p string) (bool, error) {
	var kinds [2]FileType
	for i, dir := range []dagql.ObjectResult[*ObservedDirectory]{a, b} {
		if err := srv.Select(ctx, dir.Self().Directory, &kinds[i],
			dagql.Selector{Field: "stat", Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.NewString(path.Clean(p))},
				{Name: "doNotFollowSymlinks", Value: dagql.NewBoolean(true)},
			}},
			dagql.Selector{Field: "fileType"},
		); err != nil {
			return false, fmt.Errorf("type of %s: %w", p, err)
		}
	}
	return kinds[0] != kinds[1], nil
}

// readsTouch reports whether a change of p is a change to what reads saw: p is
// an entry that came or went when entry is set.
func readsTouch(reads dagql.ObservedReads, p string, entry bool) bool {
	p = path.Clean(p)
	atOrUnder := func(read string) bool { return read == p || strings.HasPrefix(read, p+"/") }
	return slices.ContainsFunc(reads.Looked, atOrUnder) || slices.ContainsFunc(reads.Absent, atOrUnder) ||
		entry && slices.Contains(reads.Listed, path.Dir(p))
}

// standIn is the digest the key counts an input by, when that is not the
// input's own: an observed directory counts as add says, and an object of the
// module by its fields, with the same for those they hold.
func (o *checkObservation) standIn(ctx context.Context, mod dagql.ObjectResult[*Module], ref *dagql.ResultCallRef) (digest.Digest, bool, error) {
	if ref.ResultID == 0 {
		return "", false, nil
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return "", false, err
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return "", false, err
	}
	res, err := o.cache.LoadResultByResultID(ctx, metadata.SessionID, srv, ref.ResultID)
	if err != nil {
		return "", false, fmt.Errorf("load input %d: %w", ref.ResultID, err)
	}
	if dir, ok := res.(dagql.ObjectResult[*ObservedDirectory]); ok {
		standIn, err := o.add(ctx, dir)
		return standIn, true, err
	}
	if module, ok := dagql.UnwrapAs[*Module](res); ok {
		return o.codeWithoutCommit(ctx, mod, module)
	}
	obj, ok := dagql.UnwrapAs[*ModuleObject](res)
	if !ok {
		return "", false, nil
	}
	if own, err := isModuleObjectOf(ctx, obj, mod); err != nil || !own {
		return "", false, err
	}
	content := NewCollectedContent(new(dagql.HeldDigests))
	content.leaveOut = func(ctx context.Context, id *call.ID) (digest.Digest, error) {
		loaded, err := srv.Load(ctx, id)
		if err != nil {
			return "", fmt.Errorf("load observed directory: %w", err)
		}
		dir, ok := loaded.(dagql.ObjectResult[*ObservedDirectory])
		if !ok {
			return "", fmt.Errorf("observed directory is a %T", loaded)
		}
		return o.add(ctx, dir)
	}
	// The objects of the module count it by its code without the commit too.
	content.codeOf = func(ctx context.Context, module dagql.ObjectResult[*Module]) (digest.Digest, bool, error) {
		return o.codeWithoutCommit(ctx, mod, module.Self())
	}
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	if err := typ.CollectContent(ctx, res, content); err != nil {
		return "", false, fmt.Errorf("collect content: %w", err)
	}
	return content.Digest(), true, nil
}

// codeWithoutCommit is the digest the key counts the module of the run by, as the
// module itself and as the type of its objects, when the module was loaded at a
// commit: what its code does without the commit (ImplementationScope). It
// returns false for any other module, and for one that has no commit, which the
// key counts by its own digest. A record says what a run read of the observed
// directories it was given, and the commit changes none of that, so a record made
// by a run at one commit holds for a run at another where the directories hold
// the same files. The listing of the checks a commit affects loads the module
// from a directory, which has no commit, and finds the record of a run in a Git
// workspace by the same key.
//
// What the commit stood for in the key (Module._implementationScoped) is the
// tree beside the module's own files. A run that reads that tree through a call
// that marks it (dagql.MarkReadsContext), as serving a module of it and reading
// the module's Git ref do, has no record that a key finds.
func (o *checkObservation) codeWithoutCommit(ctx context.Context, mod dagql.ObjectResult[*Module], module *Module) (digest.Digest, bool, error) {
	if same, err := sameInstalledModule(ctx, module, mod.Self()); err != nil || !same {
		return "", false, err
	}
	scope, err := module.ImplementationScope(ctx)
	if err != nil {
		return "", false, fmt.Errorf("module implementation scope: %w", err)
	}
	if !scope.AtRevision() {
		return "", false, nil
	}
	dgst, err := scope.Digest(ctx, new(dagql.HeldDigests), false)
	if err != nil {
		return "", false, err
	}
	return dgst, true, nil
}

// observedStandIn is what the key counts an observed directory by: that there
// is one, and nothing of what it holds.
var observedStandIn = digest.FromString("observed directory")

// add takes dir as the next of the run's observed directories, and returns what
// the key counts it by.
func (o *checkObservation) add(ctx context.Context, dir dagql.ObjectResult[*ObservedDirectory]) (digest.Digest, error) {
	source, err := dir.ContentPreferredDigest(ctx)
	if err != nil {
		return "", fmt.Errorf("observed directory digest: %w", err)
	}
	o.inputs = append(o.inputs, checkObservedInput{dir: dir, source: source})
	return observedStandIn, nil
}

// reuse reports whether an earlier run's record holds in the run's observed
// directories, and gives the run's result that record. Whatever goes wrong
// leaves the check to run.
func (o *checkObservation) reuse(ctx context.Context) bool {
	if o == nil {
		return false
	}
	for _, candidate := range o.cache.ObservedCandidates(ctx, o.key) {
		taken, err := o.take(ctx, candidate)
		if err != nil {
			slog.WarnContext(ctx, "check can't reuse an observed pass", "result", candidate.ResultID, "error", err)
			continue
		}
		if taken {
			slog.DebugContext(ctx, "check reuses an observed pass", "result", candidate.ResultID)
			return true
		}
	}
	return false
}

func (o *checkObservation) take(ctx context.Context, candidate dagql.ObservedCandidate) (bool, error) {
	record, holds, err := o.check(ctx, candidate.Record)
	if err != nil || !holds {
		return false, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return false, err
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}
	// The pass is the run's own result, so only what binds the earlier one is
	// taken from it, and nothing makes the two calls one.
	prior, ok, err := o.cache.LoadObserved(ctx, metadata.SessionID, srv, candidate)
	if err != nil || !ok {
		return false, err
	}
	if err := dagql.RequireSessionResourcesOf(ctx, prior); err != nil {
		return false, err
	}
	dagql.ExpireBy(ctx, candidate.ExpiresAtUnix)
	if candidate.PersistDeclined {
		dagql.DeclinePersistence(ctx)
	}
	dagql.SetObservedRecord(ctx, record)
	return true, nil
}

// check reports whether what record's run read holds in this run's observed
// directories, and returns the record as it is of them.
func (o *checkObservation) check(ctx context.Context, record *dagql.ObservedRecord) (*dagql.ObservedRecord, bool, error) {
	if len(record.Reads) != len(o.inputs) {
		return nil, false, nil
	}
	out := &dagql.ObservedRecord{Key: o.key, Reads: slices.Clone(record.Reads), ReadsUnknown: record.ReadsUnknown}
	for i, input := range o.inputs {
		reads := &out.Reads[i]
		if reads.Mount != strconv.Itoa(i) {
			return nil, false, nil
		}
		if reads.Source == input.source {
			continue
		}
		if !reads.Complete {
			return nil, false, nil
		}
		// A directory nothing read is not looked at.
		if reads.Digest != "" {
			tree, err := input.tree(ctx)
			if err != nil {
				return nil, false, err
			}
			held, err := tree.digest(ctx, observedPaths(*reads))
			if err != nil || held != reads.Digest {
				return nil, false, err
			}
		}
		reads.Source = input.source
	}
	return out, true, nil
}

// tree evaluates the observed directory and returns its filesystem.
func (input checkObservedInput) tree(ctx context.Context) (observedTree, error) {
	dir := input.dir.Self().Directory
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return observedTree{}, err
	}
	if err := cache.Evaluate(ctx, dir); err != nil {
		return observedTree{}, fmt.Errorf("evaluate observed directory: %w", err)
	}
	ref, ok := dir.Self().Snapshot.Peek()
	if !ok || ref == nil {
		return observedTree{}, fmt.Errorf("observed directory has no snapshot")
	}
	selector, _ := dir.Self().Dir.Peek()
	return observedTree{ref: ref, selector: selector}, nil
}

// collect returns ctx for the check's function, collecting what its work is
// handed.
func (o *checkObservation) collect(ctx context.Context) (context.Context, error) {
	if o == nil {
		return ctx, nil
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	o.services = o.cache.MarkServices(metadata.SessionID)
	o.collector = dagql.NewObservedCollector(ctx, o.call)
	return dagql.WithObservedCollector(ctx, o.collector), nil
}

// release drops what the check's work collected.
func (o *checkObservation) release() {
	if o != nil {
		o.collector.Release()
	}
}

// record gives the result of a check that passed what its work read of its
// observed directories. One whose reads aren't known is compared in full.
func (o *checkObservation) record(ctx context.Context) {
	if o == nil {
		return
	}
	sources := make([]digest.Digest, 0, len(o.inputs))
	for _, input := range o.inputs {
		sources = append(sources, input.source)
	}
	slices.Sort(sources)
	collected, unknown, err := o.cache.CollectObservedReads(ctx, o.collector, slices.Compact(sources))
	if err != nil {
		slog.WarnContext(ctx, "check's reads are not recorded", "error", err)
		return
	}
	// A service may have told the check's function what it read itself.
	served := o.services.Overlapped()
	record := &dagql.ObservedRecord{Key: o.key, ReadsUnknown: unknown || served, ReadsContext: o.collector.ReadsContext()}
	for i, input := range o.inputs {
		j := slices.IndexFunc(collected, func(reads dagql.ObservedReads) bool { return reads.Source == input.source })
		reads := collected[j]
		if served {
			reads = dagql.ObservedReads{Source: input.source}
		}
		reads.Mount = strconv.Itoa(i)
		if reads.Complete && len(reads.Looked)+len(reads.Listed)+len(reads.Absent) > 0 {
			held, err := func() (digest.Digest, error) {
				tree, err := input.tree(ctx)
				if err != nil {
					return "", err
				}
				return tree.digest(ctx, observedPaths(reads))
			}()
			if err != nil {
				slog.WarnContext(ctx, "check's reads of a directory are not recorded", "error", err)
				reads = dagql.ObservedReads{Mount: reads.Mount, Source: reads.Source}
			}
			reads.Digest = held
		}
		record.Reads = append(record.Reads, reads)
	}
	dagql.SetObservedRecord(ctx, record)
}
