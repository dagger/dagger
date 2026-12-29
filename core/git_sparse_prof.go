package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/gitutil"
)

// The wcprof ops of loading a Git workspace's lists and sparse tree
// (git.sparse.*) record where a load spends its time, step by step, in the
// engine's wall-clock profile. They only record: each is a nil handle unless
// the work is being profiled, and none changes what a step does or how it
// fails.

// ProfStep runs fn as the io op class, a child of ctx's current op. fn gets the
// op to name its instance (SetProfIdentf) or its bytes once it knows them, and
// the op ends with fn's error.
func ProfStep(ctx context.Context, class, ident string, fn func(context.Context, *wcprof.Op) error) error {
	_, err := ProfStepValue(ctx, class, ident, func(ctx context.Context, op *wcprof.Op) (struct{}, error) {
		return struct{}{}, fn(ctx, op)
	})
	return err
}

// ProfStepValue is ProfStep for a step that gives a value.
func ProfStepValue[T any](ctx context.Context, class, ident string, fn func(context.Context, *wcprof.Op) (T, error)) (T, error) {
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindIO, class, wcprof.OpOpts{Ident: ident, WorkType: wcprof.WorkTypeEngine})
	value, err := fn(ctx, op)
	op.End(ProfStepOutcome(err))
	return value, err
}

// ProfStepOutcome is the outcome of a step that ended with err.
func ProfStepOutcome(err error) wcprof.Outcome {
	switch {
	case err == nil:
		return wcprof.OutcomeOK
	case errors.Is(err, context.Canceled):
		return wcprof.OutcomeCanceled
	default:
		return wcprof.OutcomeError
	}
}

// SetProfIdentf names the instance of a step once it is known, only when the step is
// recorded.
func SetProfIdentf(op *wcprof.Op, format string, args ...any) {
	if op != nil {
		op.SetIdent(fmt.Sprintf(format, args...))
	}
}

// profSparseBuildIdent identifies a shared sparse build in the profile by a
// short digest of its key, which holds a commit and the repository's session
// resources, and which a profile shouldn't spell out.
func profSparseBuildIdent(ctx context.Context, key string) string {
	if !wcprof.Enabled(ctx) {
		return ""
	}
	return digest.FromString(key).Encoded()[:12]
}

// gitRepositoryRemoteMuIdent names a GitRepository's remoteMu in the lock waits
// a profile records for it. The mutex is held while the repository lists its
// remote, and the repository is shared by every session that loads it.
const gitRepositoryRemoteMuIdent = "core.GitRepository.remoteMu"

// The facts GitRepository.LoadStorageRemote records on the op that called it, saying
// what it did with the repository's listing of its remote.
const (
	// The repository held this session's listing and returned it.
	factRemoteCached = "git.remote.cached"
	// The call asked for a live listing, so the repository listed again.
	factRemoteLive = "git.remote.live"
	// The repository held no listing and listed.
	factRemoteListed = "git.remote.listed"
	// The repository held a listing with no refs, and listed again.
	factRemoteRelistedEmpty = "git.remote.relisted.empty"
	// The repository held another session's listing, and listed again.
	factRemoteRelistedOtherSession = "git.remote.relisted.other_session"
)

// listRemoteFact is the fact for a LoadStorageRemote that lists the remote: why it did
// not return the listing the repository held, remote, which session (listedBy)
// listed, when it is called for session and live is whether the call asked for a
// live listing. A LoadStorageRemote that returns the listing records factRemoteCached.
func listRemoteFact(live bool, remote *gitutil.Remote, listedBy, session string) string {
	switch {
	case live:
		return factRemoteLive
	case remote == nil:
		return factRemoteListed
	case remote.Refs == nil && remote.Symrefs == nil:
		return factRemoteRelistedEmpty
	case listedBy != session:
		return factRemoteRelistedOtherSession
	default:
		// LoadStorageRemote returns the listing here, and records factRemoteCached.
		return factRemoteCached
	}
}

// beginGitExec begins the op of a git child process, class git.exec, named by
// the git subcommand it runs. The op is nil unless the work is being profiled.
func beginGitExec(ctx context.Context, cmd *exec.Cmd) (context.Context, *wcprof.Op) {
	if !wcprof.Enabled(ctx) {
		return ctx, nil
	}
	return wcprof.BeginOp(ctx, wcprof.OpKindIO, "git.exec", wcprof.OpOpts{Ident: gitSubcommand(cmd.Args), WorkType: wcprof.WorkTypeEngine})
}

// endGitExec ends the op beginGitExec began, once cmd has run and returned
// err, with the process's own CPU time, peak memory and page faults.
func endGitExec(ctx context.Context, op *wcprof.Op, cmd *exec.Cmd, err error) {
	if op == nil {
		return
	}
	if usage, ok := processUsage(cmd.ProcessState); ok {
		wcprof.RecordUsage(ctx, op.ID(), wcprof.UsageScopeProcess, usage)
	}
	op.End(ProfStepOutcome(err))
}

// observeGitExec is how a git CLI that runs its commands itself records them
// (gitutil.WithObserver) as beginGitExec and endGitExec do for the ones whose
// exec function does: nothing, unless the work is being profiled.
func observeGitExec(ctx context.Context, cmd *exec.Cmd) func(error) {
	ctx, op := beginGitExec(ctx, cmd)
	if op == nil {
		return nil
	}
	return func(err error) { endGitExec(ctx, op, cmd, err) }
}

// gitSubcommand returns the git subcommand in a command's argv, argv[0] being
// the git binary: the first argument that no global option takes. An argument
// that isn't a plain subcommand name is "other", so that a profile names no
// more than a few dozen subcommands. It returns "" when argv has none.
func gitSubcommand(argv []string) string {
	for i := 1; i < len(argv); i++ {
		switch arg := argv[i]; {
		case arg == "-c" || arg == "-C" || arg == "--git-dir" || arg == "--work-tree":
			// the option's value is the next argument
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			if len(arg) > 24 || strings.Trim(arg, "abcdefghijklmnopqrstuvwxyz-") != "" {
				return "other"
			}
			return arg
		}
	}
	return ""
}

// processUsage is the reading of a process that has exited, from the kernel's
// account of it and of the descendants it waited for, or false when there is
// none (the process never started).
func processUsage(state *os.ProcessState) (wcprof.Usage, bool) {
	if state == nil {
		return wcprof.Usage{}, false
	}
	usage := wcprof.Usage{
		CPUUserUS:   state.UserTime().Microseconds(),
		CPUSystemUS: state.SystemTime().Microseconds(),
	}
	if ru, ok := state.SysUsage().(*syscall.Rusage); ok && ru != nil {
		// Maxrss is in kilobytes on Linux.
		usage.MemPeakBytes = ru.Maxrss << 10
		usage.MinorFaults = ru.Minflt
		usage.MajorFaults = ru.Majflt
	}
	return usage, true
}
