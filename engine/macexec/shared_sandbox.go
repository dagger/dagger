package macexec

import (
	"errors"
	"path"
	"regexp"

	"github.com/dagger/dagger/engine/session/mac"
)

var sharedLeaseID = regexp.MustCompile(`^[A-Z2-7]{26,64}$`)

// Apply the guest's write restrictions before Perl loads the workspace runner
// or any part of the command environment. Child processes inherit the profile.
const sharedWorkspaceProfile = `(version 1)
(allow default)
(deny file-write*)
(allow file-write* (subpath (param "WORKSPACE")) (subpath (param "LEASE")))
(allow file-write-create file-write-unlink (literal (param "PARENT")))
(allow file-write-data (literal "/dev/null"))
`

func sharedWorkspaceCommand(root, leaseID string, args []string) ([]string, error) {
	if !mac.ValidContainerRoot(root) || !sharedLeaseID.MatchString(leaseID) {
		return nil, errors.New("invalid paths for shared Mac command")
	}
	return append([]string{
		"/usr/bin/sandbox-exec",
		"-D", "WORKSPACE=" + root,
		"-D", "PARENT=" + path.Dir(root),
		"-D", "LEASE=/private/tmp/dagger-mac-" + leaseID,
		"-p", sharedWorkspaceProfile,
	}, args...), nil
}
