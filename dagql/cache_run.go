package dagql

// A run is one execution of an entry's operation: the process, pull or copy
// that wrote its value. An engine keeps no runs and sends none. The remote cache
// names, for each record it stores, the run that made it, and keeps whether that
// run ran the step: a record it learns from an engine's call row declares its
// parts pending, since the call returns its lazy result before the step runs, and
// is a recipe until the engine runs it.

// RunName names a run by the entry that made it, in the engine cache that ran
// the work: that cache, the entry's number there, and the entry's replacement
// count there.
type RunName struct {
	Cache        CacheID `json:"cache"`
	Number       uint64  `json:"number"`
	Replacements uint64  `json:"replacements,omitempty"`
}

// RunRan says how a store learned that the run which made a record ran its step.
type RunRan uint8

const (
	// RunNotRan: the run isn't known to have run it.
	RunNotRan RunRan = iota
	// RunRanAtMerge: the run's copy had already run its value when the merge
	// installed the record.
	RunRanAtMerge
	// RunRanByProof: the record proves a part besides its metadata complete
	// itself, and no copy's reports had said the run ran when the merge
	// installed it.
	RunRanByProof
	// RunRanByCall: a call row of the run's copy said it executed or joined the
	// call and reported a part besides its metadata complete, after the merge
	// installed the record.
	RunRanByCall
	// RunRanByEvaluation: a lazy row of the run's copy reported a part
	// besides its metadata complete, and the row didn't install it from a
	// Cloud offer, after the merge installed the record.
	RunRanByEvaluation
)

// ServedRun is the run a sent row's record named when its bundle was built, and
// how the store had learned that it ran its step. The zero value is of a record
// that named none: the run of a copy of it isn't known, and no other run is
// taken for it.
type ServedRun struct {
	run   RunName
	ran   RunRan
	known bool
}

// Run returns the run, and how the store had learned that it ran its step, or false if
// the record named none.
func (r ServedRun) Run() (run RunName, ran RunRan, known bool) { return r.run, r.ran, r.known }

// SetServed notes which run the stored record of a value names, for SentBundle.Served.
// Without it, the record names none.
func (v *TransferredValue) SetServed(run RunName, ran RunRan) {
	v.served = &ServedRun{run: run, ran: ran, known: true}
}
