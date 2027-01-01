package core

// These tests cover module functions that return `Container.Terminal`. They
// verify the host-side interactive session, prompt/output handling, and nested
// terminal cases driven through the CLI TUI.
//
// See also:
// - module_up_test.go: the module development server UI.
// - shell_test.go: interactive shell command behavior.

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Netflix/go-expect"
	"github.com/containerd/continuity/fs"
	"github.com/creack/pty"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/require"
)

// Terminal tests are run directly on the host rather than in exec containers because we want to
// directly interact with the dagger shell tui without resorting to embedding more go code
// into a container for driving it.

const (
	// this is used in some shell prompts
	resetSeq = termenv.CSI + termenv.ResetSeq + "m"
)

func terminalFixtureMod(ctx context.Context, t *testctx.T, fixture string) string {
	t.Helper()
	modDir := t.TempDir()
	copyTestdataFixture(ctx, t, modDir, "modules", "go", fixture)
	// A git repository makes modDir a workspace, so a CLI call without -m
	// finds the fixture's dagger.toml and its main module.
	initGitRepo(ctx, t, modDir)
	return modDir
}

func cacheTerminalModule(ctx context.Context, t *testctx.T, modDir string, args ...string) {
	t.Helper()
	_, err := hostDaggerExecRaw(ctx, t, modDir, args...)
	require.NoError(t, err)
}

