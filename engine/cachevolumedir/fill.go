package cachevolumedir

import (
	"context"
	"path/filepath"
	"sync"
)

// Fill is the right to create one volume from a copy that another engine
// saved. ReserveFill takes it, and with it the volume's creation: an Acquire of
// the volume waits for the fill to end, and its own wait ends when its context
// does, without ending the fill.
type Fill struct {
	s      *Store
	ident  Identity
	from   string
	unlock func()
	once   sync.Once
}

// ReserveFill reserves the creation of the volume, to fill it from a copy that
// from describes, for the trace of its first mount. It returns false, and
// reserves nothing, when the volume is there already, or is being created, or
// the store is closed: such a volume is not filled. It never waits. A
// reservation keeps the store from giving up its directory, so it must end in
// Run or Cancel.
func (s *Store) ReserveFill(ident Identity, from string) (*Fill, bool) {
	s.mu.Lock()
	if s.lock == nil {
		s.mu.Unlock()
		return nil, false
	}
	s.acquiring++
	s.mu.Unlock()

	id := ident.ID()
	unlock, ok := s.createMu.tryLock(id)
	if !ok {
		s.endAcquiring()
		return nil, false
	}
	if exists, err := pathExists(filepath.Join(s.volumeDir(id), fsName)); err != nil || exists {
		unlock()
		s.endAcquiring()
		return nil, false
	}
	return &Fill{s: s, ident: ident, from: from, unlock: unlock}, true
}

func (s *Store) endAcquiring() {
	s.mu.Lock()
	s.acquiring--
	s.mu.Unlock()
}

// Run creates the volume in a temporary directory and moves it in place when
// fill has filled it, then ends the reservation. fill gets the volume's
// empty contents directory, and returns the volume's copy state, which is
// kept next to its metadata (ReadState). A failed fill leaves no volume.
func (f *Fill) Run(ctx context.Context, fill func(ctx context.Context, fsDir string) (state []byte, err error)) error {
	defer f.Cancel()
	// Marked as filled as it appears, so that a collection that removes it
	// takes the mark with it, and a volume made after that is not taken for it.
	return f.s.createWith(ctx, f.ident, fill, func() {
		f.s.filled[f.ident.ID()] = f.from
	})
}

// UnmountedFills counts the volumes this process filled that no pin has been
// taken on since, which is what is left of the store's record of its fills:
// the first pin takes a volume's record, a fill that fails leaves no volume and
// so no record, and a collection takes the record of a volume it removes.
func (s *Store) UnmountedFills() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.filled)
}

// Cancel ends the reservation. A fill that has run has ended it already.
func (f *Fill) Cancel() {
	f.once.Do(func() {
		f.unlock()
		f.s.endAcquiring()
	})
}
