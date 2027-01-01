package core

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"golang.org/x/sys/unix"
)

// gitCheckoutTime is the timestamp of every path of a checkout that is not a
// file or symlink with a Git object ID: directories, .git and its contents,
// and anything else Git did not write from an object. It is also the earliest
// time any path gets (see gitObjectTime). It is the same however and whenever
// the checkout is made.
//
// It is not the Unix epoch: some build tools treat missing outputs as epoch and
// skip initial copies when sources are also epoch. It is the first day ZIP can
// store in every time zone (ZIP dates start at 1980-01-01 local time): tools
// that zip checked-out files, such as Python's zipfile, refuse anything earlier.
var gitCheckoutTime = time.Date(1980, time.January, 2, 0, 0, 0, 0, time.UTC)

// gitObjectTimeSeconds is how many seconds past gitCheckoutTime a file's time
// can be. 2^30 seconds is about 34 years, so the latest time is
// 2014-01-10T13:37:03Z: well before now, because ccache refuses to cache a
// source whose time is in the future and make warns about clock skew.
const gitObjectTimeSeconds = 1 << 30

// gitCheckoutTimes is gitCheckoutTime as the access and modification times
// UtimesNanoAt takes.
func gitCheckoutTimes() []unix.Timespec {
	ts := unix.Timespec{Sec: gitCheckoutTime.Unix()}
	return []unix.Timespec{ts, ts}
}

// gitObjectTime is the time of a checked-out file or symlink whose Git object
// ID is oid: gitCheckoutTime plus N seconds, where N is the first 4 bytes of
// the ID read as a big-endian unsigned integer, modulo 2^30.
//
// A file's time then changes exactly when its object ID does, so a tool that
// judges a file by its time (and size) sees every change to its content, and
// every checkout of a commit is the same, whichever way it is made. Two
// different contents get the same time with a chance of 1 in 2^30.
//
// The times are whole seconds because mypy and .pyc files compare them so,
// and because the layer comparison (engine/snapshots/fsdiff) treats two files
// of equal size and equal time with nonzero nanoseconds as identical without
// reading them. It works the same for SHA-1 and SHA-256 object IDs.
func gitObjectTime(oid string) (time.Time, error) {
	if len(oid) < 8 {
		return time.Time{}, fmt.Errorf("invalid git object ID %q", oid)
	}
	n, err := strconv.ParseUint(oid[:8], 16, 32)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid git object ID %q: %w", oid, err)
	}
	return gitCheckoutTime.Add(time.Duration(n%gitObjectTimeSeconds) * time.Second), nil
}

// gitCheckoutObjects maps the slash-separated path of every file and symlink
// a checkout wrote, relative to the directory that is walked to stamp it, to
// its Git object ID. Any other path is stamped gitCheckoutTime.
type gitCheckoutObjects map[string]string

// timesOf is the access and modification times of the checked-out path p.
func (objects gitCheckoutObjects) timesOf(p string) ([]unix.Timespec, error) {
	oid, ok := objects[p]
	if !ok {
		return gitCheckoutTimes(), nil
	}
	t, err := gitObjectTime(oid)
	if err != nil {
		return nil, fmt.Errorf("time of %s: %w", p, err)
	}
	ts := unix.Timespec{Sec: t.Unix()}
	return []unix.Timespec{ts, ts}, nil
}

// readGitCheckoutObjects lists the object ID of every file and symlink in the
// index of git's checkout, submodules included. A checkout that discards its
// .git has to read this before removing it, because the submodules' indexes
// are below it.
func readGitCheckoutObjects(ctx context.Context, git *gitutil.GitCLI) (gitCheckoutObjects, error) {
	listing, err := git.Run(ctx, "ls-files", "--stage", "-z", "--recurse-submodules")
	if err != nil {
		return nil, fmt.Errorf("list checkout objects: %w", err)
	}
	return parseGitCheckoutObjects(listing)
}

