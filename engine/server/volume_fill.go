package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/volumecopy"
)

// volumeFiller fills the engine's cache volumes from the copies that the
// remote cache service sends, before a step mounts them. All its fills share
// one pool of connections, workers and memory (volumecopy.Pool), so several
// volumes take no more of them than one.
type volumeFiller struct {
	// ctx outlives each fill and ends them all. It ends with the
	// integration's context, or when abort cancels it, which the engine's
	// stop does before it waits for the exports.
	ctx      context.Context
	cancel   context.CancelCauseFunc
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
	// offered is every volume the service has offered copies of, by ID: the
	// service offers its volumes again when the engine reconnects, and a volume
	// counts once. started counts the fills begun.
	offered map[string]struct{}
	started int
	// downloaded is the bytes the fills read from the service's store, as each
	// read ends: a fill that fails or is cancelled has counted the reads that
	// finished.
	downloaded atomic.Int64
	// final is the counts as the stop line said them, for the engine.stop
	// event to say the same: a read that ends after a stop that ran out of
	// time counts in downloaded, and the stop line did not have it. Nil until
	// the stop.
	final     *telemetryattrs.EngineVolumeFills
	summarize sync.Once
}

func newVolumeFiller(ctx context.Context, store *cachevolumedir.Store, platform string, pool *volumecopy.Pool) *volumeFiller {
	ctx, cancel := context.WithCancelCause(ctx)
	return &volumeFiller{ctx: ctx, cancel: cancel, store: store, platform: platform, pool: pool, offered: map[string]struct{}{}}
}

