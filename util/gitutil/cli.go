package gitutil

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"

	enginetelemetry "github.com/dagger/dagger/engine/telemetry"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// GitCLI carries config to pass to the git cli to make running multiple
// commands less repetitive.
type GitCLI struct {
	git     string
	exec    func(context.Context, *exec.Cmd) error
	observe func(context.Context, *exec.Cmd) func(error)

	args    []string
	dir     string
	streams StreamFunc

	workTree string
	gitDir   string

	sshAuthSock   string
	sshKnownHosts string

	ignoreError bool
	config      map[string]string

	indexFile string

	env []string

	// confined, if set, runs the commands in a view of the paths of view only
	// (see Confiner). Without a confiner, they fail: they are never run
	// outside a view instead.
	confined bool
	confiner Confiner
	view     View
}

// Option provides a variadic option for configuring the git client.
type Option func(b *GitCLI)

// WithGitBinary sets the git binary path.
func WithGitBinary(path string) Option {
	return func(b *GitCLI) {
		b.git = path
	}
}

// WithExec sets the command exec function.
func WithExec(exec func(context.Context, *exec.Cmd) error) Option {
	return func(b *GitCLI) {
		b.exec = exec
	}
}

// WithObserver calls observe with each command before it runs, and the
// function it returns, if any, with the command's error once the command has
// returned, with the command's ProcessState set if it started. It watches the
// command and changes nothing about how it runs: the command is made, run and
// cancelled as it is without an observer.
func WithObserver(observe func(context.Context, *exec.Cmd) (done func(error))) Option {
	return func(b *GitCLI) {
		b.observe = observe
	}
}

// WithArgs sets extra args.
func WithArgs(args ...string) Option {
	return func(b *GitCLI) {
		b.args = append(b.args, args...)
	}
}

// WithDir sets working directory.
//
// This should be a path to any directory within a standard git repository.
func WithDir(dir string) Option {
	return func(b *GitCLI) {
		b.dir = dir
	}
}

// WithWorkTree sets the --work-tree arg.
//
// This should be the path to the top-level directory of the checkout. When
// setting this, you also likely need to set WithGitDir.
func WithWorkTree(workTree string) Option {
	return func(b *GitCLI) {
		b.workTree = workTree
	}
}

// WithGitDir sets the --git-dir arg.
//
// This should be the path to the .git directory. When setting this, you may
// also need to set WithWorkTree, unless you are working with a bare
// repository.
func WithGitDir(gitDir string) Option {
	return func(b *GitCLI) {
		b.gitDir = gitDir
	}
}

// WithSSHAuthSock sets the ssh auth sock.
func WithSSHAuthSock(sshAuthSock string) Option {
	return func(b *GitCLI) {
		b.sshAuthSock = sshAuthSock
	}
}

// WithSSHKnownHosts sets the known hosts file.
func WithSSHKnownHosts(sshKnownHosts string) Option {
	return func(b *GitCLI) {
		b.sshKnownHosts = sshKnownHosts
	}
}

// WithIgnoreError ignores all errors from the command.
func WithIgnoreError() Option {
	return func(b *GitCLI) {
		b.ignoreError = true
	}
}

// WithConfig merges git config key-value pairs into the environment using
// GIT_CONFIG_COUNT/KEY_i/VALUE_i so they propagate to all child processes.
func WithConfig(entries map[string]string) Option {
	return func(b *GitCLI) {
		if len(entries) == 0 {
			return
		}
		if b.config == nil {
			b.config = make(map[string]string, len(entries))
		}
		maps.Copy(b.config, entries)
	}
}

// WithHTTPTokenAuth scopes an Authorization header built from a token to the
// given remote's host using http.<base>/.extraheader so sub-commands inherit it
func WithHTTPTokenAuth(remote *GitURL, token, username string) Option {
	if remote.Scheme != HTTPProtocol && remote.Scheme != HTTPSProtocol {
		return func(*GitCLI) {}
	}

	if username == "" {
		if remote.Host == "bitbucket.org" {
			username = "x-token-auth"
		} else {
			username = "x-access-token"
		}
	}

	creds := username + ":" + token
	header := "Basic " + base64.StdEncoding.EncodeToString([]byte(creds))
	return WithHTTPAuthorizationHeader(remote, header)
}

// WithHTTPAuthorizationHeader scopes a prebuilt Authorization header
// (e.g., "Basic ...") to http.<base>/.extraheader for the given remote.
func WithHTTPAuthorizationHeader(remote *GitURL, header string) Option {
	if remote.Scheme != HTTPProtocol && remote.Scheme != HTTPSProtocol {
		return func(*GitCLI) {}
	}

	base := remote.Scheme + "://" + remote.Host
	return WithConfig(map[string]string{
		"http." + base + "/.extraheader": "Authorization: " + header,
	})
}

