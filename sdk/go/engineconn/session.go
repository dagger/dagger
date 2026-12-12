package engineconn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

type cliSessionConn struct {
	*http.Client
	streams     *http.Client
	childCancel context.CancelCauseFunc
	childProc   *exec.Cmd
	stderrBuf   *safeBuffer
	logOutput   *drainingWriter
}

func (c *cliSessionConn) DoStream(req *http.Request) (*http.Response, error) {
	return c.streams.Do(req)
}

func (c *cliSessionConn) Host() string {
	return "dagger"
}

func (c *cliSessionConn) Close() error {
	if c.childCancel != nil && c.childProc != nil {
		c.childCancel(errors.New("client closed"))
		// Wait also waits for stderr to be copied to the log output, up to
		// WaitDelay if a leftover subprocess still holds the pipe open.
		err := c.childProc.Wait()
		if err != nil {
			// only context canceled is expected
			if !errors.Is(err, context.Canceled) {
				return fmt.Errorf("close: %w\nstderr:\n%s", err, c.stderrBuf.String())
			}
		}
		if err := c.logOutput.Err(); err != nil {
			return fmt.Errorf("close: write log output: %w", err)
		}
	}
	return nil
}

// sessionWaitDelay bounds how long Close waits for the session to exit and for
// its stderr to be copied after stdin is closed. Tests may lower it.
//
// Set a long timeout to give time for any cache exports to pack layers up
// which currently has to happen synchronously with the session.
var sessionWaitDelay = 300 * time.Second // 5 mins

func getSDKVersion() string {
	version := "n/a"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}

	for _, dep := range info.Deps {
		if dep.Path == "dagger.io/dagger" {
			version = dep.Version
			if version[0] == 'v' {
				version = version[1:]
			}
			break
		}
	}
	return version
}

type flagValue struct {
	flag  string
	value string
}

func cliSessionArgs(cfg *Config) []string {
	args := []string{"session"}

	version := getSDKVersion()

	// Announce this library's own release by default, so a standalone client
	// is served the API view its generated code was built for even when the
	// session runs a CLI of a different build (a custom
	// _EXPERIMENTAL_DAGGER_CLI_BIN or the PATH fallback). An explicit
	// WithVersionOverride wins.
	announcedVersion := cfg.VersionOverride
	if announcedVersion == "" {
		announcedVersion = CLIVersion
	}

	flagsAndValues := []flagValue{
		{"--workdir", cfg.Workdir},
		{"--workspace", cfg.Workspace},
		{"--label", "dagger.io/sdk.name:go"},
		{"--label", fmt.Sprintf("dagger.io/sdk.version:%s", version)},
		{"--version", announcedVersion},
	}

	for _, pair := range flagsAndValues {
		if pair.value != "" {
			args = append(args, pair.flag, pair.value)
		}
	}

	if cfg.LoadWorkspaceModules {
		args = append(args, "--load-workspace-modules")
	}

	if cfg.Verbosity > 0 {
		args = append(args, "-"+strings.Repeat("v", cfg.Verbosity))
	}

	return args
}

func cliSessionEnv(inherited []string, cfg *Config) []string {
	// Copy rather than compacting inherited: callers may retain the input, and
	// removing a variable must not mutate any process-global environment.
	env := make([]string, 0, len(inherited)+len(cfg.ExtraEnv)+1)
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(cfg.UnsetEnv, key) {
			continue
		}
		env = append(env, entry)
	}
	if cfg.RunnerHost != "" {
		env = append(env, "_EXPERIMENTAL_DAGGER_RUNNER_HOST="+cfg.RunnerHost)
	}
	if cfg.LogOutput == nil || cfg.LogOutput == io.Discard {
		// Nobody reads the session's progress, so ask for a silent session: it
		// neither renders progress nor keeps the spans it would render from,
		// and still exports them to Cloud and the configured collector.
		env = append(env, "DAGGER_SILENT=true")
	}
	return append(env, cfg.ExtraEnv...)
}

