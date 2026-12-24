package remotecache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// volumeSavedGrace bounds how long a save that failed or was cut off waits for
// the service to take its SavedVolume. The service need not wait for uploads
// that will never arrive, but the engine does not wait for it either.
const volumeSavedGrace = 5 * time.Second

// VolumeSave is a copy of a cache volume that the engine made when a session
// ended, for the service to keep.
type VolumeSave struct {
	// Copy names the volume and lists every object of the copy, the manifest
	// first. The objects have no addresses.
	Copy protocol.VolumeCopy
	// Claims are the claims whose sessions used the volume.
	Claims []string
	// Files holds the file of each object the engine just wrote. An object
	// of the copy that is not here is one the copy shares with the copy before
	// it, which the service has or can't be asked for.
	Files map[digest.Digest]string
	// Ctx ends when the engine gives the save up.
	Ctx context.Context
	// Done is called once, when the save has ended: with nil when the service
	// holds the copy, and with why it does not otherwise (VolumeDeclined,
	// ErrVolumeObjectGone, or the failure).
	Done func(error)
}

// ErrVolumeObjectGone is the end of a save for which the service asked for an
// object that the engine did not write just now: an object of an earlier
// copy, which the service no longer has. The earlier copy can't be built on.
var ErrVolumeObjectGone = errors.New("the service lacks an object of an earlier copy")

// VolumeDeclined is the end of a save that the service did not want.
type VolumeDeclined struct {
	Reason string
}

func (d *VolumeDeclined) Error() string {
	return "the service did not keep the copy: " + d.Reason
}

// volumeSaves sends the copies the engine hands over (TakeVolumeSave), each in
// its own goroutine, until the connection ends.
func (s *session) volumeSaves() {
	for {
		job, err := s.adapter.TakeVolumeSave(s.ctx)
		if err != nil {
			return
		}
		s.go_(func() { s.saveVolume(job) })
	}
}

// saveVolume tells the service of one copy, uploads the objects it asks for,
// and tells it they are there. It ends the job once, however it ends.
func (s *session) saveVolume(job *VolumeSave) {
	ctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)
	stop := context.AfterFunc(job.Ctx, func() { cancel(context.Cause(job.Ctx)) })
	defer stop()

	start := time.Now()
	asked, uploaded, err := s.sendVolume(ctx, job)
	args := []any{"key", job.Copy.Volume.Key, "namespace", job.Copy.Volume.Namespace,
		"objects", len(job.Copy.Objects), "uploads", asked, "uploadedBytes", uploaded, "seconds", time.Since(start).Seconds()}
	var declined *VolumeDeclined
	switch {
	case err == nil:
		s.cfg.Logger.Info("remote cache: saved a cache volume", args...)
	case errors.As(err, &declined):
		s.cfg.Logger.Info("remote cache: the service did not keep a cache volume", append(args, "reason", declined.Reason)...)
	default:
		s.cfg.Logger.Warn("remote cache: saving a cache volume failed", append(args, "error", err)...)
	}
	job.Done(err)
}

// sendVolume does a save's exchange with the service, and returns how many
// uploads the service asked for and the bytes uploaded.
func (s *session) sendVolume(ctx context.Context, job *VolumeSave) (asked int, uploaded int64, _ error) {
	id := s.lastID.Add(1)
	reply, err := s.requestAs(ctx, id, protocol.TypeSaveVolume, protocol.SaveVolume{Copy: job.Copy, Claims: job.Claims})
	if err != nil {
		if ctx.Err() != nil && s.ctx.Err() == nil {
			// Given up while the service may hold the save, which it keeps
			// until the engine says how the uploads ended.
			s.tellSaveFailed(id, err)
		}
		return 0, 0, err
	}
	var uploads protocol.VolumeUploads
	if err := reply.Decode(&uploads); err != nil {
		return 0, 0, err
	}
	if uploads.Declined != "" {
		return 0, 0, &VolumeDeclined{Reason: uploads.Declined}
	}
	uploaded, failure := s.uploadVolumeObjects(ctx, job, uploads.URLs)
	if failure != nil {
		s.tellSaveFailed(id, failure)
		return len(uploads.URLs), uploaded, failure
	}
	if _, err := s.request(ctx, protocol.TypeSavedVolume, protocol.SavedVolume{Save: id}); err != nil {
		if ctx.Err() != nil && s.ctx.Err() == nil {
			// Given up before the service heard that the uploads ended, or
			// before it answered.
			s.tellSaveFailed(id, err)
		}
		return len(uploads.URLs), uploaded, err
	}
	return len(uploads.URLs), uploaded, nil
}

// tellSaveFailed tells the service that a save it holds did not end well, so
// that it lets go of the copy's objects and stops waiting for the save. The job
// may have been cut off, so it goes over the connection, within a grace.
func (s *session) tellSaveFailed(id uint64, failure error) {
	ctx, cancel := context.WithTimeout(s.ctx, volumeSavedGrace)
	defer cancel()
	_, _ = s.request(ctx, protocol.TypeSavedVolume, protocol.SavedVolume{Save: id, Failed: failure.Error()})
}

// uploadVolumeObjects PUTs the files of the objects the service asked for,
// within the upload slots all the uploads share. The first failure cuts the
// others off, since the service keeps the copy only if none failed. It
// fails before it uploads anything when the service asked for an object the
// engine has no file for.
func (s *session) uploadVolumeObjects(ctx context.Context, job *VolumeSave, urls map[digest.Digest]string) (int64, error) {
	var gone []digest.Digest
	asked := make([]digest.Digest, 0, len(urls))
	for dgst := range urls {
		asked = append(asked, dgst)
		if _, ok := job.Files[dgst]; !ok {
			gone = append(gone, dgst)
		}
	}
	if len(gone) > 0 {
		slices.Sort(gone)
		return 0, fmt.Errorf("%w: %s", ErrVolumeObjectGone, gone[0])
	}
	slices.Sort(asked)
	sizes := make(map[digest.Digest]int64, len(job.Copy.Objects))
	for _, o := range job.Copy.Objects {
		sizes[o.Digest] = o.Size
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		failure  error
		uploaded int64
	)
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if failure == nil {
			failure = err
			cancel(err)
		}
	}
	for _, dgst := range asked {
		taken := false
		select {
		case s.uploadSlots <- struct{}{}:
			taken = true
		case <-ctx.Done():
		}
		if !taken {
			// Cut off while it waited for a slot: the others are cut off too.
			fail(context.Cause(ctx))
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-s.uploadSlots }()
			if err := s.uploadVolumeObject(ctx, job.Files[dgst], dgst, sizes[dgst], urls[dgst]); err != nil {
				fail(fmt.Errorf("object %s: %w", dgst, err))
				return
			}
			mu.Lock()
			uploaded += sizes[dgst]
			mu.Unlock()
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	return uploaded, failure
}

// uploadVolumeObject PUTs one object's file, which must be the object's size
// and have its digest.
func (s *session) uploadVolumeObject(ctx context.Context, path string, dgst digest.Digest, size int64, address string) error {
	return s.cfg.put(ctx, address, func() (io.ReadCloser, int64, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, 0, err
		}
		info, err := f.Stat()
		if err == nil && info.Size() != size {
			err = fmt.Errorf("the file has %d bytes, the copy says %d", info.Size(), size)
		}
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return blobBody{newVerifiedBlob(f, dgst, size), f}, size, nil
	})
}