type StreamFunc func(context.Context) (io.WriteCloser, io.WriteCloser, func())

// WithStreams configures a callback for getting the streams for a command. The
// stream callback will be called once for each command, and both writers will
// be closed after the command has finished.
func WithStreams(streams StreamFunc) Option {
	return func(b *GitCLI) {
		b.streams = streams
	}
}

// WithIndexFile sets the GIT_INDEX_FILE environment variable for the git commands.
func WithIndexFile(indexFile string) Option {
	return func(b *GitCLI) {
		b.indexFile = indexFile
	}
}

// WithEnv adds KEY=VALUE environment variables to the git commands, after
// the client's own environment, e.g. GIT_ALTERNATE_OBJECT_DIRECTORIES for an
// operation-local alternate.
func WithEnv(env ...string) Option {
	return func(b *GitCLI) {
		b.env = append(b.env, env...)
	}
}

// NewConfinedGitCLI is a git client for a repository or a directory that a
// client provided: its commands run through c, in a view of the paths of v and
// nothing else of the engine's filesystem. The repository's own files name
// what git reads and runs, so every command that reads a client's repository
// is one of these. Without a Confiner the commands fail.
func NewConfinedGitCLI(c Confiner, v View, opts ...Option) *GitCLI {
	return newGitCLI(append([]Option{WithConfinement(c, v)}, opts...)...)
}

// NewEngineGitCLI is a git client for a repository that the engine owns: one
// that it made itself, such as a mirror of a remote or a scratch repository
// with a configuration of its own. Its commands run in the engine's own
// filesystem, so it is never the client for a client's repository or directory
// (see NewConfinedGitCLI).
func NewEngineGitCLI(opts ...Option) *GitCLI {
	return newGitCLI(opts...)
}

