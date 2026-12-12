//go:build linux
// +build linux

package snapshots

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	ctdsnapshots "github.com/containerd/containerd/v2/core/snapshots"
	containerdfs "github.com/containerd/continuity/fs"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/client"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	fscopy "github.com/dagger/dagger/internal/fsutil/copy"
)

// accountDatabases are the files a named chown of a file reads from the
// filesystem the file is in.
var accountDatabases = []string{"/etc/passwd", "/etc/group"}

// exportFileLabelPrefix starts the label a snapshot carries for each path
// whose file ExportFileChain has copied out of it. Its value is the ID of
// the snapshot holding the copy.
const exportFileLabelPrefix = "dagger.io/export.file."

// exportFileLabel is the label of the copy of the file at filePath, a path
// cleaned as ExportFileChain cleans it. It names the path by its digest,
// which a label's key length does not limit.
func exportFileLabel(filePath string) string {
	sum := sha256.Sum256([]byte(filePath))
	return exportFileLabelPrefix + hex.EncodeToString(sum[:])
}

// ExportFileChain exports the file at filePath in sr's filesystem as a chain
// of its own: one layer holding the file, under parents with the source's
// metadata, plus the account databases a named chown of the file reads. A
// File is its content, so the rest of the filesystem it was taken from stays
// behind. A path through a symlink, or to anything but a regular file,
// exports sr's whole chain.
//
// The chain depends on sr's snapshot and the path alone, because a snapshot
// is immutable. The first export copies the file into a snapshot of its own
// and labels sr's snapshot with it (exportFileLabel). A later export of the
// same file, from this or another result that holds the same snapshot,
// exports that copy, which already has its blob, instead of copying and
// compressing the file again. Nothing holds the copy once the exports that
// use it are done, so a copy that garbage collection has removed is a miss,
// and the export copies the file again.
func (sr *immutableRef) ExportFileChain(ctx context.Context, refCfg config.RefConfig, filePath string) (_ *ExportChain, rerr error) {
	if sr == nil {
		return &ExportChain{}, nil
	}
	filePath = path.Clean("/" + filePath)

	// One export at a time looks for the file's copy and makes it, so that
	// exports of the same file at once copy it once. The lock is let go as
	// soon as the copy is held, before its chain is exported.
	waitStart := time.Now()
	unlock, err := sr.cm.exportFileLocker.acquire(ctx, sr.SnapshotID()+"\x00"+filePath)
	locked := time.Now()
	wcprof.RecordWaitAt(ctx, "snapshots.exportFile", wcprof.WaitReasonLock, waitStart, locked)
	if err != nil {
		return nil, err
	}
	lockWait := locked.Sub(waitStart)
	unlock = sync.OnceFunc(unlock)
	defer unlock()

	copied, err := sr.recordedFileCopy(ctx, filePath)
	if err != nil {
		return nil, err
	}
	if copied != nil {
		unlock()
		defer func() { rerr = stderrors.Join(rerr, copied.Release(context.WithoutCancel(ctx))) }()
		chain, err := copied.ExportChain(ctx, refCfg)
		if err != nil {
			return nil, err
		}
		chain.Stats.FilesReused++
		chain.Stats.LockWait += lockWait
		return chain, nil
	}

	srcRoot, _, releaseSrc, err := sr.MountShared(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseSrc()
	own, err := ownsItsContent(srcRoot, filePath)
	if err != nil {
		return nil, err
	}
	if !own {
		unlock()
		chain, err := sr.ExportChain(ctx, refCfg)
		if err != nil {
			return nil, err
		}
		chain.Stats.LockWait += lockWait
		return chain, nil
	}

	// The new snapshot is held by this pin until its chain's own pin holds
	// it, and by that until the chain is released.
	pin, ctx, err := sr.cm.newResourcePin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { rerr = stderrors.Join(rerr, pin.release(ctx)) }()
	mut, err := sr.cm.New(ctx, nil,
		WithRecordType(client.UsageRecordTypeRegular),
		WithDescription(fmt.Sprintf("file %s", filePath)))
	if err != nil {
		return nil, err
	}
	defer func() {
		if mut != nil {
			rerr = stderrors.Join(rerr, mut.Release(context.WithoutCancel(ctx)))
		}
	}()
	mounted, err := mut.Mount(ctx, false)
	if err != nil {
		return nil, err
	}
	mounter := LocalMounter(mounted)
	dstRoot, err := mounter.Mount()
	if err != nil {
		return nil, err
	}
	err = copyOwnContent(ctx, srcRoot, dstRoot, filePath)
	if unmountErr := mounter.Unmount(); err == nil {
		err = unmountErr
	}
	if err != nil {
		return nil, err
	}
	committed, err := mut.Commit(ctx)
	if err != nil {
		return nil, err
	}
	mut = nil
	defer func() { rerr = stderrors.Join(rerr, committed.Release(context.WithoutCancel(ctx))) }()
	// A copy that cannot be recorded is exported once, and copied again by
	// the next export.
	if err := sr.recordFileCopy(ctx, filePath, committed.SnapshotID()); err != nil {
		bklog.G(ctx).WithError(err).WithField("snapshot", sr.SnapshotID()).
			Warn("failed to record the copy of an exported file; later exports of it copy it again")
	}
	unlock()
	chain, err := committed.ExportChain(ctx, refCfg)
	if err != nil {
		return nil, err
	}
	chain.Stats.FilesBuilt++
	chain.Stats.LockWait += lockWait
	return chain, nil
}

// recordFileCopy labels sr's snapshot with the snapshot that holds the copy
// of the file at filePath, in place of any copy it named before.
func (sr *immutableRef) recordFileCopy(ctx context.Context, filePath, copyID string) error {
	label := exportFileLabel(filePath)
	_, err := sr.cm.Snapshotter.Update(ctx, ctdsnapshots.Info{
		Name:   sr.SnapshotID(),
		Labels: map[string]string{label: copyID},
	}, "labels."+label)
	return err
}

// recordedFileCopy opens the copy of the file at filePath that an earlier
// export recorded on sr's snapshot, held by a pin of its own until the
// returned ref is released. It returns nil when there is none to reuse: none
// was recorded, or garbage collection has removed it, or it could not be
// read. Only a canceled ctx is an error, because a copy that cannot be reused
// is made again.
func (sr *immutableRef) recordedFileCopy(ctx context.Context, filePath string) (ImmutableRef, error) {
	log := bklog.G(ctx).WithField("snapshot", sr.SnapshotID()).WithField("path", filePath)
	info, err := sr.cm.Snapshotter.Stat(ctx, sr.SnapshotID())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.WithError(err).Warn("failed to read the recorded copy of an exported file; copying it again")
		return nil, nil
	}
	copyID := info.Labels[exportFileLabel(filePath)]
	if copyID == "" {
		return nil, nil
	}
	copied, err := sr.cm.PinSnapshot(ctx, copyID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stderrors.Is(err, errNotFound) || cerrdefs.IsNotFound(err) {
			log.WithField("copy", copyID).Info("the recorded copy of an exported file is gone; copying it again")
		} else {
			log.WithError(err).WithField("copy", copyID).Warn("failed to open the recorded copy of an exported file; copying it again")
		}
		return nil, nil
	}
	return copied, nil
}

