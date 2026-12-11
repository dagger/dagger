package cachevolumedir

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// ErrBusy is returned by ReadPin when a step has the volume mounted for
// writing.
var ErrBusy = errors.New("cache volume is mounted for writing")

// A ReadPin keeps a volume from being collected while a save reads it. Unlike
// a Pin it never makes a step wait: a step that mounts the volume for writing
// meanwhile goes on, and Check then says that what the save read may be a mix
// of two states.
type ReadPin struct {
	s     *Store
	id    string
	path  string
	epoch uint64
	once  sync.Once
}

// ReadPin pins the volume for reading. It returns ErrBusy at once if a step has
// the volume mounted for writing, and an error that wraps fs.ErrNotExist if
// the volume is not in the directory.
func (s *Store) ReadPin(ident Identity) (*ReadPin, error) {
	id := ident.ID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return nil, fmt.Errorf("pin cache volume %q: %w", ident.Key, ErrClosed)
	}
	if exists, err := pathExists(filepath.Join(s.volumeDir(id), fsName)); err != nil {
		return nil, fmt.Errorf("stat cache volume %s: %w", id, err)
	} else if !exists {
		return nil, fmt.Errorf("pin cache volume %q: %w", ident.Key, fs.ErrNotExist)
	}
	st := s.pins[id]
	if st == nil {
		st = &pinState{}
		s.pins[id] = st
	}
	if st.writers > 0 {
		return nil, fmt.Errorf("pin cache volume %q: %w", ident.Key, ErrBusy)
	}
	st.count++
	return &ReadPin{s: s, id: id, path: filepath.Join(s.volumeDir(id), fsName), epoch: st.writeEpoch}, nil
}

// Path is the volume's contents directory.
func (r *ReadPin) Path() string {
	return r.path
}

// Check returns ErrBusy if a step has mounted the volume for writing since
// the pin was taken, even if it has released it: what was read is then not
// one state of the volume.
func (r *ReadPin) Check() error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if st := r.s.pins[r.id]; st != nil && (st.writers > 0 || st.writeEpoch != r.epoch) {
		return ErrBusy
	}
	return nil
}

// Release ends the pin. Only the first call counts.
func (r *ReadPin) Release() {
	r.once.Do(func() {
		r.s.mu.Lock()
		defer r.s.mu.Unlock()
		if st := r.s.pins[r.id]; st != nil {
			st.count--
		}
	})
}

// NoteUse records that a step of the session mounted the volume, for the
// session's save. Only a writable mount counts, and a writable mount by a
// service marks the volume as one that no save of this engine takes, for as
// long as the engine runs: a service such as a database keeps writing, and its
// files are not the files of a state.
func (s *Store) NoteUse(session string, ident Identity, writable, byService bool) {
	if !writable {
		return
	}
	id := ident.ID()
	s.mu.Lock()
	defer s.mu.Unlock()
	if byService {
		s.service[id] = struct{}{}
	}
	if s.used[session] == nil {
		s.used[session] = map[string]Identity{}
	}
	s.used[session][id] = ident
}

// TakeUsed returns the volumes the session mounted writable, except those a
// service has mounted writable on this engine, and forgets them, ordered by
// key.
func (s *Store) TakeUsed(session string) []Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	used := s.used[session]
	delete(s.used, session)
	var out []Identity
	for id, ident := range used {
		if _, service := s.service[id]; !service {
			out = append(out, ident)
		}
	}
	slices.SortFunc(out, func(a, b Identity) int {
		return cmp.Or(strings.Compare(a.Key, b.Key), strings.Compare(a.ID(), b.ID()))
	})
	return out
}

// NewScratch makes an empty directory for what a save writes, in the
// directory's tmp/, where a crash leaves it for the next owner to delete. The
// caller removes it.
func (s *Store) NewScratch() (string, error) {
	dir, err := os.MkdirTemp(filepath.Join(s.formDir, "tmp"), "save-")
	if err != nil {
		return "", fmt.Errorf("create a directory for a cache volume save: %w", err)
	}
	return dir, nil
}

// ReadState returns the copy state of a volume that was filled or saved, or an
// error that wraps fs.ErrNotExist when it has none.
func (s *Store) ReadState(ident Identity) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.volumeDir(ident.ID()), stateName))
}

// WriteState replaces the copy state of a volume that is in the directory,
// with a temporary file and a rename. A nil state removes it, so that the next
// save is of the whole volume. Saves of one volume end one after the other (the
// caller's), so two never write at once.
func (s *Store) WriteState(ident Identity, state []byte) error {
	dir := s.volumeDir(ident.ID())
	if exists, err := pathExists(filepath.Join(dir, fsName)); err != nil {
		return fmt.Errorf("write cache volume state: %w", err)
	} else if !exists {
		return fmt.Errorf("write cache volume state of %q: %w", ident.Key, fs.ErrNotExist)
	}
	path := filepath.Join(dir, stateName)
	var err error
	if state == nil {
		if err = os.Remove(path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		err = writeBytes(path, state)
	}
	if err != nil {
		return fmt.Errorf("write cache volume state of %q: %w", ident.Key, err)
	}
	return nil
}
