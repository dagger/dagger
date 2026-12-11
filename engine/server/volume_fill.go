package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/volumecopy"
)

// volumeFiller fills the engine's cache volumes from the copies that the
// remote cache service sends, before a step mounts them. All its fills share
// one pool of connections, workers and memory (volumecopy.Pool), so several
// volumes take no more of them than one.
type volumeFiller struct {
	// ctx outlives each fill and ends them all: it is the integration's.
	ctx      context.Context
	store    *cachevolumedir.Store
	platform string
	pool     *volumecopy.Pool
	// mu makes taking a fill, which reserves its volume and counts it in
	// fills, and stopping, which refuses later fills before it waits for the
	// ones counted, one step each: a fill that began after the wait would
	// leave a reservation that keeps the directory from being given up.
	mu      sync.Mutex
	stopped bool
	fills   sync.WaitGroup
}

func newVolumeFiller(ctx context.Context, store *cachevolumedir.Store, platform string, pool *volumecopy.Pool) *volumeFiller {
	return &volumeFiller{ctx: ctx, store: store, platform: platform, pool: pool}
}

// fill reserves each copy's volume, which a step that mounts it then waits
// for, and starts filling them, in the order of copies. It ignores a copy for
// another platform, and one of a volume that is there or is being created,
// and all of them once the filler has stopped. It does not wait for the fills.
func (f *volumeFiller) fill(copies []protocol.VolumeCopy, get remotecache.VolumeGetter) {
	for _, c := range copies {
		if c.Volume.Platform != f.platform {
			continue
		}
		ident := volumeIdentity(c.Volume)
		f.mu.Lock()
		if f.stopped {
			f.mu.Unlock()
			return
		}
		reservation, ok := f.store.ReserveFill(ident, c.From)
		if !ok {
			f.mu.Unlock()
			continue
		}
		f.fills.Add(1)
		f.mu.Unlock()
		go func() {
			defer f.fills.Done()
			f.run(reservation, ident, c, get)
		}()
	}
}

// volumeIdentity is the identity of the volume a copy is of in the cache volume
// directory: the platform is not part of it, since an engine has volumes of its
// own platform only.
func volumeIdentity(name protocol.VolumeName) cachevolumedir.Identity {
	return cachevolumedir.Identity{
		Namespace: name.Namespace,
		Key:       name.Key,
		Sharing:   name.Sharing,
		Owner:     name.Owner,
		Source:    name.Source,
	}
}

// run fills one reserved volume, and logs how it went. A fill that fails is
// not an error of any step: the volume starts as it would have, empty.
func (f *volumeFiller) run(reservation *cachevolumedir.Fill, ident cachevolumedir.Identity, c protocol.VolumeCopy, get remotecache.VolumeGetter) {
	start := time.Now()
	var filled *volumecopy.Filled
	err := reservation.Run(f.ctx, func(ctx context.Context, fsDir string) ([]byte, error) {
		objects := make([]volumecopy.Object, len(c.Objects))
		fetcher := copyFetcher{addresses: make(map[digest.Digest]dagql.BlobAddress, len(c.Objects)), get: get}
		for i, o := range c.Objects {
			if o.Address == nil {
				return nil, fmt.Errorf("the copy has no address for the object %s", o.Digest)
			}
			objects[i] = volumecopy.Object{Digest: o.Digest, Size: o.Size}
			fetcher.addresses[o.Digest] = *o.Address
		}
		var err error
		filled, err = f.pool.Fill(ctx, fetcher, objects, fsDir)
		if err != nil {
			return nil, err
		}
		return filled.State.Marshal(), nil
	})
	took := time.Since(start)
	if err != nil {
		slog.Warn("filling a cache volume from the remote cache failed; it starts empty",
			"key", ident.Key, "namespace", ident.Namespace, "from", c.From, "seconds", took.Seconds(), "error", err)
		return
	}
	slog.Info("filled a cache volume from the remote cache",
		"key", ident.Key, "namespace", ident.Namespace, "from", c.From,
		"files", filled.Stats.Files, "entries", filled.Stats.Entries, "packs", filled.Stats.Packs,
		"downloadedBytes", filled.Stats.PackedBytes, "bytes", filled.Stats.RawBytes, "seconds", took.Seconds(),
		"manifestSeconds", filled.Stats.ManifestTime.Seconds(), "packsSeconds", filled.Stats.PacksTime.Seconds(),
		"finishSeconds", filled.Stats.FinishTime.Seconds(), "xattrErrors", filled.Stats.XattrErrors)
}

// stop refuses later fills, and returns once every fill has ended, or ctx
// does. The fills end when the filler's context does.
func (f *volumeFiller) stop(ctx context.Context) error {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	return f.wait(ctx)
}

// wait returns once every fill has ended, or ctx does.
func (f *volumeFiller) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		f.fills.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// copyFetcher reads the objects of one copy from the addresses the service
// sent with it.
type copyFetcher struct {
	addresses map[digest.Digest]dagql.BlobAddress
	get       remotecache.VolumeGetter
}

func (f copyFetcher) Fetch(ctx context.Context, obj volumecopy.Object, off int64, p []byte) error {
	address, ok := f.addresses[obj.Digest]
	if !ok {
		return fmt.Errorf("the copy has no address for the object %s", obj.Digest)
	}
	return f.get(ctx, address, off, p)
}