// fill reserves each volume the copies are of, which a step that mounts it
// then waits for, and starts filling them, in the order of the first copy of
// each. It ignores a copy for another platform, and a volume that is there or is
// being created, and all of them once the filler has stopped. A volume's copies
// after its first are merged into it if the volume is mergeable, and are left
// out otherwise. It does not wait for the fills.
func (f *volumeFiller) fill(copies []protocol.VolumeCopy, get remotecache.VolumeGetter) {
	type volume struct {
		ident  cachevolumedir.Identity
		copies []protocol.VolumeCopy
	}
	var volumes []*volume
	byID := map[string]*volume{}
	for _, c := range copies {
		if c.Volume.Platform != f.platform {
			continue
		}
		ident := volumeIdentity(c.Volume)
		v := byID[ident.ID()]
		switch {
		case v == nil:
			v = &volume{ident: ident, copies: []protocol.VolumeCopy{c}}
			byID[ident.ID()] = v
			volumes = append(volumes, v)
		case v.ident.Mergeable:
			v.copies = append(v.copies, c)
		}
	}
	for _, v := range volumes {
		f.mu.Lock()
		if f.stopped {
			f.mu.Unlock()
			return
		}
		f.offered[v.ident.ID()] = struct{}{}
		reservation, ok := f.store.ReserveFill(v.ident, v.copies[0].From)
		if !ok {
			f.mu.Unlock()
			continue
		}
		f.started++
		f.fills.Add(1)
		f.mu.Unlock()
		go func() {
			defer f.fills.Done()
			f.run(reservation, v.ident, v.copies, get)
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
		Mergeable: name.Mergeable,
	}
}

// run fills one reserved volume from its copies, the first of which is its
// base, and logs how it went. A fill that fails is not an error of any step:
// the volume starts as it would have, empty.
func (f *volumeFiller) run(reservation *cachevolumedir.Fill, ident cachevolumedir.Identity, copies []protocol.VolumeCopy, get remotecache.VolumeGetter) {
	start := time.Now()
	from := copies[0].From
	var filled *volumecopy.Filled
	// The copies the fill reads: the first, and the others that can be.
	var used []protocol.VolumeCopy
	err := reservation.Run(f.ctx, func(ctx context.Context, fsDir string) ([]byte, error) {
		fetcher := copyFetcher{addresses: map[digest.Digest]dagql.BlobAddress{}, get: get, downloaded: &f.downloaded, fill: reservation}
		var lists [][]volumecopy.Object
		for i, c := range copies {
			objects := make([]volumecopy.Object, len(c.Objects))
			complete := len(c.Objects) > 0
			for j, o := range c.Objects {
				objects[j] = volumecopy.Object{Digest: o.Digest, Size: o.Size}
				complete = complete && o.Address != nil
			}
			if !complete {
				if i == 0 {
					return nil, errors.New("the copy has no objects, or no address for some of them")
				}
				slog.Warn("a copy of a cache volume has no objects, or no address for some of them; it is left out of its fill",
					"key", ident.Key, "namespace", ident.Namespace, "from", c.From)
				continue
			}
			for _, o := range c.Objects {
				if _, ok := fetcher.addresses[o.Digest]; !ok {
					fetcher.addresses[o.Digest] = *o.Address
				}
			}
			lists = append(lists, objects)
			used = append(used, c)
		}
		var err error
		filled, err = f.pool.FillMerged(ctx, fetcher, lists, fsDir)
		if err != nil {
			return nil, err
		}
		return filled.State.Marshal(), nil
	})
	took := time.Since(start)
	if err != nil {
		slog.Warn("filling a cache volume from the remote cache failed; it starts empty",
			"key", ident.Key, "namespace", ident.Namespace, "from", from, "copies", len(copies), "seconds", took.Seconds(), "error", err)
		return
	}
	for i, why := range filled.Unmerged {
		slog.Warn("a copy of a cache volume was left out of its fill",
			"key", ident.Key, "namespace", ident.Namespace, "from", used[i].From, "error", why)
	}
	args := []any{"key", ident.Key, "namespace", ident.Namespace, "from", from,
		"files", filled.Stats.Files, "entries", filled.Stats.Entries, "packs", filled.Stats.Packs,
		"downloadedBytes", filled.Stats.PackedBytes, "bytes", filled.Stats.RawBytes, "seconds", took.Seconds(),
		"manifestSeconds", filled.Stats.ManifestTime.Seconds(), "packsSeconds", filled.Stats.PacksTime.Seconds(),
		"finishSeconds", filled.Stats.FinishTime.Seconds(), "xattrErrors", filled.Stats.XattrErrors}
	if filled.Stats.Merged > 0 {
		var merged []string
		for i := 1; i < len(used); i++ {
			if _, left := filled.Unmerged[i]; !left {
				merged = append(merged, used[i].From)
			}
		}
		m := filled.Stats.Merge
		args = append(args, "merged", merged, "mergedFiles", m.Files, "mergedDirs", m.Dirs,
			"mergedSymlinks", m.Symlinks, "mergedLinks", m.Links, "mergeSkipped", m.Skipped)
	}
	slog.Info("filled a cache volume from the remote cache", args...)
}

// abort refuses later fills and cancels the fills in progress, with cause. It
// does not wait for them (stop does): a fill ends at the next file it would
// write.
func (f *volumeFiller) abort(cause error) {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	f.cancel(cause)
}

// stop refuses later fills, and returns once every fill has ended, or ctx
// does. The fills end when the filler's context does, which abort ends. It
// logs what the engine was offered and what it filled, once.
func (f *volumeFiller) stop(ctx context.Context) error {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	err := f.wait(ctx)
	f.summarize.Do(func() {
		f.mu.Lock()
		c := f.countsLocked()
		f.final = &c
		f.mu.Unlock()
		slog.Info("cache volume copies at the engine's stop",
			"offered", c.Offered, "unmounted", c.Unmounted, "started", c.Started,
			"downloadedBytes", c.DownloadedBytes, "unmountedBytes", c.UnmountedBytes)
	})
	return err
}

// counts is what the filler was offered and has filled so far, and after its
// stop, what the stop line said: the stop line and the engine.stop event say
// it. Offered counts the volumes the service sent copies of, each once.
// Started counts the fills begun, those of volumes that were there already
// excluded. Unmounted counts the fills that no step has mounted the volume of
// since, and UnmountedBytes the bytes they read (Store.UnmountedFills): a fill
// that failed leaves no volume to count. DownloadedBytes counts the bytes all
// the fills read, those that failed included, as each read ends.
func (f *volumeFiller) counts() telemetryattrs.EngineVolumeFills {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.final != nil {
		return *f.final
	}
	return f.countsLocked()
}

// countsLocked is the counts so far, f.mu held.
func (f *volumeFiller) countsLocked() telemetryattrs.EngineVolumeFills {
	unmounted := f.store.UnmountedFills()
	return telemetryattrs.EngineVolumeFills{
		Offered:         len(f.offered),
		Started:         f.started,
		Unmounted:       unmounted.Fills,
		UnmountedBytes:  unmounted.DownloadedBytes,
		DownloadedBytes: f.downloaded.Load(),
	}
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
	// downloaded counts the bytes of the reads that ended without an error, for
	// all the fills, and fill for the fill of this copy.
	downloaded *atomic.Int64
	fill       *cachevolumedir.Fill
}

func (f copyFetcher) Fetch(ctx context.Context, obj volumecopy.Object, off int64, p []byte) error {
	address, ok := f.addresses[obj.Digest]
	if !ok {
		return fmt.Errorf("the copy has no address for the object %s", obj.Digest)
	}
	if err := f.get(ctx, address, off, p); err != nil {
		return err
	}
	f.downloaded.Add(int64(len(p)))
	f.fill.AddDownloaded(int64(len(p)))
	return nil
}
