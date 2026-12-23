package core

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/gitutil"
)

// An op is named by the git subcommand its command runs: the first argument
// no global option takes, and nothing a profile could not hold many of.
func TestGitSubcommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"plain", []string{"git", "fetch", "origin"}, "fetch"},
		{
			"the options the CLI puts before it",
			[]string{"git", "-c", "protocol.file.allow=user", "-c", "protocol.entire.allow=user", "--git-dir", "/mirror", "ls-tree", "-r", "-z"},
			"ls-tree",
		},
		{"a work tree and its git dir", []string{"git", "--work-tree", "/w", "--git-dir", "/g", "rev-parse", "HEAD"}, "rev-parse"},
		{"an option with no value", []string{"git", "--no-pager", "log"}, "log"},
		{"a config the subcommand follows", []string{"git", "-c", "init.defaultBranch=main", "init", "--bare"}, "init"},
		{"an alias name that isn't plain", []string{"git", "Some_Alias"}, "other"},
		{"a name that is too long", []string{"git", "a-subcommand-name-of-more-than-24-characters"}, "other"},
		{"no subcommand", []string{"git"}, ""},
		{"an option that ends the arguments", []string{"git", "-c"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, gitSubcommand(tc.argv))
		})
	}
}

// The reading of a child process that ran has its CPU time and peak memory, and
// there is none for a process that never started.
func TestProcessUsage(t *testing.T) {
	t.Parallel()
	_, ok := processUsage(nil)
	require.False(t, ok)

	path, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true command to run")
	}
	cmd := exec.Command(path)
	require.NoError(t, cmd.Run())
	usage, ok := processUsage(cmd.ProcessState)
	require.True(t, ok)
	require.Positive(t, usage.MemPeakBytes, "the process had resident memory")
	require.GreaterOrEqual(t, usage.CPUUserUS, int64(0))
	require.GreaterOrEqual(t, usage.CPUSystemUS, int64(0))
	require.Positive(t, usage.MinorFaults+usage.MajorFaults, "starting a process faults pages in")
}

// A git command that ran as an op records the process's reading under its
// own op, named by the subcommand.
func TestGitExecRecordsUsage(t *testing.T) {
	t.Parallel()
	path, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true command to run")
	}
	ctx, parent := profiledOp(t, "test.git")
	cmd := exec.Command(path)
	cmd.Args = []string{"git", "-c", "a=b", "ls-tree"}
	ctx, op := beginGitExec(ctx, cmd)
	require.NotNil(t, op)
	err = cmd.Run()
	endGitExec(ctx, op, cmd, err)
	parent.End(wcprof.OutcomeOK)

	var buf bytes.Buffer
	require.NoError(t, wcprof.Active().WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	var ops, usages int
	for _, ev := range events {
		switch {
		case ev.Type == "op" && ev.OpID == op.ID():
			ops++
			require.Equal(t, "git.exec", header.Strings[ev.ClassID])
			require.Equal(t, "ls-tree", header.Strings[ev.IdentID])
			require.Equal(t, parent.ID(), ev.ParentID)
		case ev.Type == wcprof.DumpTypeUsage && ev.OpID == op.ID():
			usages++
			require.Equal(t, wcprof.UsageScopeProcess, header.Strings[ev.ClassID])
			require.Positive(t, ev.MemPeakBytes)
		}
	}
	require.Equal(t, 1, ops)
	require.Equal(t, 1, usages)

	// Not profiled: no op, and the command's own ctx is returned.
	plain := t.Context()
	got, none := beginGitExec(plain, cmd)
	require.Nil(t, none)
	require.True(t, plain == got, "the command's context is returned as it was")
	endGitExec(plain, none, cmd, nil)
}

