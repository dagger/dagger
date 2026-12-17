package core

import (
	"strings"

	"github.com/dagger/testctx"
)

// TEMPORARY: Bitbucket deactivated the dagger-modules workspace for inactivity
// on 2026-12-08, so its private-modules-test repository is unreachable. Remove
// this helper and its callers once the workspace is reactivated or replaced.
func skipBitbucketWorkspaceDeactivated(t *testctx.T, repoRef string) {
	t.Helper()
	if strings.Contains(repoRef, "bitbucket.org") {
		t.Skip("TEMPORARY: Bitbucket workspace dagger-modules is deactivated")
	}
}
