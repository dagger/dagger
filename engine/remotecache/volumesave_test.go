package remotecache

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// savedVolume is a copy of a manifest and two data objects, which have files,
// and an object shared with the copy before it, which has none.
type savedVolume struct {
	save     *VolumeSave
	done     chan error
	manifest digest.Digest
	data1    digest.Digest
	data2    digest.Digest
	old      digest.Digest
}

func newSavedVolume(t *testing.T) *savedVolume {
	t.Helper()
	dir := t.TempDir()
	v := &savedVolume{done: make(chan error, 2)}
	files := map[digest.Digest]string{}
	var objects []protocol.VolumeObject
	write := func(name, data string) digest.Digest {
		dgst := digest.FromString(data)
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
		files[dgst] = path
		objects = append(objects, protocol.VolumeObject{Digest: dgst, Size: int64(len(data))})
		return dgst
	}
	v.manifest = write("manifest", "the manifest")
	v.data1 = write("data1", "the first data")
	v.data2 = write("data2", "the second data")
	v.old = digest.FromString("an object of the copy before")
	objects = append(objects, protocol.VolumeObject{Digest: v.old, Size: 28})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	v.save = &VolumeSave{
		Copy:   protocol.VolumeCopy{Volume: protocol.VolumeName{Namespace: "ns", Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64"}, Objects: objects},
		Claims: []string{"claim-1", "claim-2"},
		Files:  files,
		Ctx:    ctx,
		Done:   func(err error) { v.done <- err },
	}
	return v
}

// puts records the PUTs of a session, by address.
type puts struct {
	mu   sync.Mutex
	data map[string]string
}

func (p *puts) put(_ context.Context, address string, body io.Reader, size int64) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.data == nil {
		p.data = map[string]string{}
	}
	p.data[address] = string(b)
	return nil
}

func (p *puts) get() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]string{}
	for k, v := range p.data {
		out[k] = v
	}
	return out
}

func serviceReply(t *testing.T, re uint64, typ protocol.Type, body any) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(1000, re, typ, body)
	require.NoError(t, err)
	return env
}

func (v *savedVolume) requireDoneOnce(t *testing.T) error {
	t.Helper()
	select {
	case err := <-v.done:
		select {
		case <-v.done:
			t.Fatal("the save ended twice")
		case <-time.After(50 * time.Millisecond):
		}
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the save did not end")
		return nil
	}
}

// The engine tells the service of a copy and uploads the objects the service
// asks for, from the files it wrote, and no others. It says the uploads ended.
func TestSaveVolumeUploadsWhatTheServiceAsksFor(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	var p puts
	s.cfg.put = sending(p.put)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	require.Equal(t, protocol.TypeSaveVolume, save.Type)
	req := decode[protocol.SaveVolume](t, save)
	require.Equal(t, v.save.Copy, req.Copy)
	require.Equal(t, []string{"claim-1", "claim-2"}, req.Claims)

	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{
		v.manifest: "put-manifest",
		v.data2:    "put-data2",
	}}))
	saved := conn.next(t)
	require.Equal(t, protocol.TypeSavedVolume, saved.Type)
	require.Equal(t, protocol.SavedVolume{Save: save.ID}, decode[protocol.SavedVolume](t, saved))
	require.Equal(t, map[string]string{"put-manifest": "the manifest", "put-data2": "the second data"}, p.get(),
		"the objects asked for, and not the others")
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.NoError(t, v.requireDoneOnce(t))
}

// A copy the service already has needs no upload, and the service is still told
// it is there.
func TestSaveVolumeOfACopyTheServiceHas(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	var p puts
	s.cfg.put = sending(p.put)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{}))
	saved := conn.next(t)
	require.Equal(t, protocol.SavedVolume{Save: save.ID}, decode[protocol.SavedVolume](t, saved))
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.NoError(t, v.requireDoneOnce(t))
	require.Empty(t, p.get())
}

func TestSaveVolumeTheServiceDeclines(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	var p puts
	s.cfg.put = sending(p.put)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{Declined: "no such claim"}))
	err := v.requireDoneOnce(t)
	var declined *VolumeDeclined
	require.ErrorAs(t, err, &declined)
	require.Equal(t, "no such claim", declined.Reason)
	conn.none(t)
	require.Empty(t, p.get())
}

func TestSaveVolumeTheServiceAnswersWithAnError(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeError, protocol.Error{Message: "store is down"}))
	require.ErrorContains(t, v.requireDoneOnce(t), "store is down")
	conn.none(t)
}

// An upload that fails ends the save with its error, tells the service so
// that it keeps nothing, and cuts the others off.
func TestSaveVolumeFailedUpload(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	entered, cutOff := make(chan struct{}), make(chan struct{})
	s.cfg.put = sending(func(ctx context.Context, address string, body io.Reader, size int64) error {
		if address == "put-manifest" {
			// Fails while the other upload is under way.
			<-entered
			return errors.New("the store refused: 403")
		}
		defer close(cutOff)
		close(entered)
		<-ctx.Done()
		return context.Cause(ctx)
	})
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{
		v.manifest: "put-manifest",
		v.data1:    "put-data1",
	}}))
	saved := conn.next(t)
	require.Equal(t, protocol.TypeSavedVolume, saved.Type)
	failed := decode[protocol.SavedVolume](t, saved)
	require.Equal(t, save.ID, failed.Save)
	require.Contains(t, failed.Failed, "403")
	select {
	case <-cutOff:
	case <-time.After(10 * time.Second):
		t.Fatal("the other upload was not cut off")
	}
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	err := v.requireDoneOnce(t)
	require.ErrorContains(t, err, "403")
	require.NotErrorIs(t, err, ErrVolumeObjectGone)
}

