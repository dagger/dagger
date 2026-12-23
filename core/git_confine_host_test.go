package core

import "github.com/dagger/dagger/util/gitutil/gitutiltest"

// The unit tests have no engine to make views, so the Git commands that the
// engine confines run on the host's git, in the directories they name. The
// integration tests run them in views.
func init() {
	testGitConfiner = gitutiltest.HostConfiner{}
}
