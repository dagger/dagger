// Run one command in the guest. Pass the argument vector directly to Windows.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/dagger/dagger/engine/session/windowsvm/workspace"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
		Export   bool `json:"export_workspace"`
		Commands []struct {
			Env     map[string]string
			Timeout int `json:"timeout_seconds"`
			Workdir string
			Overlay bool
			Args    []string
			System  bool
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
	root := filepath.Dir(os.Args[1])
	work := filepath.Join(root, "work")
	if step.Overlay {
		f, err := os.Open(filepath.Join(root, os.Args[2]+".tar"))
		if err != nil {
			return err
		}
		defer f.Close()
		if err := workspace.Extract(context.Background(), work, f); err != nil {
			return err
		}
	}
	if step.Workdir != "" {
		path, err := workspace.Path(".", step.Workdir)
		if err != nil {
			return err
		}
		wd := filepath.Join(work, filepath.FromSlash(path))
		if err := os.MkdirAll(wd, 0755); err != nil {
			return err
		}
		if err := os.Chdir(wd); err != nil {
			return err
		}
	}
	for k, v := range step.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return fmt.Errorf("invalid environment variable name")
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if step.Timeout == 0 {
		step.Timeout = 1800
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(step.Timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, step.Args[0], step.Args[1:]...)
	cmd.WaitDelay = 5 * time.Second
	stderr := capture.New(2048)
	cmd.Stderr = stderr
	last := i == len(plan.Commands)-1
	out := capture.New(capture.MaxOutput)
	if last {
		cmd.Stdout = out
	}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("Windows command timed out after %d seconds", step.Timeout)
		}
		return fmt.Errorf("%w: %s", err, stderr.String())
	}
	if out.Overflow {
		return fmt.Errorf("Windows command stdout exceeds 1 MiB")
	}
	if last {
		if plan.Export {
			f, err := os.OpenFile(filepath.Join(root, "result", "output.tar"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			err = workspace.Pack(context.Background(), work, f)
			if closeErr := f.Close(); err != nil {
				return err
			} else if closeErr != nil {
				return closeErr
			}
		}
		fmt.Print(base64.StdEncoding.EncodeToString(out.Bytes()))
	}
	return nil
}
