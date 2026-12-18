package cachevolumedir

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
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
	// downloaded is the bytes the fill has read (AddDownloaded).
	downloaded atomic.Int64
}

// filledVolume is the store's record of a volume it filled: what it was filled
// from, and the bytes the fill downloaded.
type filledVolume struct {
	from       string
	downloaded int64
}

// FillTotals is what UnmountedFills counts.
type FillTotals struct {
	// Fills is the fills of volumes that no pin has been taken on since, and
	// DownloadedBytes the bytes those fills downloaded.
	Fills           int
	DownloadedBytes int64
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

// AddDownloaded counts n more bytes that the fill read from where the copy is
// kept, those of a read that ended. A fill that ends in a volume carries them
// into the store's record of the volume, and a fill that fails leaves no
// volume and no record, so its bytes are in no total of the store.
func (f *Fill) AddDownloaded(n int64) {
	f.downloaded.Add(n)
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
		f.s.filled[f.ident.ID()] = filledVolume{from: f.from, downloaded: f.downloaded.Load()}
		f.s.addUnmountedLocked(1, f.downloaded.Load())
	})
}

// UnmountedFills counts the fills of this process that no pin was taken on, and
// the bytes they downloaded: the first pin of a filled volume takes its fill
// out of the totals, and a fill that failed leaves no volume and is not in
// them. A collection that removes a volume before a pin was taken on it leaves
// its fill in the totals, since the download was of no use. It does not wait
// for the store's mutex, so a move in progress does not hold it up.
func (s *Store) UnmountedFills() FillTotals {
	if t := s.unmounted.Load(); t != nil {
		return *t
	}
	return FillTotals{}
}

// addUnmountedLocked adds to the totals UnmountedFills reads, with s.mu held.
func (s *Store) addUnmountedLocked(fills int, downloaded int64) {
	var t FillTotals
	if current := s.unmounted.Load(); current != nil {
		t = *current
	}
	t.Fills += fills
	t.DownloadedBytes += downloaded
	s.unmounted.Store(&t)
}

// Cancel ends the reservation. A fill that has run has ended it already.
func (f *Fill) Cancel() {
	f.once.Do(func() {
		f.unlock()
		f.s.endAcquiring()
	})
}
