//go:build darwin

package mac

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// bind decodes the fields of RunRequest from the pinned Buildbarn runner
// protocol. The engine submits commands over the administrator's REAPI
// connection. The lease marker rejects delayed requests from previous slots.
func (l *sharedWorkerLease) bind(b []byte) ([]byte, string, error) {
	args, err := sharedStrings(b, 1)
	if err != nil {
		return nil, "", err
	}
	if len(args) < 10 || args[0] != "/usr/bin/sandbox-exec" || args[1] != "-D" || args[3] != "-D" ||
		args[5] != "-D" || args[6] != "LEASE=/private/tmp/dagger-mac-"+l.id || args[7] != "-p" {
		return nil, "", status.Error(codes.PermissionDenied, "shared Mac runner requires the lease sandbox")
	}
	workspace, ok := strings.CutPrefix(args[2], "WORKSPACE=")
	if !ok || !ValidContainerRoot(workspace) || workspace != l.workspace || args[4] != "PARENT="+filepath.Dir(workspace) {
		return nil, "", status.Error(codes.PermissionDenied, "invalid shared Mac workspace sandbox")
	}
	entries, err := sharedBytesField(b, 2)
	if err != nil {
		return nil, "", err
	}
	var marker []string
	for _, entry := range entries {
		k, err := sharedStrings(entry, 1)
		if err != nil {
			return nil, "", err
		}
		if len(k) != 1 {
			return nil, "", status.Error(codes.InvalidArgument, "invalid shared Mac runner environment")
		}
		if k[0] != SharedWorkerLeaseEnv {
			continue
		}
		v, err := sharedStrings(entry, 2)
		if err != nil {
			return nil, "", err
		}
		if len(v) != 1 {
			return nil, "", status.Error(codes.InvalidArgument, "invalid shared Mac runner lease marker")
		}
		marker = append(marker, v[0])
	}
	if len(marker) != 1 || marker[0] != l.id {
		return nil, "", status.Error(codes.PermissionDenied, "shared Mac action does not match the runner lease")
	}
	workingDir, err := sharedStrings(b, 3)
	if err != nil {
		return nil, "", err
	}
	if len(workingDir) > 1 || (len(workingDir) == 1 && workingDir[0] != "" && !safeRunnerWorkingDirectory(workingDir[0])) {
		return nil, "", status.Error(codes.InvalidArgument, "invalid shared Mac runner working directory")
	}
	roots, err := sharedStrings(b, 6)
	if err != nil {
		return nil, "", err
	}
	if len(roots) != 1 {
		return nil, "", status.Error(codes.InvalidArgument, "missing shared Mac action directory")
	}
	name, ok := strings.CutSuffix(roots[0], "/root")
	if !ok || name == "" || strings.Trim(name, "0123456789") != "" {
		return nil, "", status.Error(codes.InvalidArgument, "invalid shared Mac action directory")
	}
	for field, suffix := range map[protowire.Number]string{4: "stdout", 5: "stderr", 7: "tmp", 8: "server_logs"} {
		value, err := sharedStrings(b, field)
		if err != nil {
			return nil, "", err
		}
		if len(value) != 1 || value[0] != name+"/"+suffix {
			return nil, "", status.Error(codes.InvalidArgument, "invalid shared Mac runner path")
		}
	}
	base := filepath.Join(l.buildDir(), name)
	newArgs := append([]string{args[0], "-D", "ACTION_BUILD=" + base}, args[1:]...)
	var result []byte
	for _, a := range newArgs {
		result = sharedAppendField(result, 1, []byte(a))
	}
	for len(b) > 0 {
		field, _, n := protowire.ConsumeField(b)
		if n < 0 {
			return nil, "", protowire.ParseError(n)
		}
		if field != 1 {
			result = append(result, b[:n]...)
		}
		b = b[n:]
	}
	return result, base, nil
}

func safeRunnerWorkingDirectory(dir string) bool {
	clean := path.Clean(dir)
	return !path.IsAbs(dir) && clean == dir && clean != ".." && !strings.HasPrefix(clean, "../")
}

func (l *sharedWorkerLease) prepareAction(base string) error {
	// The parent directory denies the lease user access until this setup
	// completes. The worker keeps ownership of the inputs and its cache.
	for _, part := range []string{"", "root", "tmp", "server_logs"} {
		dir := filepath.Join(base, part)
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Sys().(*syscall.Stat_t).Uid != 0 {
			return errors.New("shared Mac action directory is not owned by the worker")
		}
	}
	if err := os.Chmod(base, 0700); err != nil {
		return err
	}
	for _, part := range []string{"root", "tmp", "server_logs", ""} {
		if err := os.Chown(filepath.Join(base, part), l.uid, l.gid); err != nil {
			return err
		}
	}
	if err := os.Symlink(base, filepath.Join(l.dir, "live")); err != nil {
		return err
	}
	acl := exec.Command("/bin/chmod", "+a", "user:"+l.user+" allow list,search", l.buildDir())
	if out, err := acl.CombinedOutput(); err != nil {
		return fmt.Errorf("grant shared Mac action access: %w: %s", err, out)
	}
	l.grantedSearch = true
	return nil
}