// parseGitCheckoutObjects reads `ls-files --stage -z` output: "<mode> <object
// ID> <stage>" TAB "<path>" NUL. A submodule's own entry (a gitlink) is a
// directory, not an object, so it has no entry. With --recurse-submodules it
// is replaced by the submodule's files, whose paths start with its own.
func parseGitCheckoutObjects(listing []byte) (gitCheckoutObjects, error) {
	objects := gitCheckoutObjects{}
	for entry := range bytes.SplitSeq(listing, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, p, ok := bytes.Cut(entry, []byte{'\t'})
		fields := bytes.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("list checkout objects: unexpected entry %q", entry)
		}
		if string(fields[0]) == gitModeGitlink {
			continue
		}
		if _, err := gitObjectTime(string(fields[1])); err != nil {
			return nil, fmt.Errorf("list checkout objects: %w", err)
		}
		objects[string(p)] = string(fields[1])
	}
	return objects, nil
}

const (
	gitCheckoutTimesInputName  = "gitCheckoutTimes"
	gitCheckoutTimesInputValue = "object-id"
)

// GitCheckoutTimesInput is the implicit input of every field that makes a Git
// checkout whose files are timed by their object IDs (gitObjectTime). Its
// value is constant: it exists to change the recipe digest of those calls, so
// that a checkout an older engine saved, whose files all carry the fixed time,
// is never served for one of them, by the engine's own cache or by a remote
// cache. Change the value if the times a checkout gives its files change
// again.
var GitCheckoutTimesInput = dagql.ImplicitInput{
	Name: gitCheckoutTimesInputName,
	Resolver: func(context.Context, map[string]dagql.Input) (dagql.Input, error) {
		return dagql.NewString(gitCheckoutTimesInputValue), nil
	},
}

// GitCheckoutTimesDigestEntry is the entry that a Git checkout's content
// digest takes from its times (see calcGitContentDigest), so that a checkout
// timed by object IDs never joins the equivalence class of one that an older
// engine made, which has the same files with other times.
const GitCheckoutTimesDigestEntry = "times: " + gitCheckoutTimesInputValue

const (
	gitCheckoutTagsInputName  = "gitCheckoutTags"
	gitCheckoutTagsInputValue = "none"
)

// GitCheckoutTagsInput is the implicit input of every call that makes a checkout
// with .git and without the repository's tags. Its value is constant, as
// GitCheckoutTimesInput's is, and for the same reason: an engine before it put
// tags in such a checkout, all of them with the full history and those at its
// commits in some shallow ones, and the field and arguments of its call are the
// same.
var GitCheckoutTagsInput = dagql.ImplicitInput{
	Name: gitCheckoutTagsInputName,
	Resolver: func(context.Context, map[string]dagql.Input) (dagql.Input, error) {
		return dagql.NewString(gitCheckoutTagsInputValue), nil
	},
}

// GitCheckoutTagsDigestEntry is the entry that the content digest of such a
// checkout takes for its tags (see GitCheckoutTimesDigestEntry).
const GitCheckoutTagsDigestEntry = "tags: " + gitCheckoutTagsInputValue

// hasGitCheckoutTimesInput reports whether frame, the call that made a
// checkout, carries GitCheckoutTimesInput: the checkout's files are timed by
// their object IDs. A checkout made by an older engine does not. The field and
// arguments of a call do not tell them apart, so a parent checkout that
// keeps its unchanged files in a child, whose times are not written again,
// must be checked with this.
func hasGitCheckoutTimesInput(frame *dagql.ResultCall) bool {
	if frame == nil {
		return false
	}
	for _, input := range frame.ImplicitInputs {
		if input != nil && input.Name == gitCheckoutTimesInputName &&
			input.Value != nil && input.Value.Kind == dagql.ResultCallLiteralKindString &&
			input.Value.StringValue == gitCheckoutTimesInputValue {
			return true
		}
	}
	return false
}
