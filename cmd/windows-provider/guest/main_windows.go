// Run one command in the guest. Pass the argument vector directly to Windows.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"

	"github.com/dagger/dagger/cmd/windows-provider/internal/capture"
	"golang.org/x/sys/windows"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return fmt.Errorf("expected plan and command index")
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	var plan struct {
		Commands []struct {
			Args   []string
			System bool
		}
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return err
	}
	i, err := strconv.Atoi(os.Args[2])
	if err != nil || i < 0 || i >= len(plan.Commands) {
		return fmt.Errorf("invalid command index")
	}
	step := plan.Commands[i]
	if len(step.Args) == 0 {
		return fmt.Errorf("missing executable")
	}
	sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	admin, err := windows.Token(0).IsMember(sid)
	if err != nil {
		return err
	}
	if admin != step.System {
		return fmt.Errorf("unexpected administrator privileges")
	}
	cmd := exec.Command(step.Args[0], step.Args[1:]...)
	stderr := capture.New(2048)
	cmd.Stderr = stderr
	last := i == len(plan.Commands)-1
	out := capture.New(capture.MaxOutput)
	if last {
		cmd.Stdout = out
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, stderr.String())
	}
	if out.Overflow {
		return fmt.Errorf("Windows command stdout exceeds 1 MiB")
	}
	if last {
		fmt.Print(base64.StdEncoding.EncodeToString(out.Bytes()))
	}
	return nil
}