// The commands that initialize an empty mirror, which is where a fresh engine
// begins, are ops of the work that runs them, each with its process's reading
// and named by its subcommand, and run as they would if it weren't profiled.
func TestInitMirrorRepoRecordsItsCommands(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git command to run")
	}
	ctx, parent := profiledOp(t, "test.mirror.init")
	blobless, plain := t.TempDir(), t.TempDir()
	require.NoError(t, initMirrorRepo(ctx, blobless, "https://example.test/repo.git", true))
	require.NoError(t, initMirrorRepo(ctx, plain, "https://example.test/repo.git", false))
	parent.End(wcprof.OutcomeOK)

	var buf bytes.Buffer
	require.NoError(t, wcprof.Active().WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	var idents []string
	execs := map[uint64]bool{}
	for _, ev := range events {
		if ev.Type == "op" && ev.ParentID == parent.ID() && header.Strings[ev.ClassID] == "git.exec" {
			idents = append(idents, header.Strings[ev.IdentID])
			execs[ev.OpID] = true
		}
	}
	// init and remote add for each mirror, and the three settings of a blobless one
	require.ElementsMatch(t, []string{"init", "remote", "init", "remote", "config", "config", "config"}, idents)
	var usages int
	for _, ev := range events {
		if ev.Type == wcprof.DumpTypeUsage && execs[ev.OpID] {
			usages++
			require.Equal(t, wcprof.UsageScopeProcess, header.Strings[ev.ClassID])
		}
	}
	require.Equal(t, len(idents), usages, "each command's process was read")

	// not profiled: the mirror is initialized all the same
	unprofiled := t.TempDir()
	require.NoError(t, initMirrorRepo(t.Context(), unprofiled, "https://example.test/repo.git", true))
	_, err = os.Stat(filepath.Join(unprofiled, "HEAD"))
	require.NoError(t, err)
}

// What LoadStorageRemote did with the repository's listing says why a session's
// ls-remote ran or didn't.
func TestListRemoteFact(t *testing.T) {
	t.Parallel()
	listing := &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/heads/main", SHA: "a"}}}
	for _, tc := range []struct {
		name     string
		live     bool
		remote   *gitutil.Remote
		listedBy string
		session  string
		want     string
	}{
		{"no listing yet", false, nil, "", "s1", factRemoteListed},
		{"a live listing is asked for, whatever is held", true, listing, "s1", "s1", factRemoteLive},
		{"a listing with no refs", false, &gitutil.Remote{}, "s1", "s1", factRemoteRelistedEmpty},
		{"another session's listing", false, listing, "s1", "s2", factRemoteRelistedOtherSession},
		// LoadStorageRemote returns the listing in this case and records
		// factRemoteCached itself
		{"this session's listing", false, listing, "s1", "s1", factRemoteCached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, listRemoteFact(tc.live, tc.remote, tc.listedBy, tc.session))
		})
	}
}

// remoteListingBackend is a repository backend whose remote lists once per
// call.
type remoteListingBackend struct {
	GitRepositoryBackend
	lists atomic.Int32
}

func (b *remoteListingBackend) Remote(context.Context) (*gitutil.Remote, error) {
	b.lists.Add(1)
	return &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/heads/main", SHA: "a"}}}, nil
}

// LoadStorageRemote records, on the op that called it, whether it listed the remote
// or returned the listing it held, and a session that waits for another's
// listing records the wait as a lock wait of its op.
func TestLoadStorageRemoteRecordsListingAndWait(t *testing.T) {
	backend := &remoteListingBackend{}
	repo := &GitRepository{Backend: backend}
	ctx, op := profiledOp(t, "test.ref")

	_, err := repo.LoadStorageRemote(ctx)
	require.NoError(t, err)
	_, err = repo.LoadStorageRemote(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, backend.lists.Load())

	// another session's ref, behind a listing in progress
	other, otherOp := profiledOp(t, "test.other.ref")
	repo.remoteMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := repo.LoadStorageRemote(other)
		done <- err
	}()
	awaitBlockedIn(t, "LoadStorageRemote(")
	repo.remoteMu.Unlock()
	require.NoError(t, <-done)
	op.End(wcprof.OutcomeOK)
	otherOp.End(wcprof.OutcomeOK)

	p := readSparseBuildProfile(t)
	require.Equal(t, []string{factRemoteListed, factRemoteCached}, p.factsOf(op.ID()))
	require.Equal(t, []string{factRemoteCached}, p.factsOf(otherOp.ID()))
	require.Equal(t, map[string]int{gitRepositoryRemoteMuIdent: 1}, lockWaits(t, otherOp))
	require.Empty(t, lockWaits(t, op))
}
