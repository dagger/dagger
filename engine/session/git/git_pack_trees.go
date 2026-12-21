package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxPackTreesCommits bounds the commits a request names. A request names
	// the sides of a comparison, a handful of commits.
	maxPackTreesCommits = 64
	// maxPackTreesFetchRounds bounds the batch fetches of one request. A
	// partial clone that omits only blobs needs one: a clone that also omits
	// trees needs another for each level of trees a fetch brings in.
	maxPackTreesFetchRounds = 4
)

// PackTrees packs the trees of the checkout's HEAD and of the named commits,
// and nothing of their history: a raw pack of those commits with their trees
// and blobs, none of their parents. It streams one metadata message, then the
// pack in chunks.
//
// The metadata is the checkout's, as PackCheckout sends it for a whole
// checkout: where its history is cut when it is a shallow clone, and its tags.
// The pack leaves out the history those two describe, so the receiver cannot
// read them from it. The commits of the pack are not listed: they are HEAD and
// the commits the request names, which the receiver knows.
//
// It is separate from PackCheckout, which packs everything reachable from
// every branch and tag. On a partial clone that means fetching every blob of
// the history; here a partial clone fetches only the blobs of these trees, in
// one request, from its promisor remote. A blob only the checkout has is read
// from its object store.
//
// Like PackCheckout, it holds the checkout lock from reading the state to
// checking it again, and reports a checkout that moved meanwhile.
func (s GitAttachable) PackTrees(req *PackTreesRequest, srv Git_PackTreesServer) error {
	ctx, cancel := context.WithTimeout(srv.Context(), gitPackTimeout)
	defer cancel()
	sendErr := func(kind ErrorInfo_ErrorType, err error) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return srv.Send(&PackCheckoutResponse{Msg: &PackCheckoutResponse_Metadata{Metadata: &PackCheckoutMetadata{Error: &ErrorInfo{Type: kind, Message: err.Error()}}}})
	}

	checkout := req.GetCheckoutPath()
	if checkout == "" {
		return sendErr(INVALID_REQUEST, errors.New("checkout path is required"))
	}
	if len(req.GetCommitShas()) > maxPackTreesCommits {
		return sendErr(INVALID_REQUEST, fmt.Errorf("at most %d commits may be named", maxPackTreesCommits))
	}
	if _, err := exec.LookPath("git"); err != nil {
		return sendErr(NOT_FOUND, errors.New(gitMissingMessage))
	}
	if !checkoutHasGitEntry(checkout) {
		return sendErr(NOT_A_REPO, errors.New("no .git entry at checkout root"))
	}

	unlock, err := gitCheckoutLocks.lock(ctx, checkout)
	if err != nil {
		return sendErr(TIMEOUT, err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	state, err := collectCheckoutState(ctx, checkout)
	if err != nil {
		return sendErr(PACK_FAILED, err)
	}
	stateDigest := state.digest()
	if expected := req.GetExpectedStateDigest(); expected != "" && expected != stateDigest {
		return sendErr(CHECKOUT_STATE_MISMATCH, fmt.Errorf("checkout state moved from %s to %s", expected, stateDigest))
	}
	if state.headSHA == "" {
		return sendErr(INVALID_REQUEST, errors.New("checkout has no HEAD commit"))
	}
	commits, err := packTreesCommits(state, req.GetCommitShas())
	if err != nil {
		return sendErr(INVALID_REQUEST, err)
	}

	tmpDir, err := os.MkdirTemp("", "dagger-pack-trees-")
	if err != nil {
		return fmt.Errorf("create pack temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	pack, err := packCommitTrees(ctx, checkout, tmpDir, commits)
	if errors.Is(err, errHostHistoryUnavailable) {
		return sendErr(HISTORY_UNAVAILABLE, err)
	}
	if err != nil {
		return sendErr(PACK_FAILED, err)
	}

	latest, err := collectCheckoutState(ctx, checkout)
	if err != nil {
		return sendErr(PACK_FAILED, err)
	}
	if latest.digest() != stateDigest {
		return sendErr(CHECKOUT_STATE_MISMATCH, errors.New("checkout state changed while packing"))
	}
	unlock()
	locked = false

	if err := srv.Send(&PackCheckoutResponse{
		Msg: &PackCheckoutResponse_Metadata{
			Metadata: &PackCheckoutMetadata{
				HeadSha:           state.headSHA,
				HeadRef:           state.headRef,
				ObjectFormat:      packTreesObjectFormat(state),
				StateDigest:       stateDigest,
				Remotes:           state.remotes,
				UpstreamRemote:    state.upstreamRemote,
				HasRemoteMetadata: true,
				Shallow:           state.shallow,
				Refs:              state.tagRefs(),
			},
		},
	}); err != nil {
		return fmt.Errorf("send pack metadata: %w", err)
	}
	return sendPackChunks(srv, pack)
}

// tagRefs returns the tag refs the state records.
func (state checkoutState) tagRefs() []*CheckoutRef {
	return slices.DeleteFunc(state.refList(), func(ref *CheckoutRef) bool {
		return !strings.HasPrefix(ref.Name, "refs/tags/")
	})
}

// packTreesObjectFormat is the checkout's object format, sha1 for a git too
// old to say.
func packTreesObjectFormat(state checkoutState) string {
	if state.objectFormat == "" {
		return "sha1"
	}
	return state.objectFormat
}

// packTreesCommits is the sorted commits a request packs: HEAD and the named
// commits, each once. A name is a full lowercase object name of the
// checkout's object format, so the same commits always come out the same.
func packTreesCommits(state checkoutState, named []string) ([]string, error) {
	length := 40
	if packTreesObjectFormat(state) == "sha256" {
		length = 64
	}
	commits := []string{state.headSHA}
	for _, sha := range named {
		if len(sha) != length || strings.Trim(sha, "0123456789abcdef") != "" {
			return nil, fmt.Errorf("%q is not a full %s commit name", sha, packTreesObjectFormat(state))
		}
		commits = append(commits, sha)
	}
	slices.Sort(commits)
	return slices.Compact(commits), nil
}

// packCommitTrees writes a raw pack of the commits, their trees and blobs, and
// returns its path. A commit the checkout does not have is
// errHostHistoryUnavailable. A partial clone fetches the objects it lacks from
// its promisor remote first, in as few requests as it can; git is told never to
// fetch lazily after that, so an object still missing fails the pack at once
// instead of being fetched one request at a time.
func packCommitTrees(ctx context.Context, checkout, scratch string, commits []string) (string, error) {
	// Replacement refs would swap other objects in for the named commits.
	env := []string{"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}
	out, err := runHostGitBytes(ctx, checkout, env, strings.NewReader(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return "", err
	}
	// One line per name, in order: "<name> commit", or "<name> missing" for an
	// object the checkout lacks.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(commits) {
		return "", fmt.Errorf("git cat-file answered %d of %d commits", len(lines), len(commits))
	}
	for i, sha := range commits {
		if lines[i] != sha+" commit" {
			return "", fmt.Errorf("%w: %s is not a commit the checkout has", errHostHistoryUnavailable, sha)
		}
	}

	for round := 0; ; round++ {
		// Objects the checkout lacks are listed without fetching them. Objects
		// below a missing tree are unknown until that tree is here.
		listing, err := runHostGitBytes(ctx, checkout, env, nil,
			append([]string{"rev-list", "--objects", "--no-walk", "--missing=print"}, commits...)...)
		if err != nil {
			return "", err
		}
		var missing []string
		for _, line := range strings.Split(string(listing), "\n") {
			if oid, ok := strings.CutPrefix(line, "?"); ok {
				missing = append(missing, oid)
			}
		}
		if len(missing) == 0 {
			break
		}
		remotes, err := promisorRemotes(ctx, checkout)
		if err != nil {
			return "", err
		}
		if len(remotes) == 0 {
			return "", fmt.Errorf("%d objects of the commits are missing, and the checkout is not a partial clone", len(missing))
		}
		if round == maxPackTreesFetchRounds {
			return "", fmt.Errorf("%d objects of the commits are still missing after %d fetches from %q", len(missing), round, remotes)
		}
		if err := fetchFromPromisors(ctx, checkout, remotes, missing); err != nil {
			return "", err
		}
	}

	pack := filepath.Join(scratch, "trees.pack")
	if err := writeObjectsPack(ctx, checkout, env, commits, pack); err != nil {
		return "", err
	}
	info, err := os.Stat(pack)
	if err != nil {
		return "", err
	}
	if info.Size() > MaxGitPackBytes {
		return "", fmt.Errorf("trees pack size %d exceeds limit %d", info.Size(), MaxGitPackBytes)
	}
	return pack, nil
}

// fetchFromPromisors fetches the missing objects from the promisor remotes, as
// git's own lazy fetch does: all of them from the first remote, and what that
// leaves, or all of them when it cannot be reached, from the next. Each is the
// request git's lazy fetch makes, for all the objects at once. Housekeeping is
// left to the user: reading must not start it.
func fetchFromPromisors(ctx context.Context, checkout string, remotes, missing []string) error {
	var failures []error
	for _, remote := range remotes {
		if _, err := runHostGitBytes(ctx, checkout, nil, strings.NewReader(strings.Join(missing, "\n")+"\n"),
			"-c", "fetch.negotiationAlgorithm=noop", "-c", "maintenance.auto=false", "-c", "gc.auto=0",
			"fetch", remote, "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--filter=blob:none", "--stdin"); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			failures = append(failures, fmt.Errorf("fetch the missing objects from %q: %w", remote, err))
			continue
		}
		var err error
		if missing, err = absentObjects(ctx, checkout, missing); err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
	}
	if len(failures) == 0 {
		return fmt.Errorf("%d objects of the commits are not in any of the promisor remotes %q", len(missing), remotes)
	}
	return errors.Join(failures...)
}

// absentObjects are the objects of names that the checkout does not have, in
// order, found without fetching any.
func absentObjects(ctx context.Context, checkout string, names []string) ([]string, error) {
	out, err := runHostGitBytes(ctx, checkout, []string{"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}, strings.NewReader(strings.Join(names, "\n")+"\n"),
		"cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(names) {
		return nil, fmt.Errorf("git cat-file answered %d of %d objects", len(lines), len(names))
	}
	var absent []string
	for i, name := range names {
		if lines[i] == name+" missing" {
			absent = append(absent, name)
		}
	}
	return absent, nil
}

// promisorRemotes are the remotes a partial clone fetches the objects it lacks
// from, in the order git asks them (promisor-remote.c): the remotes the
// configuration marks remote.<name>.promisor or gives a
// remote.<name>.partialCloneFilter, in the order it names them, then the one
// extensions.partialClone names, last. A clone made by git 2.53 marks its
// remote promisor and has no extension. None is no partial clone.
func promisorRemotes(ctx context.Context, checkout string) ([]string, error) {
	var remotes []string
	// -z, because a value of a filter cannot be told from a key by its spaces.
	out, err := runHostGit(ctx, checkout, "config", "-z", "--get-regexp", `^remote\..+\.(promisor|partialclonefilter)$`)
	if err != nil && !isConfigKeyMissing(err) {
		return nil, err
	}
	for _, entry := range strings.Split(out, "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		name, ok := strings.CutPrefix(key, "remote.")
		if !ok {
			continue
		}
		var marks bool
		if name, ok = strings.CutSuffix(name, ".promisor"); ok {
			marks = !hasValue || configTrue(value)
		} else if name, ok = strings.CutSuffix(name, ".partialclonefilter"); ok {
			// A filter alone makes the remote a promisor, as git reads it.
			marks = true
		}
		if marks && name != "" && !slices.Contains(remotes, name) {
			remotes = append(remotes, name)
		}
	}
	extension, err := runHostGit(ctx, checkout, "config", "--get", "extensions.partialClone")
	if err != nil && !isConfigKeyMissing(err) {
		return nil, err
	}
	if extension = strings.TrimSpace(extension); extension != "" {
		remotes = append(slices.DeleteFunc(remotes, func(name string) bool { return name == extension }), extension)
	}
	return remotes, nil
}

// isConfigKeyMissing reports whether err is git config's exit status 1, "no
// such key".
func isConfigKeyMissing(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// configTrue reads a git configuration boolean, as git does: yes, on, true or
// a number other than zero.
func configTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "yes", "on":
		return true
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	return err == nil && n != 0
}

// writeObjectsPack writes a raw pack of the commits and everything in their
// trees to path: the objects that rev-list names, one set for all the commits,
// are what pack-objects packs.
func writeObjectsPack(ctx context.Context, checkout string, env, commits []string, path string) error {
	revList := hostGitCommand(ctx, checkout, env, append([]string{"rev-list", "--objects", "--no-walk"}, commits...)...)
	packObjects := hostGitCommand(ctx, checkout, env, "pack-objects", "--stdout", "--delta-base-offset")
	var revListErr, packErr bytes.Buffer
	revList.Stderr, packObjects.Stderr = &revListErr, &packErr
	objects, err := revList.StdoutPipe()
	if err != nil {
		return err
	}
	packObjects.Stdin = objects
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	packObjects.Stdout = w
	if err := revList.Start(); err != nil {
		return fmt.Errorf("git rev-list: %w", err)
	}
	if err := packObjects.Start(); err != nil {
		_ = revList.Process.Kill()
		_ = revList.Wait()
		return fmt.Errorf("git pack-objects: %w", err)
	}
	packErrWait := packObjects.Wait()
	listErrWait := revList.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if listErrWait != nil {
		return fmt.Errorf("git rev-list: %w: %s", listErrWait, strings.TrimSpace(revListErr.String()))
	}
	if packErrWait != nil {
		return fmt.Errorf("git pack-objects: %w: %s", packErrWait, strings.TrimSpace(packErr.String()))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return out.Close()
}

// sendPackChunks streams the file at path as chunk messages.
func sendPackChunks(srv interface {
	Send(*PackCheckoutResponse) error
}, path string,
) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open pack: %w", err)
	}
	defer f.Close()
	buf := make([]byte, packCheckoutChunkSize)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if err := srv.Send(&PackCheckoutResponse{Msg: &PackCheckoutResponse_Chunk{Chunk: buf[:n]}}); err != nil {
				return fmt.Errorf("send pack chunk: %w", err)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read pack: %w", err)
		}
	}
}
