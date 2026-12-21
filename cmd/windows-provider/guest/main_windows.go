// Run one command in the guest. Pass the argument vector directly to Windows.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dagger/dagger/cmd/windows-provider/internal/capture"
	"github.com/dagger/dagger/engine/session/windowsvm/workspace"
	"golang.org/x/sys/windows"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "console" {
		return runConsole(os.Args[2:])
	}
	if len(os.Args) != 5 {
		return fmt.Errorf("expected plan and command index")
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	var step struct {
		NestedClientID string `json:"nested_client_id"`
		NestedToken    string `json:"nested_token"`
		Listeners      []listener
		Terminal       bool
		Env            map[string]string
		Timeout        int `json:"timeout_seconds"`
		Workdir        string
		Overlay        bool
		Args           []string
		System         bool
	}
	if err := json.Unmarshal(data, &step); err != nil {
		return err
	}
	i, err := strconv.Atoi(os.Args[2])
	if err != nil || i < 0 {
		return fmt.Errorf("invalid command index")
	}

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
	if step.NestedClientID != "" {
		step.Listeners = append(step.Listeners, listener{})
	}
	if len(step.Listeners) > 0 || step.Terminal {
		client, err := connectHost(ctx, step.Listeners)
		if err != nil {
			return err
		}
		defer client.Close()
		if step.NestedClientID != "" {
			closeHelper, err := startNested(ctx, step.NestedClientID, step.NestedToken)
			if err != nil {
				return err
			}
			defer closeHelper()
		}
		if step.Terminal {
			if step.System {
				return fmt.Errorf("an interactive terminal must use a standard account")
			}
			return terminal(ctx, client, step.Args)
		}
	}
	cmd := exec.CommandContext(ctx, step.Args[0], step.Args[1:]...)
	cmd.WaitDelay = 5 * time.Second
	stderr := capture.New(2048)
	cmd.Stderr = stderr
	last := os.Args[3] == "1"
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
		if os.Args[4] == "1" {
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
