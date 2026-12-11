package cachevolumedir

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReadPinWaitsForNoStepAndSaysWhenItReadAMix(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}

	_, err := s.ReadPin(ident)
	require.ErrorIs(t, err, os.ErrNotExist, "there is no volume to read")

	use(t, s, ident, true, "f", 10)

	writer, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err)
	_, err = s.ReadPin(ident)
	require.ErrorIs(t, err, ErrBusy, "a step has it mounted for writing")
	writer.Release()

	read, err := s.ReadPin(ident)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(volumeDir(s.dir, ident), "fs"), read.Path())
	require.FileExists(t, filepath.Join(read.Path(), "f"))
	require.NoError(t, read.Check())

	// A step that mounts the volume for writing goes on at once, and the read
	// is then not of one state.
	acquired := make(chan *Pin, 1)
	go func() {
		pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
		if err == nil {
			acquired <- pin
		}
	}()
	var pin *Pin
	select {
	case pin = <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("a read pin made a step wait")
	}
	require.ErrorIs(t, read.Check(), ErrBusy, "the writer is there")
	pin.Release()
	require.ErrorIs(t, read.Check(), ErrBusy, "the writer came and went")
	read.Release()
	read.Release()
}

func TestReadPinKeepsTheVolumeFromCollection(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	use(t, s, ident, true, "f", 10)

	read, err := s.ReadPin(ident)
	require.NoError(t, err)
	report, err := s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.Empty(t, report.Removed)

	read.Release()
	report, err = s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)
	require.NoError(t, s.WaitRemovals(t.Context()))
	_, err = s.ReadPin(ident)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestReadPinOfAFreshVolumeLeavesItsFirstPinFirst(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	require.NoError(t, fill.Run(t.Context(), fillFiles(t, "state")))

	read, err := s.ReadPin(ident)
	require.NoError(t, err)
	read.Release()

	pin, err := s.Acquire(t.Context(), ident, false, emptyPopulate)
	require.NoError(t, err)
	defer pin.Release()
	require.True(t, pin.FirstPin())
	from, filled := pin.FilledFrom()
	require.True(t, filled)
	require.Equal(t, "run 1", from)
}

func TestTakeUsedReturnsWhatASessionWrote(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	a, b, c := Identity{Key: "a"}, Identity{Key: "b"}, Identity{Key: "c"}

	s.NoteUse("one", c, true, false)
	s.NoteUse("one", a, true, false)
	s.NoteUse("one", a, true, false)
	s.NoteUse("one", b, false, false) // read only
	s.NoteUse("two", b, true, false)

	require.Equal(t, []Identity{a, c}, s.TakeUsed("one"))
	require.Empty(t, s.TakeUsed("one"), "taken once")
	require.Equal(t, []Identity{b}, s.TakeUsed("two"))
	require.Empty(t, s.TakeUsed("nobody"))
}

func TestVolumeAServiceMountedWritableIsNeverTaken(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	db, plain := Identity{Key: "db"}, Identity{Key: "plain"}

	s.NoteUse("one", db, true, false)
	s.NoteUse("one", plain, true, false)
	s.NoteUse("two", db, true, true)
	require.Equal(t, []Identity{plain}, s.TakeUsed("one"), "another session's service made it one that is not taken")
	s.NoteUse("three", db, true, false)
	require.Empty(t, s.TakeUsed("three"), "it stays one for as long as the engine runs")

	// A service that only reads the volume does not mark it.
	s.NoteUse("four", plain, false, true)
	s.NoteUse("four", plain, true, false)
	require.Equal(t, []Identity{plain}, s.TakeUsed("four"))
}

func TestWriteStateReplacesAndRemoves(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	use(t, s, ident, true, "f", 10)

	_, err := s.ReadState(ident)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, s.WriteState(ident, []byte("first")))
	require.NoError(t, s.WriteState(ident, []byte("second")))
	state, err := s.ReadState(ident)
	require.NoError(t, err)
	require.Equal(t, "second", string(state))

	require.NoError(t, s.WriteState(ident, nil))
	_, err = s.ReadState(ident)
	require.ErrorIs(t, err, os.ErrNotExist, "no state: the next save is of the whole volume")
	require.NoError(t, s.WriteState(ident, nil), "removing what is not there is not an error")

	require.ErrorIs(t, s.WriteState(Identity{Key: "other"}, []byte("x")), os.ErrNotExist)
}

func TestNewScratchIsInTmpAndFreshEachTime(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	a, err := s.NewScratch()
	require.NoError(t, err)
	b, err := s.NewScratch()
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	require.Equal(t, filepath.Join(s.formDir, "tmp"), filepath.Dir(a))
	entries, err := os.ReadDir(a)
	require.NoError(t, err)
	require.Empty(t, entries)
}
