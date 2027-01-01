package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/core/mount"
	telemetry "github.com/dagger/otel-go"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/gitutil"
)

// mirroredCommit returns the commit object of sha from the repository's
// blobless mirror, or nil when the caller must read the commit as it would
// without that mirror: the mirror doesn't hold it, reading it failed, or the
// caller may not be served from it. Loading a Git workspace fetches its commit
// into that mirror, so reading it there saves fetching the commit's files into
// the full mirror. Nothing is fetched here.
//
// Every caller of a URL shares the mirror, so, as for a sparse tree's files,
// the object is returned only once listing the remote with this caller's
// credentials shows that it may read the repository. A session that resolved a
// ref of the repository has the listing already. It's asked for only for a
// commit the mirror holds, and with the mirror's lock released.
func (repo *RemoteGitRepository) mirroredCommit(ctx context.Context, sha string) []byte {
	logger := slog.SpanLogger(ctx, InstrumentationLibrary)
	raw, err := repo.readBloblessCommit(ctx, sha)
	if err != nil {
		logger.Warn("failed to read a commit from the blobless git mirror",
			"remote", repo.URL.RedactedRemote(), "commit", sha, "error", err)
		return nil
	}
	if raw == nil {
		return nil
	}
	if _, err := repo.Remote(dagql.WithoutWorldReads(ctx)); err != nil {
		logger.Debug("the remote did not list; not serving a commit from its blobless git mirror",
			"remote", repo.URL.RedactedRemote(), "error", err)
		return nil
	}
	return raw
}

// readBloblessCommit returns the commit object of sha if the repository's
// blobless mirror holds it, and nil if not. It neither fetches nor initializes
// the mirror, so it takes the mirror's lock itself: initRemote initializes an
// empty one.
func (repo *RemoteGitRepository) readBloblessCommit(ctx context.Context, sha string) (raw []byte, rerr error) {
	ctx, span := Tracer(ctx).Start(ctx, "read mirrored git commit", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)

	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	blobless, err := repo.withBloblessMirror(ctx, dag)
	if err != nil {
		return nil, err
	}

	lockKey := remoteGitLockPrefix + repo.URL.Remote() + remoteGitBloblessLockSuffix
	var profWait *wcprof.Wait
	if wcprof.Enabled(ctx) {
		profWait = wcprof.BeginWaitIdent(ctx, remoteGitLockPrefix+repo.URL.RedactedRemote(), wcprof.WaitReasonLock)
	}
	_, waitSpan := Tracer(ctx).Start(ctx, "waiting for git mirror lock: "+repo.URL.RedactedRemote(), telemetry.Internal())
	query.Locker().Lock(lockKey)
	waitSpan.End()
	profWait.End()
	defer query.Locker().Unlock(lockKey)

	if err := EnsureBackingSnapshot(ctx, blobless.Mirror); err != nil {
		return nil, err
	}
	snapshot, release, err := blobless.Mirror.Self().acquire(ctx, query)
	if err != nil {
		return nil, err
	}
	defer release()

	err = MountRef(ctx, snapshot, func(dir string, _ *mount.Mount) error {
		if _, err := os.Lstat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
			return nil // nothing was ever fetched into it
		} else if err != nil {
			return err
		}
		// The mirror is a partial clone, in which Git would fetch a commit it
		// lacks. A commit it lacks makes cat-file fail with no output.
		git := gitutil.NewEngineGitCLI(
			gitutil.WithGitDir(dir),
			gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
			gitutil.WithIgnoreError(),
		)
		out, err := git.Run(ctx, "cat-file", "commit", sha)
		if len(out) > 0 {
			raw = out
		}
		return err
	}, mountRefAsReadOnly)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