func startCLISession(ctx context.Context, binPath string, cfg *Config) (_ EngineConn, rerr error) {
	args := cliSessionArgs(cfg)
	env := cliSessionEnv(os.Environ(), cfg)

	// detect $TRACEPARENT set by 'dagger run'
	ctx = fallbackSpanContext(ctx)

	// propagate trace context to the child process (i.e. for Dagger-in-Dagger)
	env = append(env, propagationEnv(ctx)...)

	cmdCtx, cmdCancel := context.WithCancelCause(ctx)

	// Workaround https://github.com/golang/go/issues/22315
	// Basically, if any other code in this process does fork/exec, it may
	// temporarily have the tmpbin fd that we closed earlier open still, and it
	// will be open for writing. Even though we rename the file, the
	// underlying inode is the same and thus we can get a "text file busy"
	// error when trying to exec it below.
	//
	// We workaround this the same way suggested in the issue, by sleeping
	// and retrying the exec a few times. This is such an obscure case that
	// this retry approach should be fine. It can only happen when a new
	// dagger binary needs to be created and even then only if many
	// threads within this process are trying to provision it at the same time.
	var proc *exec.Cmd
	var stdout io.ReadCloser
	var stderrBuf *safeBuffer
	var childStdin io.WriteCloser
	var logOutput *drainingWriter

	if cfg.LogOutput != nil {
		fmt.Fprintf(cfg.LogOutput, "Creating new Engine session... ")
	}

	for range 10 {
		proc = exec.CommandContext(cmdCtx, binPath, args...)
		proc.Env = env

		var err error
		stdout, err = proc.StdoutPipe()
		if err != nil {
			cmdCancel(fmt.Errorf("failed to create stdout pipe: %w", err))
			return nil, err
		}

		if cfg.LogOutput == nil {
			cfg.LogOutput = io.Discard
		}

		// Write stderr to logWriter but also buffer it for the duration
		// of this function so we can return it in the error if something
		// goes wrong here. Otherwise the only error ends up being EOF and
		// the user has to enable log output to see anything.
		stderrBuf = &safeBuffer{}
		discardableBuf := &discardableWriter{w: stderrBuf}
		defer discardableBuf.Discard()
		// Let os/exec copy stderr so that Wait does not return until all of it
		// has been written to the log output.
		logOutput = &drainingWriter{w: cfg.LogOutput}
		proc.Stderr = io.MultiWriter(logOutput, discardableBuf)

		// Open a stdin pipe with the child process. The engine-session shutsdown
		// when it is closed. This is a platform-agnostic way of ensuring
		// we don't leak child processes even if this process is SIGKILL'd.
		childStdin, err = proc.StdinPipe()
		if err != nil {
			cmdCancel(fmt.Errorf("failed to create stdin pipe: %w", err))
			return nil, err
		}

		// Kill the child process by closing stdin, not via SIGKILL, so it has a
		// chance to drain logs.
		proc.Cancel = childStdin.Close

		proc.WaitDelay = sessionWaitDelay

		if err := proc.Start(); err != nil {
			if strings.Contains(err.Error(), "text file busy") {
				time.Sleep(100 * time.Millisecond)
				proc = nil
				stdout.Close()
				stdout = nil
				stderrBuf = nil
				childStdin.Close()
				childStdin = nil
				continue
			}
			cmdCancel(fmt.Errorf("failed to start dagger session process: %w", err))
			return nil, err
		}
		break
	}
	if proc == nil {
		err := fmt.Errorf("failed to start dagger session")
		cmdCancel(err)
		return nil, err
	}

	defer func() {
		if rerr != nil {
			stderrContents := stderrBuf.String()
			if stderrContents != "" {
				rerr = fmt.Errorf("%w: %s", rerr, stderrContents)
			}
		}
	}()

	if cfg.LogOutput != nil {
		fmt.Fprintf(cfg.LogOutput, "OK!\nEstablishing connection to Engine... ")
	}

	// Read the connect params from stdout.
	paramCh := make(chan error, 1)
	var params ConnectParams
	go func() {
		stdout := bufio.NewReader(stdout)
		paramBytes, err := stdout.ReadBytes('\n')
		if err != nil {
			paramCh <- err
			return
		}
		if err := json.Unmarshal(paramBytes, &params); err != nil {
			paramCh <- err
			return
		}
		close(paramCh)

		io.Copy(io.Discard, stdout)
	}()

	select {
	case err := <-paramCh:
		if err != nil {
			err = fmt.Errorf("failed to read session params: %w", err)
			cmdCancel(err)
			return nil, err
		}

	case <-time.After(300 * time.Second):
		// really long time to account for extensions that need to build, though
		// that path should be optimized in future
		err := fmt.Errorf("timed out waiting for session params")
		cmdCancel(err)
		return nil, err
	}

	if cfg.LogOutput != nil {
		fmt.Fprintln(cfg.LogOutput, "OK!")
	}

	return &cliSessionConn{
		Client:      defaultHTTPClient(&params),
		streams:     streamHTTPClient(&params),
		childCancel: cmdCancel,
		childProc:   proc,
		stderrBuf:   stderrBuf,
		logOutput:   logOutput,
	}, nil
}

// a writer that keeps accepting writes after the underlying writer fails, so
// the session never blocks writing to stderr, and remembers the first error.
// Only the os/exec stderr copier writes to it, and Err is read after Wait.
type drainingWriter struct {
	w   io.Writer
	err error
}

func (w *drainingWriter) Write(p []byte) (int, error) {
	if w.err == nil {
		_, w.err = w.w.Write(p)
	}
	return len(p), nil
}

func (w *drainingWriter) Err() error {
	return w.err
}

// a writer that can later be turned into io.Discard
type discardableWriter struct {
	mu sync.RWMutex
	w  io.Writer
}

func (w *discardableWriter) Write(p []byte) (int, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.w.Write(p)
}

func (w *discardableWriter) Discard() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.w = io.Discard
}

type safeBuffer struct {
	bu bytes.Buffer
	mu sync.Mutex
}

func (s *safeBuffer) Write(p []byte) (n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bu.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bu.String()
}