func newGitCLI(opts ...Option) *GitCLI {
	c := &GitCLI{}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// New returns a new git client with the same config as the current one, but
// with the given options applied on top.
func (cli *GitCLI) New(opts ...Option) *GitCLI {
	clone := *cli
	clone.args = slices.Clone(cli.args)
	clone.env = slices.Clone(cli.env)

	for _, opt := range opts {
		opt(&clone)
	}
	return &clone
}

// Run executes a git command with the given args.
func (cli *GitCLI) Run(ctx context.Context, args ...string) ([]byte, error) {
	return cli.RunWithStdin(ctx, nil, args...)
}

// RunWithStdin executes a git command with the given args, feeding stdin to
// it, e.g. for `update-index --index-info` or `cat-file --batch`, so that many
// inputs take a single process. Stdin is per invocation rather than an Option
// so that a single-use reader never carries over into CLIs derived with New.
// A nil stdin reads from the null device, as Run does.
func (cli *GitCLI) RunWithStdin(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	return cli.run(ctx, stdin, nil, args...)
}

// RunToFile executes a git command with the given args, with out as its
// stdout. The process writes into the file itself: a Go writer would take the
// output through a pipe of 64 KB and a goroutine that copies it, which waits
// for a processor each time the pipe fills. On a busy engine that wait is most
// of the time of a command that prints megabytes, such as `ls-tree` of a large
// tree. A stdout stream set with WithStreams is not given the output.
func (cli *GitCLI) RunToFile(ctx context.Context, out *os.File, args ...string) error {
	_, err := cli.run(ctx, nil, out, args...)
	return err
}

// run is RunWithStdin, with its stdout going to out when that is not nil, and
// not to the returned bytes.
func (cli *GitCLI) run(ctx context.Context, stdin io.Reader, out *os.File, args ...string) (_ []byte, rerr error) {
	ctx, span := Tracer(ctx).Start(ctx, strings.Join(append([]string{"git"}, args...), " "), trace.WithAttributes(
		attribute.Bool(telemetry.UIEncapsulatedAttr, true),
	))
	defer telemetry.EndWithCause(span, &rerr)

	gitBinary := "git"
	if cli.git != "" {
		gitBinary = cli.git
	}
	if cli.confined {
		gitBinary = ViewGitPath
	}
	proxyEnvVars := [...]string{
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	}

	var cmd *exec.Cmd
	if cli.exec == nil && !cli.confined {
		cmd = exec.CommandContext(ctx, gitBinary)
	} else {
		cmd = exec.Command(gitBinary)
	}

	cmd.Dir = cli.dir
	if cmd.Dir == "" {
		cmd.Dir = cli.workTree
	}

	if cli.confined {
		cmd.Args = append(cmd.Args, viewConfigArgs...)
	}
	// Block sneaky repositories from using repos from the filesystem as submodules.
	cmd.Args = append(cmd.Args, "-c", "protocol.file.allow=user")
	// entire:// remotes are reachable when named directly, never as submodules:
	// their helper would present this command's Entire token to them.
	cmd.Args = append(cmd.Args, "-c", "protocol."+EntireProtocol+".allow=user")
	if cli.workTree != "" {
		cmd.Args = append(cmd.Args, "--work-tree", cli.workTree)
	}
	if cli.gitDir != "" {
		cmd.Args = append(cmd.Args, "--git-dir", cli.gitDir)
	}
	cmd.Args = append(cmd.Args, cli.args...)
	cmd.Args = append(cmd.Args, args...)

	// Stdout is data for the caller (rev-parse paths, ls-remote listings,
	// cat-file dumps), never progress: keep it out of the span's logs, which
	// tool results and reports render verbatim. Stderr only reaches the span
	// when the command fails; it is also part of the returned error.
	buf := bytes.NewBuffer(nil)
	errbuf := bytes.NewBuffer(nil)
	cmd.Stdin = stdin
	cmd.Stdout = buf
	if out != nil {
		cmd.Stdout = out
	}
	cmd.Stderr = errbuf
	defer func() {
		if rerr == nil || errbuf.Len() == 0 {
			return
		}
		stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
		defer stdio.Close()
		_, _ = stdio.Stderr.Write(errbuf.Bytes())
	}()
	if cli.streams != nil {
		stdout, stderr, flush := cli.streams(ctx)
		if stdout != nil && out == nil {
			cmd.Stdout = io.MultiWriter(stdout, cmd.Stdout)
		}
		if stderr != nil {
			cmd.Stderr = io.MultiWriter(stderr, cmd.Stderr)
		}
		if stdout != nil {
			defer stdout.Close()
		}
		if stderr != nil {
			defer stderr.Close()
		}
		defer func() {
			if rerr != nil {
				flush()
			}
		}()
	}

	path := os.Getenv("PATH")
	if cli.confined {
		path = viewPATH
	}
	cmd.Env = []string{
		"PATH=" + path,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_SSH_COMMAND=" + getGitSSHCommand(cli.sshKnownHosts),
		//	"GIT_TRACE=1",
		"GIT_ASKPASS=echo",      // Ensure git does not ask for a password (avoids cryptic error message)
		"GIT_CONFIG_NOSYSTEM=1", // Disable reading from system gitconfig.
		"HOME=/dev/null",        // Disable reading from user gitconfig.
		"LC_ALL=C",              // Ensure consistent output.
	}
	for _, ev := range proxyEnvVars {
		if v, ok := os.LookupEnv(ev); ok {
			cmd.Env = append(cmd.Env, ev+"="+v)
		}
	}
	if cli.sshAuthSock != "" {
		cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+cli.sshAuthSock)
	}

	cmd.Env = append(cmd.Env, urlRewriteEnv...)
	if len(cli.config) > 0 {
		cmd.Env = MergeGitConfigEnv(cmd.Env, cli.config)
	}
	if cli.indexFile != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+cli.indexFile)
	}
	cmd.Env = append(cmd.Env, cli.env...)

	finishNetwork := enginetelemetry.PrepareCommandNetwork(ctx, cmd)
	defer finishNetwork()
	err := cli.execCommand(ctx, cmd)

	if err != nil {
		if cli.ignoreError {
			return buf.Bytes(), nil
		}

		select {
		case <-ctx.Done():
			cerr := context.Cause(ctx)
			if cerr != nil {
				return buf.Bytes(), fmt.Errorf("context completed: %w", cerr)
			}
		default:
		}
		return buf.Bytes(), fmt.Errorf("git error: %w", translateError(err, errbuf.String()))
	}
	return buf.Bytes(), nil
}

// execCommand runs cmd as cli is set to run it: confined, through its exec
// hook, or as a plain process. It shows cmd to the observer, if any, before the
// command runs, and the error to the observer's function once it has returned.
func (cli *GitCLI) execCommand(ctx context.Context, cmd *exec.Cmd) error {
	var done func(error)
	if cli.observe != nil {
		done = cli.observe(ctx, cmd)
	}
	var err error
	if cli.confined {
		if cli.confiner == nil {
			err = errors.New("git confinement is not available")
		} else {
			err = cli.confiner.Run(ctx, cli.view, cmd)
		}
	} else if cli.exec != nil {
		// remote git commands spawn helper processes that inherit FDs and don't
		// handle parent death signal so exec.CommandContext can't be used
		err = cli.exec(ctx, cmd)
	} else {
		err = cmd.Run()
	}
	if done != nil {
		done(err)
	}
	return err
}

func getGitSSHCommand(knownHosts string) string {
	gitSSHCommand := "ssh -F /dev/null"
	if knownHosts != "" {
		gitSSHCommand += " -o UserKnownHostsFile=" + knownHosts
	} else {
		gitSSHCommand += " -o StrictHostKeyChecking=no"
	}
	return gitSSHCommand
}
