package dagql

import (
	"time"

	"github.com/dagger/dagger/engine/wcprof"
)

// readPieces is a read of the cache that holds egraphMu for reading in
// pieces, letting it go between them, so that a writer waits for one piece
// rather than the whole read.
type readPieces struct {
	c *Cache
	// kind is the kind of work the read is for, and read the hold of the
	// piece in progress: each piece is a hold of its own.
	kind wcprof.LockHolder
	read wcprof.ReadHold
	// A piece ends at the first step after it has held egraphMu for hold, or,
	// in a cache whose tests set readPieceSize, after size steps. steps counts
	// the read's steps, and yielded the times it let egraphMu go.
	hold    time.Duration
	size    int
	steps   int
	yielded int
	// locked is when the hold of the piece in progress began.
	locked time.Time
	// held is whether the read holds egraphMu: not between two pieces, so
	// that done, deferred by the read, lets go only of a hold it has, even
	// when the read ends there, as a test's failed check in
	// testReadPieceYielded ends its goroutine.
	held bool
}

// readInPiecesFor takes egraphMu for reading as kind of work, for a read in
// pieces each of which holds it for about hold: step after each step of the
// read, and done at its end. A piece ends at the first step after hold.
// A writer then waits for at most one piece, however long each step takes
// on a busy or slow machine, and under writers that always wait, the read
// still reads hold between two of their holds. A cache whose tests set
// readPieceSize reads in pieces of that many steps instead.
func (c *Cache) readInPiecesFor(kind wcprof.LockHolder, hold time.Duration) *readPieces {
	read := c.egraphMu.RLockAs(kind)
	return &readPieces{c: c, hold: hold, size: c.readPieceSize, kind: kind, read: read, locked: time.Now(), held: true}
}

// step counts a step of the read and, after each piece's last, lets egraphMu
// go and takes it again: the cache may have changed since the read's last step.
func (r *readPieces) step() {
	r.steps++
	if r.size > 0 {
		if r.steps%r.size != 0 {
			return
		}
	} else if time.Since(r.locked) < r.hold {
		return
	}
	r.yield()
}

// yield lets egraphMu go and takes it again, ending the piece in progress.
func (r *readPieces) yield() {
	r.without(nil)
}

// without lets egraphMu go, runs f, unless nil, with no lock held, and takes
// egraphMu again, ending the piece in progress: for the read's own work on
// what it has read, such as sorting it.
func (r *readPieces) without(f func()) {
	r.release()
	if f != nil {
		f()
	}
	if r.c.testReadPieceYielded != nil {
		r.c.testReadPieceYielded()
	}
	r.read = r.c.egraphMu.RLockAs(r.kind)
	r.held = true
	r.locked = time.Now()
	r.yielded++
}

// yields is how many times the read has let egraphMu go so far: a caller
// that holds a pointer across a stretch of the read compares it before and
// after, to know whether to read it again. A nil read never lets it go.
func (r *readPieces) yields() int {
	if r == nil {
		return 0
	}
	return r.yielded
}

// done ends the read, letting egraphMu go if it holds it.
func (r *readPieces) done() {
	if r.held {
		r.release()
	}
}

func (r *readPieces) release() {
	r.held = false
	r.read.Unlock()
}
