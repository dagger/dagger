package main

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// Run the same session helper as macOS, under the account for this step.
func startNested(ctx context.Context, clientID, token string) (func(), error) {
	// The CLI probes the terminal background during startup. The session
	// helper has pipes, so no terminal can answer that request.
	if os.Getenv("THEME_MODE") == "" {
		if err := os.Setenv("THEME_MODE", "dark"); err != nil {
			return nil, err
		}
	}
	for k, v := range map[string]string{
		"DAGGER_SESSION_TOKEN":     token,
		"_DAGGER_NESTED_CLIENT_ID": clientID,
		"PATH":                     `C:\dgvm;` + os.Getenv("PATH"),
	} {
		if err := os.Setenv(k, v); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, `C:\dgvm\dagger.exe`, "internal-vm-session")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	closeHelper := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		ready <- scanner.Scan() && scanner.Text() == "READY"
	}()
	select {
	case ok := <-ready:
		if ok {
			return closeHelper, nil
		}
	case <-time.After(45 * time.Second):
		closeHelper()
		return nil, errors.New("Windows session helper timed out")
	case <-ctx.Done():
	}
	closeHelper()
	return nil, errors.New("Windows session helper did not register")
}