// A file that is not the object it was made as is not uploaded as it.
func TestSaveVolumeFileThatChanged(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	var p puts
	s.cfg.put = sending(p.put)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	require.NoError(t, os.WriteFile(v.save.Files[v.data1], []byte("the first DATA"), 0o644))
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{v.data1: "put-data1"}}))
	saved := conn.next(t)
	require.NotEmpty(t, decode[protocol.SavedVolume](t, saved).Failed)
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.Error(t, v.requireDoneOnce(t))
	require.Empty(t, p.get(), "nothing is stored under a digest it does not have")
}

// The service asking for an object the engine did not just write says that
// the copy before it is gone: nothing is uploaded, and the service is told.
func TestSaveVolumeObjectOfAnEarlierCopyIsGone(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	var p puts
	s.cfg.put = sending(p.put)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{
		v.manifest: "put-manifest",
		v.old:      "put-old",
	}}))
	saved := conn.next(t)
	require.NotEmpty(t, decode[protocol.SavedVolume](t, saved).Failed)
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.ErrorIs(t, v.requireDoneOnce(t), ErrVolumeObjectGone)
	require.Empty(t, p.get(), "the copy cannot be kept, so nothing is uploaded for it")
}

// A save the engine gives up before the service has answered its SaveVolume
// still tells the service, which holds the save until it hears how it ended.
func TestSaveVolumeGivenUpBeforeTheServiceAnswers(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	giveUp := errors.New("the engine gave up")
	ctx, cancel := context.WithCancelCause(t.Context())
	v.save.Ctx = ctx
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	cancel(giveUp)
	saved := conn.next(t)
	require.Equal(t, protocol.TypeSavedVolume, saved.Type)
	failed := decode[protocol.SavedVolume](t, saved)
	require.Equal(t, save.ID, failed.Save)
	require.Contains(t, failed.Failed, giveUp.Error())
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.ErrorIs(t, v.requireDoneOnce(t), giveUp)
}

// savedVolumeBlockedConn holds the first SavedVolume the engine writes until
// the context of the write ends, as a connection whose writer is busy does.
type savedVolumeBlockedConn struct {
	*recordingConn
	attempted chan struct{}
	blocked   atomic.Bool
}

func (c *savedVolumeBlockedConn) Write(ctx context.Context, msg protocol.Message) error {
	data, err := protocol.DecodeMessage(msg.Data, msg.Compressed, protocol.MaxMessageBytes)
	if err != nil {
		return err
	}
	var env protocol.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return err
	}
	if env.Type == protocol.TypeSavedVolume && c.blocked.CompareAndSwap(false, true) {
		close(c.attempted)
		<-ctx.Done()
		return context.Cause(ctx)
	}
	return c.recordingConn.Write(ctx, msg)
}

// A save given up after its uploads ended, while the engine's SavedVolume waits
// for the connection's writer, still tells the service.
func TestSaveVolumeGivenUpBeforeSavedVolumeIsWritten(t *testing.T) {
	adapter := newFakeAdapter()
	conn := &savedVolumeBlockedConn{recordingConn: newRecordingConn(), attempted: make(chan struct{})}
	s := newSession(t.Context(), conn, adapter, newSettings(Config{}))
	t.Cleanup(s.close)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	giveUp := errors.New("the engine gave up")
	ctx, cancel := context.WithCancelCause(t.Context())
	v.save.Ctx = ctx
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{}))
	select {
	case <-conn.attempted:
	case <-time.After(10 * time.Second):
		t.Fatal("the engine did not write SavedVolume")
	}
	cancel(giveUp)
	saved := conn.next(t)
	require.Equal(t, protocol.TypeSavedVolume, saved.Type)
	failed := decode[protocol.SavedVolume](t, saved)
	require.Equal(t, save.ID, failed.Save)
	require.Contains(t, failed.Failed, giveUp.Error(), "the SavedVolume the service gets says it failed")
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.ErrorIs(t, v.requireDoneOnce(t), giveUp)
}

// A save the engine gives up ends at once, whatever its uploads are doing, and
// tells the service, which then stops waiting for it.
func TestSaveVolumeGivenUp(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	started := make(chan struct{})
	s.cfg.put = sending(func(ctx context.Context, _ string, _ io.Reader, _ int64) error {
		close(started)
		<-ctx.Done()
		return context.Cause(ctx)
	})
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	giveUp := errors.New("the engine gave up")
	ctx, cancel := context.WithCancelCause(t.Context())
	v.save.Ctx = ctx
	adapter.volumeSaves <- v.save

	save := conn.next(t)
	s.dispatch(serviceReply(t, save.ID, protocol.TypeVolumeUploads, protocol.VolumeUploads{URLs: map[digest.Digest]string{v.manifest: "put-manifest"}}))
	<-started
	cancel(giveUp)
	saved := conn.next(t)
	require.Equal(t, protocol.TypeSavedVolume, saved.Type)
	require.Contains(t, decode[protocol.SavedVolume](t, saved).Failed, giveUp.Error())
	s.dispatch(serviceReply(t, saved.ID, protocol.TypeVolumeSaved, protocol.VolumeSaved{}))
	require.ErrorIs(t, v.requireDoneOnce(t), giveUp)
}

// A save waiting for the service's answer when the connection ends is ended.
func TestSaveVolumeConnectionEnds(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	s.go_(s.volumeSaves)
	v := newSavedVolume(t)
	adapter.volumeSaves <- v.save
	conn.next(t)
	s.cancel(errors.New("connection dropped"))
	require.ErrorContains(t, v.requireDoneOnce(t), "connection dropped")
}
