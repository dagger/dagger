package snapshots

import digest "github.com/opencontainers/go-digest"

// RewriteCallers is how many RewrittenLayer calls hold or wait for the
// rewrite of source as variant.
func RewriteCallers(manager SnapshotManager, source digest.Digest, variant string) int {
	locker := &manager.(*snapshotManager).rewriteLocker
	locker.mu.Lock()
	defer locker.mu.Unlock()
	if entry := locker.entries[rewriteKey(source, variant)]; entry != nil {
		return entry.users
	}
	return 0
}