func (ModuleSuite) TestDaggerTerminal(ctx context.Context, t *testctx.T) {
	t.Run("top-level command", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-default")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		out, err := hostDaggerOutput(ctx, t, modDir, "shell", "-l", "-f=link")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"dag://#Test.ctr", "dag://#Test.src"}, strings.Fields(string(out)))

		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 20})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "shell", "dag://ctr")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/coolworkdir%s $ ", resetSeq)
		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("pwd")
		require.NoError(t, err)
		_, err = console.ExpectString("/coolworkdir\r\n")
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	t.Run("initial terminal size", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		// The runtime applies the client's size shortly after the command
		// starts, so wait for it. (A zero-sized terminal prints nothing.)
		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-new-file /probe.sh --contents='for i in $(seq 50); do s=$(stty size); [ "$s" = "35 160" ] && break; sleep 0.1; done; echo "size=$s"' | terminal --cmd=sh,/probe.sh`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		_, err = console.ExpectString("size=35 160\r\n")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	t.Run("shell setup failure is reported", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		// The unknown user fails the shell's container setup, so no shell
		// ever runs. That must fail the command with the setup error, not
		// end it successfully with a bare "exit 1".
		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-user no-such-user | terminal`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		_, err = console.ExpectString("get user")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.Error(t, cmd.Wait())
	})

	t.Run("initial terminal size in a service", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-new-file /probe.sh --contents='for i in $(seq 50); do s=$(stty size); [ "$s" = "35 160" ] && break; sleep 0.1; done; echo "size=$s"' | as-service --args=sleep,60 | terminal --cmd=sh,/probe.sh`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		_, err = console.ExpectString("size=35 160\r\n")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	t.Run("terminal resize", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-new-file /probe.sh --contents='for i in $(seq 50); do s=$(stty size); [ "$s" = "35 160" ] && break; sleep 0.1; done; echo "size=$s"; read x; for i in $(seq 50); do s=$(stty size); [ "$s" = "40 120" ] && break; sleep 0.1; done; echo "resized=$s"' | terminal --cmd=sh,/probe.sh`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		_, err = console.ExpectString("size=35 160\r\n")
		require.NoError(t, err)

		// Resize the client's terminal and tell the CLI, as a terminal
		// emulator would.
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 40, Cols: 120}))
		require.NoError(t, cmd.Process.Signal(syscall.SIGWINCH))
		_, err = console.SendLine("")
		require.NoError(t, err)

		_, err = console.ExpectString("resized=40 120\r\n")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	// The runtime used to stop relaying a TTY exec's output as soon as its
	// process exited, dropping whatever it had not relayed yet. A background
	// job that prints after the command exits makes that deterministic. It
	// ignores, from before it starts, the SIGHUP and SIGTERM that the
	// command's exit sends it.
	t.Run("output after a service command exits", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		// $((1+1)) keeps the expected output out of the command line the
		// TUI prints.
		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-new-file /probe.sh --contents='trap "" HUP TERM; (sleep 1; echo late-$((1+1))) & echo early' | as-service --args=sleep,60 | terminal --cmd=sh,/probe.sh`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		_, err = console.ExpectString("late-2\r\n")
		require.NoError(t, err)

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	// A quick command's output must arrive in full, including a large burst
	// just before it exits.
	t.Run("all output of a quick command", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		require.NoError(t, pty.Setsize(tty, &pty.Winsize{Rows: 35, Cols: 160}))

		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "-c",
			`container | from `+alpineImage+` | with-new-file /probe.sh --contents='head -c 300000 /dev/zero | tr "\0" x; echo; echo end-$((1+1))' | terminal --cmd=sh,/probe.sh`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty
		require.NoError(t, cmd.Start())

		out, err := console.ExpectString("end-2\r\n")
		require.NoError(t, err)
		require.Contains(t, out, strings.Repeat("x", 300000)+"\r\nend-2\r\n")

		go console.ExpectEOF()
		require.NoError(t, cmd.Wait())
	})

	t.Run("top-level command without terminal", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-default")
		require.NoError(t, os.MkdirAll(filepath.Join(modDir, "data"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(modDir, "data", "hello.txt"), []byte("hello\n"), 0o644))
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		shell := func(stdin string, args ...string) (string, int) {
			cmd := hostDaggerCommandRaw(ctx, t, modDir, append([]string{"shell"}, args...)...)
			cmd.Stdin = strings.NewReader(stdin)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return string(out), exitErr.ExitCode()
			}
			require.NoError(t, err, stderr.String())
			return string(out), 0
		}

		// Without a pattern, select the only container. With -c, the command
		// reads stdin. Like a terminal, each call runs the command again.
		script := `echo "$COOLENV in $PWD"; cat; cat /proc/sys/kernel/random/uuid; exit 3`
		out1, code := shell("from stdin\n", "-c", script)
		require.Equal(t, 3, code)
		require.Contains(t, out1, "woo in /coolworkdir\nfrom stdin\n")
		out2, _ := shell("from stdin\n", "-c", script)
		require.NotEqual(t, out1, out2)

		// Without -c, stdin is the script.
		out, code := shell(`echo "$COOLENV from script"`, "ctr")
		require.Equal(t, 0, code)
		require.Equal(t, "woo from script\n", out)

		// Set up a directory target, in its writable working directory.
		out, code = shell("", "src",
			"--copy", "data",
			"--copy", "/opt/data=data",
			"--init", "echo init > init.txt",
			"-c", "cat src.txt hello.txt /opt/data/hello.txt init.txt")
		require.Equal(t, 0, code)
		require.Equal(t, "src\nhello\nhello\ninit\n", out)

		_, code = shell("", "ctr", "--init", "exit 7", "-c", "true")
		require.NotEqual(t, 0, code, "a failed init must fail the command")
	})

	t.Run("default arg /bin/sh", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-default")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// We want the size to be big enough to fit the output we're expecting, but increasing
		// the size also eventually slows down the tests due to more output being generated and
		// needing parsing.
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "call", "ctr", "terminal")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/coolworkdir%s $ ", resetSeq)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("pwd")
		require.NoError(t, err)

		_, err = console.ExpectString("/coolworkdir\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("echo $COOLENV")
		require.NoError(t, err)

		_, err = console.ExpectString("woo\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("bound service crash keeps terminal open", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-bound-service-crash")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommand(ctx, t, modDir, "-m", ".", "call", "--nonce", rand.Text(), "ctr", "terminal")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/coolworkdir%s $ ", resetSeq)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		// Crash the dependency only now that the shell is up, wait until it has
		// exited, and give the engine time to observe the exit.
		_, err = console.SendLine("touch /handshake/crash; until [ -e /handshake/crashed ]; do sleep 0.1; done; sleep 2")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("echo still here")
		require.NoError(t, err)

		_, err = console.ExpectString("still here\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("basic", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-basic")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// We want the size to be big enough to fit the output we're expecting, but increasing
		// the size also eventually slows down the tests due to more output being generated and
		// needing parsing.
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "call", "ctr", "terminal")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/coolworkdir%s $ ", resetSeq)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("pwd")
		require.NoError(t, err)

		_, err = console.ExpectString("/coolworkdir\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat /a_mnt/foo")
		require.NoError(t, err)

		_, err = console.ExpectString("FOO\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("stat /cachemnt")
		require.NoError(t, err)

		_, err = console.ExpectString("File: /cachemnt\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat /z_mnt/bar")
		require.NoError(t, err)

		_, err = console.ExpectString("BAR\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("echo $COOLENV")
		require.NoError(t, err)

		_, err = console.ExpectString("woo\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("attachable", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-attachable")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// We want the size to be big enough to fit the output we're expecting, but increasing
		// the size also eventually slows down the tests due to more output being generated and
		// needing parsing.
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "call", "debug")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/coolworkdir%s $ ", resetSeq)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("pwd")
		require.NoError(t, err)

		_, err = console.ExpectString("/coolworkdir\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("echo $COOLENV")
		require.NoError(t, err)

		_, err = console.ExpectString("xoo\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("override args", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-override-args")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "call", "ctr", "sync")

		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		err = pty.Setsize(tty, &pty.Winsize{Rows: 5, Cols: 22})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "call", "ctr", "terminal", "--cmd=python")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		_, err = console.ExpectString(">>> ")
		require.NoError(t, err)

		_, err = console.SendLine("import os")
		require.NoError(t, err)

		_, err = console.ExpectString(">>> ")
		require.NoError(t, err)

		_, err = console.SendLine("os.environ['COOLENV']")
		require.NoError(t, err)

		_, err = console.ExpectString("'woo'")
		require.NoError(t, err)

		_, err = console.ExpectString(">>> ")
		require.NoError(t, err)

		_, err = console.SendLine("exit()")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("nested client", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-nested-client")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		thisRepoPath, err := filepath.Abs("../..")
		require.NoError(t, err)

		nestedSrcDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(nestedSrcDir, "sdk/go"), 0755))
		require.NoError(t, fs.CopyDir(
			filepath.Join(nestedSrcDir, "sdk/go"),
			filepath.Join(thisRepoPath, "sdk/go"),
		))
		require.NoError(t, fs.CopyFile(
			filepath.Join(nestedSrcDir, "go.mod"),
			filepath.Join(thisRepoPath, "go.mod"),
		))
		require.NoError(t, fs.CopyFile(
			filepath.Join(nestedSrcDir, "go.sum"),
			filepath.Join(thisRepoPath, "go.sum"),
		))
		require.NoError(t, os.WriteFile(filepath.Join(nestedSrcDir, "main.go"), []byte(`package main
	import (
		"context"
		"fmt"

		"dagger.io/dagger"
	)

	func main() {
		_, err := dagger.Connect(context.Background())
		if err != nil {
			panic(err)
		}
		fmt.Println("it worked?")
	}
	`), 0644))

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 41})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "call", "--nested-src", nestedSrcDir, "ctr", "terminal")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		_, err = console.ExpectString("it worked?")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("directory", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-directory")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		out, err := hostDaggerOutput(ctx, t, modDir, "sh", "-l", "-f=link")
		require.NoError(t, err)
		require.Equal(t, "dag://#Test.dir", string(bytes.TrimSpace(out)))

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// We want the size to be big enough to fit the output we're expecting, but increasing
		// the size also eventually slows down the tests due to more output being generated and
		// needing parsing.
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "sh", "dir")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := fmt.Sprintf("/src%s $ ", resetSeq)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat test")
		require.NoError(t, err)

		_, err = console.ExpectString("hello world\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.NoError(t, err)
	})

	t.Run("on failure", func(ctx context.Context, t *testctx.T) {
		modDir := terminalFixtureMod(ctx, t, "terminal-on-failure")
		cacheTerminalModule(ctx, t, modDir, "-m", ".", "api", "functions")

		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// We want the size to be big enough to fit the output we're expecting, but increasing
		// the size also eventually slows down the tests due to more output being generated and
		// needing parsing.
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "--shell-on-error", "call", "ctr")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := "/ # "

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat /fail")
		require.NoError(t, err)

		_, err = console.ExpectString("breakpoint\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat /a_mnt/foo")
		require.NoError(t, err)

		_, err = console.ExpectString("FOOFOO\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("stat /cachemnt")
		require.NoError(t, err)

		_, err = console.ExpectString("File: /cachemnt\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("cat /z_mnt/bar")
		require.NoError(t, err)

		_, err = console.ExpectString("BARBAR\r\n")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.Error(t, err)

		// Try again with an invalid shell to confirm that the command was replaced.
		// Keep the old flag here to test the deprecated compatibility alias.
		console, err = newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()
		tty = console.Tty()
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 16})
		require.NoError(t, err)
		cmd = hostDaggerCommandRaw(ctx, t, modDir, "-m", ".", "--interactive", "--interactive-command", "/bin/noexist", "call", "ctr")
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		_, err = console.ExpectString("/bin/noexist: no such file or directory")
		require.NoError(t, err)

		err = cmd.Wait()
		require.Error(t, err)
	})

	t.Run("on failure with nested client", func(ctx context.Context, t *testctx.T) {
		// timeout for waiting for each expected line is very generous in case CI is under heavy load or something
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()

		// wide enough that the query response isn't wrapped
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 200})
		require.NoError(t, err)

		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "--shell-on-error", "-c",
			`container | from `+alpineImage+` | with-exec --experimental-privileged-nesting false | stdout`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := "/ # "

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		// query the nested session the failed exec had access to
		_, err = console.SendLine(`wget -qO- --header "Authorization: Basic $(printf '%s:' "$DAGGER_SESSION_TOKEN" | base64)" --header 'Content-Type: application/json' --post-data '{"query":"{version}"}' "http://127.0.0.1:$DAGGER_SESSION_PORT/query"`)
		require.NoError(t, err)

		_, err = console.ExpectString(`{"data":{"version":`)
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.Error(t, err)
	})
	// The shell of a failed exec isn't the image's service, so a health check
	// of the image that fails doesn't end it.
	t.Run("on failure under a failing healthcheck", func(ctx context.Context, t *testctx.T) {
		console, err := newTUIConsole(t, 60*time.Second)
		require.NoError(t, err)
		defer console.Close()

		tty := console.Tty()
		err = pty.Setsize(tty, &pty.Winsize{Rows: 6, Cols: 200})
		require.NoError(t, err)

		// The volatile variable keeps the healthcheck under the command.
		cmd := hostDaggerCommandRaw(ctx, t, t.TempDir(), "--shell-on-error", "-c",
			`container | from `+alpineImage+` | with-docker-healthcheck false --retries 1 | `+
				`with-volatile-variable RUN 1 | with-exec false | stdout`)
		cmd.Stdin = tty
		cmd.Stdout = tty
		cmd.Stderr = tty

		err = cmd.Start()
		require.NoError(t, err)

		prompt := "/ # "

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		// Long enough that a health check of the shell would have failed.
		_, err = console.SendLine("sleep 3; echo still-$((1+1))")
		require.NoError(t, err)

		_, err = console.ExpectString("still-2")
		require.NoError(t, err)

		_, err = console.ExpectString(prompt)
		require.NoError(t, err)

		_, err = console.SendLine("exit")
		require.NoError(t, err)

		go console.ExpectEOF()

		err = cmd.Wait()
		require.Error(t, err)
	})
}

// tuiConsole wraps expect.Console with methods that allow us to enforce
// timeouts despite the fact that the TUI is constantly writing more data
// (which invalidates the expect lib's builtin read timeout mechanisms).
type tuiConsole struct {
	*expect.Console
	expectLineTimeout time.Duration
	// output is everything read from the terminal so far. Guarded: a test
	// reads it while a background ExpectEOF may still be writing to it.
	output *safeBuffer
}

func newTUIConsole(t *testctx.T, expectLineTimeout time.Duration) (*tuiConsole, error) {
	output := &safeBuffer{}
	console, err := expect.NewConsole(
		expect.WithStdout(io.MultiWriter(testutil.NewTWriter(t), output)),
		expect.WithDefaultTimeout(expectLineTimeout),
	)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() {
		console.Close()
	})
	return &tuiConsole{
		Console:           console,
		expectLineTimeout: expectLineTimeout,
		output:            output,
	}, nil
}

func (e *tuiConsole) MatchLine(ctx context.Context, pattern string) (string, []string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, e.expectLineTimeout)
	defer cancel()
	lineMatcher := expect.RegexpPattern(".*\n")
	for {
		select {
		case <-ctx.Done():
			return "", nil, fmt.Errorf("timed out waiting for line matching %q, most recent output:\n%s", pattern, e.output.String())
		default:
		}

		line, err := e.Expect(lineMatcher)
		if err != nil {
			return "", nil, err
		}
		if matches := re.FindStringSubmatch(line); matches != nil {
			return line, matches, nil
		}
	}
}
