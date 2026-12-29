package dagql

import (
	"context"
	"fmt"
)

// StoredCallsResult is StoredCalls' answer: of the roots it was asked
// about, each list in the roots' order.
type StoredCallsResult struct {
	// Sent are the held roots a stored bundle sends a kept call on, the
	// root as the call's value.
	Sent []uint64
	// NotHeld are the roots the recipient doesn't hold: StoredCalls doesn't
	// answer for them.
	NotHeld []uint64
}

// StoredCalls answers what StoredBundle(roots, nowUnix, held) decides of the
// calls kept on each root the recipient holds, without building the
// bundle: whether it sends one (Sent). A caller may rely on that: for a held
// root, the answer is StoredBundle's at the moment StoredCalls reads the
// root.
//
// A bundle carries a held root as a held row, and decides the calls kept on
// it as it decides any entry's (storedBundleCallsLocked): it sends the call
// of each term the recipient's check made (HeldBy.Calls, Terms). StoredCalls
// decides each root alone. What else a bundle carries changes nothing of that
// but for a recipient with CallsSent: a bundle sends calls the recipient was
// sent when it carries an entry of an input's class that the recipient doesn't
// hold, and StoredCalls answers for a bundle that carries none.
//
// A root the cache has no entry for, or one it knows only through holdings,
// is in no list: a bundle carries nothing of it. A root the recipient
// doesn't hold is NotHeld: a bundle carries it in full and walks below it.
// StoredCalls doesn't answer for it: a caller that needs that answer builds
// the bundle.
//
// It refuses a recipient with Whole, whose bundle decides which entries go as
// held rows from what the rest of the bundle carries. Only a blob-backed
// cache answers. It reads under one hold of egraphMu for
// reading, which it lets go between two roots when another acquisition
// waits (giveWayLocked), so a writer waits for one root's answer, not the
// read.
func (c *Cache) StoredCalls(ctx context.Context, roots []uint64, nowUnix int64, held *HeldBy) (StoredCallsResult, error) {
	var out StoredCallsResult
	if !c.blobBacked {
		return out, fmt.Errorf("stored calls: the cache has no blob store")
	}
	if held != nil && held.Whole {
		return out, fmt.Errorf("stored calls: a recipient held whole is answered by a bundle's build alone")
	}
	if err := context.Cause(ctx); err != nil {
		return out, err
	}
	read := c.egraphMu.RLockAs(c.graphReader(ctx, workExport))
	defer read.Unlock()
	// The view of the recipient's terms keys them over the classes of one
	// hold (namedTerms): a union between two holds moves a class's root, so
	// each hold takes a view of its own.
	terms := newNamedTerms(held, nil)
	for i, number := range roots {
		c.storedCallsAnswerLocked(&out, held, terms, number, nowUnix)
		if c.testBatchAnswered != nil {
			c.testBatchAnswered(i)
		}
		if i+1 < len(roots) && c.egraphMu.Waiting() {
			c.giveWayLocked(&read)
			terms = newNamedTerms(held, nil)
		}
	}
	return out, nil
}

// storedCallsAnswerLocked adds StoredCalls' answer for the root numbered
// number to out. Requires egraphMu.
func (c *Cache) storedCallsAnswerLocked(out *StoredCallsResult, held *HeldBy, terms *namedTerms, number uint64, nowUnix int64) {
	res := c.resultsByID[sharedResultID(number)]
	if res == nil || res.noValueLocked() {
		return
	}
	if !held.heldLocked(res, nowUnix) {
		out.NotHeld = append(out.NotHeld, number)
		return
	}
	if c.storedCallsLocked(held, terms, res, nowUnix) {
		out.Sent = append(out.Sent, number)
	}
}

// storedCallsLocked is StoredCalls' answer for res, a root the recipient
// held holds: whether a bundle sends a call kept on it, as
// storedBundleCallsLocked decides it. Requires egraphMu.
func (c *Cache) storedCallsLocked(held *HeldBy, terms *namedTerms, res *sharedResult, nowUnix int64) bool {
	if len(res.keptCallsLocked()) == 0 {
		return false
	}
	if c.newCallsSent(held, nowUnix, nil).hadCallsLocked(terms, res) {
		return false
	}
	for _, group := range c.keptCallTermsLocked(res) {
		if len(c.sendableCallsLocked(held, terms, group)) > 0 {
			return true
		}
	}
	return false
}
