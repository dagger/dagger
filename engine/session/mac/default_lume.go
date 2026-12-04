package mac

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"runtime"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A stopped template with this reserved name opts a local Apple silicon
// machine into provisioning disposable Dagger guests without a config file.
const defaultLumeTemplate = "dagger-mac"

func resolveDefaultLume(ctx context.Context) (machine, error) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return machine{}, errNoPreparedDefaultMac
	}
	lume, err := exec.LookPath("lume")
	if errors.Is(err, exec.ErrNotFound) {
		return machine{}, errNoPreparedDefaultMac
	}
	if err != nil {
		return machine{}, err
	}
	output, err := run(ctx, nil, lume, "ls", "--format", "json")
	if err != nil {
		return machine{}, err
	}
	var vms []struct {
		vmState
		OS string `json:"os"`
	}
	if err := json.Unmarshal([]byte(output), &vms); err != nil {
		return machine{}, err
	}
	var found bool
	for _, vm := range vms {
		if vm.Name != defaultLumeTemplate {
			continue
		}
		if found || vm.OS != "macOS" || vm.Status != "stopped" || vm.SavedState {
			return machine{}, status.Error(codes.FailedPrecondition, "the default Lume template must be one stopped macOS VM named dagger-mac with no saved state")
		}
		found = true
	}
	if !found {
		return machine{}, errNoPreparedDefaultMac
	}
	return machine{
		OS: "macos", Provider: "lume", Arch: "arm64", Flavor: "default",
		Image: defaultLumeTemplate, User: "lume", HostKeyAlias: defaultLumeTemplate,
		AllowTerminal: true,
	}, nil
}
