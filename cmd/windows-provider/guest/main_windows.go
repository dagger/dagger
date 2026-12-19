// Run one command in the guest. Pass the argument vector directly to Windows.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"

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
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	fmt.Print(base64.StdEncoding.EncodeToString(out))
	return nil
}