// OwnFileSize reports the size of the file at filePath in the snapshot when
// the file travels as its own content, as ExportFileChain sends it: a regular
// file reached through directories only. own is false for any other path,
// whose export is the snapshot's whole chain.
func (cm *snapshotManager) OwnFileSize(ctx context.Context, snapshotID, filePath string) (size int64, own bool, rerr error) {
	opened, err := cm.GetBySnapshotID(ctx, snapshotID, NoUpdateLastUsed)
	if err != nil {
		return 0, false, err
	}
	defer func() { rerr = stderrors.Join(rerr, opened.Release(context.WithoutCancel(ctx))) }()
	root, _, release, err := opened.(*immutableRef).MountShared(ctx)
	if err != nil {
		return 0, false, err
	}
	defer release()
	filePath = path.Clean("/" + filePath)
	if own, err := ownsItsContent(root, filePath); err != nil || !own {
		return 0, false, err
	}
	info, err := os.Lstat(filepath.Join(root, filePath))
	if err != nil {
		return 0, false, err
	}
	return info.Size(), true, nil
}

// ownsItsContent reports whether the file at filePath under root can travel
// as its own content: a regular file reached through directories only.
func ownsItsContent(root, filePath string) (bool, error) {
	current := root
	parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return false, err
		}
		if i == len(parts)-1 {
			return info.Mode().IsRegular(), nil
		}
		if !info.IsDir() {
			return false, nil
		}
	}
	return false, nil
}

// copyOwnContent copies the file at filePath, and the account databases
// where the source has them, from srcRoot to the empty dstRoot. The
// directories it creates get the source's metadata, so the same file makes
// the same layer.
func copyOwnContent(ctx context.Context, srcRoot, dstRoot, filePath string) error {
	created := map[string]bool{}
	var dirs []string
	mkdirs := func(p string) error {
		var missing []string
		for dir := path.Dir(p); dir != "/" && !created[dir]; dir = path.Dir(dir) {
			missing = append(missing, dir)
		}
		for i := len(missing) - 1; i >= 0; i-- {
			if err := os.Mkdir(filepath.Join(dstRoot, missing[i]), 0o755); err != nil {
				return err
			}
			created[missing[i]] = true
			dirs = append(dirs, missing[i])
		}
		return nil
	}

	if err := mkdirs(filePath); err != nil {
		return err
	}
	if err := fscopy.Copy(ctx, srcRoot, filePath, dstRoot, filePath); err != nil {
		return err
	}
	// A named chown reads these through the filesystem's symlinks, so they
	// are copied from where those lead. Where one is a symlink or a hardlink
	// to the file itself, a later edit or rename of the file changes what a
	// named chown reads locally, but not in this copy.
	for _, db := range accountDatabases {
		if db == filePath {
			continue
		}
		resolved, err := containerdfs.RootPath(srcRoot, db)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolved)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		rel, err := filepath.Rel(srcRoot, resolved)
		if err != nil {
			return err
		}
		if err := mkdirs(db); err != nil {
			return err
		}
		if err := fscopy.Copy(ctx, srcRoot, "/"+filepath.ToSlash(rel), dstRoot, db); err != nil {
			return err
		}
	}

	// Children change their parent's times, so the deepest go first.
	for i := len(dirs) - 1; i >= 0; i-- {
		src, err := containerdfs.RootPath(srcRoot, dirs[i])
		if err != nil {
			return err
		}
		if err := copyDirMetadata(src, filepath.Join(dstRoot, dirs[i])); err != nil {
			return err
		}
	}
	return nil
}

// copyDirMetadata gives the directory dst src's owner, mode and modification
// time.
func copyDirMetadata(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		if err := os.Lchown(dst, int(stat.Uid), int(stat.Gid)); err != nil {
			return err
		}
	}
	if err := os.Chmod(dst, info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky)); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
