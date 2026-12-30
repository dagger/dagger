package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The engine's canonical view of a local checkout's repository is built by
// the *client's own git*: the client packs the repository (a bundle of HEAD
// plus all branches and tags) and the engine reconstructs a standalone repo
// from it. Host git natively understands every checkout layout - worktrees
// and submodules (whose .git is a pointer file), separate git dirs,
// alternates, partial clones - so the engine never interprets raw .git
// state.

const (
	// gitStateTimeout bounds reading a checkout's ref state.
	gitStateTimeout = 30 * time.Second
	// gitPackTimeout bounds packing a checkout into a bundle. Packing walks
	// and compresses the full history, which on a large repository is not
	// instant.
	gitPackTimeout = 10 * time.Minute
	// packCheckoutChunkSize bounds each streamed bundle message, keeping it
	// well under gRPC's default 4MiB limit.
	packCheckoutChunkSize = 1 << 20

	// maxCheckoutStateResponse and maxPackCheckoutRequest are the largest
	// messages that the engine and the client receive: the engine takes
	// containerd's default, and the client gRPC's own.
	maxCheckoutStateResponse = 16 << 20
	maxPackCheckoutRequest   = 4 << 20
)

// CheckoutState reports a digest identifying the current git state of a local
// checkout: HEAD, the symbolic HEAD, the object format, branch and tag refs,
// named remotes and upstream selection, and where the history of a shallow
// clone is cut. The engine uses it as a cache key:
// a checkout is only re-packed when this state changes, not on every read. On
// request it also reports that state itself, unless it is too large for a
// message.
//
// A checkout with no .git entry at its root reports NOT_A_REPO, which the
// engine degrades to its "no git context" state; a .git that exists but is
// unusable is a broken environment and reports a hard error.
func (s GitAttachable) CheckoutState(ctx context.Context, req *CheckoutStateRequest) (*CheckoutStateResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, gitStateTimeout)
	defer cancel()

	if req.GetCheckoutPath() == "" {
		return newCheckoutStateErrorResponse(INVALID_REQUEST, "checkout path is required"), nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return newCheckoutStateErrorResponse(NOT_FOUND, gitMissingMessage), nil
	}
	if !checkoutHasGitEntry(req.GetCheckoutPath()) {
		return newCheckoutStateErrorResponse(NOT_A_REPO, "no .git entry at checkout root"), nil
	}

	unlock, err := gitCheckoutLocks.lock(ctx, req.GetCheckoutPath())
	if err != nil {
		return newCheckoutStateErrorResponse(TIMEOUT, err.Error()), nil
	}
	defer unlock()

	state, err := collectCheckoutState(ctx, req.GetCheckoutPath())
	if err != nil {
		return newCheckoutStateErrorResponse(UNKNOWN, err.Error()), nil
	}

	stateDigest := state.digest()
	if expected := req.GetExpectedStateDigest(); expected != "" && expected != stateDigest {
		return newCheckoutStateErrorResponse(CHECKOUT_STATE_MISMATCH, fmt.Sprintf("checkout state moved from %s to %s", expected, stateDigest)), nil
	}
	resp := &CheckoutStateResponse{
		Result: &CheckoutStateResponse_StateDigest{StateDigest: stateDigest},
	}
	if req.GetWithMetadata() {
		described, err := state.metadata(ctx, req.GetCheckoutPath())
		if err != nil {
			return newCheckoutStateErrorResponse(UNKNOWN, err.Error()), nil
		}
		describeCheckoutState(resp, req.GetCheckoutPath(), described)
	}
	return resp, nil
}

// describeCheckoutState adds described, the state of checkout, to resp, as far as
// it fits a message. The HEAD commit is left out first: the engine reads it from
// a pack when something asks for it. The state is left out whole when the engine
// couldn't receive its refs, or couldn't send them back for a pack of that state
// (see EarlierCheckoutRequest). The engine then reads the state from a pack,
// which is streamed.
func describeCheckoutState(resp *CheckoutStateResponse, checkout string, described *CheckoutMetadata) {
	resp.Metadata = described
	if resp.Size() > maxCheckoutStateResponse {
		described.HeadCommit = nil
	}
	if resp.Size() > maxCheckoutStateResponse || EarlierCheckoutRequest(checkout, described).Size() > maxPackCheckoutRequest {
		resp.Metadata = nil
	}
}

// EarlierCheckoutRequest asks for a pack of checkout as it was when it was
// described, whether or not it has left that state since. It sends back only
// what a pack is made from (see packEarlierCheckout).
func EarlierCheckoutRequest(checkout string, described *CheckoutMetadata) *PackCheckoutRequest {
	state := &CheckoutMetadata{
		StateDigest:    described.GetStateDigest(),
		HeadSha:        described.GetHeadSha(),
		HeadRef:        described.GetHeadRef(),
		ObjectFormat:   described.GetObjectFormat(),
		Remotes:        described.GetRemotes(),
		UpstreamRemote: described.GetUpstreamRemote(),
		Shallow:        described.GetShallow(),
	}
	for _, ref := range described.GetRefs() {
		state.Refs = append(state.Refs, &CheckoutRef{Name: ref.GetName(), Sha: ref.GetSha()})
	}
	return &PackCheckoutRequest{CheckoutPath: checkout, ExpectedStateDigest: state.StateDigest, State: state}
}

// PackCheckout packs a local checkout's repository into a git bundle of HEAD
// plus all branches and tags, streaming one metadata message followed by the
// bundle's bytes in chunks. A repository with no commits yet (unborn HEAD)
// returns metadata carrying only the branch name, with no bundle. A checkout
// that has left the expected state is packed as it was, when the request says
// what that state is (see packEarlierCheckout).
func (s GitAttachable) PackCheckout(req *PackCheckoutRequest, srv Git_PackCheckoutServer) error {
	ctx, cancel := context.WithTimeout(srv.Context(), gitPackTimeout)
	defer cancel()

	sendErr := func(errorType ErrorInfo_ErrorType, message string) error {
		return srv.Send(&PackCheckoutResponse{
			Msg: &PackCheckoutResponse_Metadata{
				Metadata: &PackCheckoutMetadata{
					Error: &ErrorInfo{Type: errorType, Message: message},
				},
			},
		})
	}

	checkout := req.GetCheckoutPath()
	if checkout == "" {
		return sendErr(INVALID_REQUEST, "checkout path is required")
	}
	if _, err := exec.LookPath("git"); err != nil {
		return sendErr(NOT_FOUND, gitMissingMessage)
	}
	if !checkoutHasGitEntry(checkout) {
		return sendErr(NOT_A_REPO, "no .git entry at checkout root")
	}

	unlock, err := gitCheckoutLocks.lock(ctx, checkout)
	if err != nil {
		return sendErr(TIMEOUT, err.Error())
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	state, err := collectCheckoutState(ctx, checkout)
	if err != nil {
		return sendErr(PACK_FAILED, err.Error())
	}
	stateDigest := state.digest()

	tmpDir, err := os.MkdirTemp("", "dagger-pack-checkout")
	if err != nil {
		return fmt.Errorf("create pack temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	bundlePath := filepath.Join(tmpDir, "checkout.bundle")

	if expected := req.GetExpectedStateDigest(); expected != "" && expected != stateDigest {
		metadata, err := packEarlierCheckout(ctx, checkout, bundlePath, expected, req.GetState())
		if errors.Is(err, errEarlierCheckoutUnavailable) {
			return sendErr(CHECKOUT_STATE_MISMATCH, fmt.Sprintf("checkout state moved from %s to %s: %s", expected, stateDigest, err))
		}
		if err != nil {
			return sendErr(PACK_FAILED, err.Error())
		}
		unlock()
		locked = false
		if err := srv.Send(&PackCheckoutResponse{Msg: &PackCheckoutResponse_Metadata{Metadata: metadata}}); err != nil {
			return fmt.Errorf("send pack metadata: %w", err)
		}
		return sendPackChunks(srv, bundlePath)
	}

	if state.headSHA == "" {
		latest, err := collectCheckoutState(ctx, checkout)
		if err != nil {
			return sendErr(PACK_FAILED, err.Error())
		}
		if latest.digest() != stateDigest {
			return sendErr(CHECKOUT_STATE_MISMATCH, "checkout state changed while packing")
		}
		unlock()
		locked = false
		// Unborn HEAD: nothing to pack; the engine reconstructs an empty
		// repository on the same branch.
		return srv.Send(&PackCheckoutResponse{
			Msg: &PackCheckoutResponse_Metadata{
				Metadata: &PackCheckoutMetadata{
					HeadRef:           state.headRef,
					ObjectFormat:      state.objectFormat,
					StateDigest:       stateDigest,
					Remotes:           state.remotes,
					UpstreamRemote:    state.upstreamRemote,
					HasRemoteMetadata: true,
				},
			},
		})
	}

	// The engine names the ref targets of a reconstruction it already holds;
	// those the checkout also has bound what it needs to receive. A shallow
	// checkout is packed whole: built on an earlier reconstruction, its pack
	// could hold commits whose parents neither of them has.
	haveShas := req.GetHaveShas()
	if len(state.shallow) > 0 {
		haveShas = nil
	}
	haves, err := checkoutHaves(ctx, checkout, haveShas)
	if err != nil {
		return sendErr(PACK_FAILED, err.Error())
	}
	hasBundle, err := writeCheckoutBundle(ctx, checkout, bundlePath, haves)
	if err != nil {
		return sendErr(PACK_FAILED, err.Error())
	}
	latest, err := collectCheckoutState(ctx, checkout)
	if err != nil {
		return sendErr(PACK_FAILED, err.Error())
	}
	if latest.digest() != stateDigest {
		return sendErr(CHECKOUT_STATE_MISMATCH, "checkout state changed while packing")
	}
	unlock()
	locked = false

	var refs []*CheckoutRef
	if len(haves) > 0 {
		refs = state.refList()
	}
	if err := srv.Send(&PackCheckoutResponse{
		Msg: &PackCheckoutResponse_Metadata{
			Metadata: &PackCheckoutMetadata{
				HeadSha:           state.headSHA,
				HeadRef:           state.headRef,
				ObjectFormat:      state.objectFormat,
				StateDigest:       stateDigest,
				Remotes:           state.remotes,
				UpstreamRemote:    state.upstreamRemote,
				HasRemoteMetadata: true,
				RelativeToHaves:   len(haves) > 0,
				Refs:              refs,
				Shallow:           state.shallow,
			},
		},
	}); err != nil {
		return fmt.Errorf("send pack metadata: %w", err)
	}
	if !hasBundle {
		return nil
	}

	bundle, err := os.Open(bundlePath)
	if err != nil {
		return fmt.Errorf("open bundle: %w", err)
	}
	defer bundle.Close()
	buf := make([]byte, packCheckoutChunkSize)
	for {
		n, err := bundle.Read(buf)
		if n > 0 {
			if err := srv.Send(&PackCheckoutResponse{
				Msg: &PackCheckoutResponse_Chunk{Chunk: buf[:n]},
			}); err != nil {
				return fmt.Errorf("send bundle chunk: %w", err)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("read bundle: %w", err)
		}
	}
	return nil
}

// writeCheckoutBundle bundles the checkout's HEAD, branches and tags at
// bundlePath, leaving out what haves reach. It reports false, writing nothing,
// when the refs reach nothing beyond haves: git refuses to create an empty
// bundle.
func writeCheckoutBundle(ctx context.Context, checkout, bundlePath string, haves []string) (bool, error) {
	// Each command reading revisions from stdin gets its own reader.
	exclude := func() io.Reader { return nil }
	if len(haves) > 0 {
		revs := "^" + strings.Join(haves, "\n^") + "\n"
		exclude = func() io.Reader { return strings.NewReader(revs) }
		// Ask first whether the refs reach anything the engine lacks.
		missing, err := runHostGitBytes(ctx, checkout, nil, exclude(), "rev-list", "--objects", "--branches", "--tags", "HEAD", "--stdin")
		if err != nil {
			return false, err
		}
		if len(bytes.TrimSpace(missing)) == 0 {
			return false, nil
		}
	}
	args := []string{"bundle", "create", bundlePath, "--branches", "--tags", "HEAD"}
	if len(haves) > 0 {
		args = append(args, "--stdin")
	}
	if _, err := runHostGitBytes(ctx, checkout, nil, exclude(), args...); err != nil {
		return false, err
	}
	bundleInfo, err := os.Stat(bundlePath)
	if err != nil {
		return false, fmt.Errorf("stat checkout bundle: %w", err)
	}
	if bundleInfo.Size() > MaxGitPackBytes {
		return false, fmt.Errorf("checkout bundle size %d exceeds limit %d", bundleInfo.Size(), MaxGitPackBytes)
	}
	return true, nil
}

// errEarlierCheckoutUnavailable reports that a checkout can't be packed as it
// was in a state that it has left.
var errEarlierCheckoutUnavailable = errors.New("the earlier state can't be packed")

// packEarlierCheckout bundles a checkout at bundlePath as it was in a state that
// it has left since, which described is the client's own answer for. Amending a
// commit, rebasing or deleting a branch leaves objects that nothing refers to
// anymore, and Git keeps those for weeks: the state is packed by the names of its
// objects, whatever the refs are by now. What the checkout gained since is no
// part of the pack.
//
// Nothing of the state is made up. A state that isn't described, that has lost an
// object, or whose history was cut elsewhere than the checkout's is now, is
// errEarlierCheckoutUnavailable.
func packEarlierCheckout(ctx context.Context, checkout, bundlePath, stateDigest string, described *CheckoutMetadata) (*PackCheckoutMetadata, error) {
	if described.GetStateDigest() != stateDigest || described.GetHeadSha() == "" {
		return nil, fmt.Errorf("%w: it is not described", errEarlierCheckoutUnavailable)
	}
	refs := append([]*CheckoutRef{{Name: "HEAD", Sha: described.GetHeadSha()}}, described.GetRefs()...)
	names := make([]string, len(refs))
	for i, ref := range refs {
		names[i] = ref.GetSha()
		if len(names[i]) < 40 || strings.Trim(names[i], "0123456789abcdef") != "" {
			return nil, fmt.Errorf("%q is not an object name", names[i])
		}
	}
	absent, err := absentObjects(ctx, checkout, names)
	if err != nil {
		return nil, err
	}
	if len(absent) > 0 {
		return nil, fmt.Errorf("%w: the checkout no longer has %s", errEarlierCheckoutUnavailable, strings.Join(absent, ", "))
	}
	if err := writeBundleOf(ctx, checkout, bundlePath, described.GetObjectFormat(), refs); err != nil {
		return nil, err
	}
	// The refs of the state name its objects, and the checkout's own boundary
	// says where their history ends. It is read after the history was walked, and
	// a fetch that moved it while that was going on is seen too.
	shallow, err := checkoutShallow(ctx, checkout)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(described.GetShallow(), shallow) {
		return nil, fmt.Errorf("%w: the history of the checkout is cut elsewhere", errEarlierCheckoutUnavailable)
	}
	return &PackCheckoutMetadata{
		HeadSha:           described.GetHeadSha(),
		HeadRef:           described.GetHeadRef(),
		ObjectFormat:      described.GetObjectFormat(),
		StateDigest:       stateDigest,
		Remotes:           described.GetRemotes(),
		UpstreamRemote:    described.GetUpstreamRemote(),
		HasRemoteMetadata: true,
		Shallow:           described.GetShallow(),
	}, nil
}

// writeBundleOf bundles refs, and all they lead to, at bundlePath. git bundle
// names the refs that the repository has. These may not be among them, so the
// bundle is put together here (gitformat-bundle): a header that lists the refs,
// and a pack of their objects.
func writeBundleOf(ctx context.Context, checkout, bundlePath, objectFormat string, refs []*CheckoutRef) error {
	var header, revs strings.Builder
	if objectFormat == "" || objectFormat == "sha1" {
		header.WriteString("# v2 git bundle\n")
	} else {
		header.WriteString("# v3 git bundle\n@object-format=" + objectFormat + "\n")
	}
	for _, ref := range refs {
		header.WriteString(ref.GetSha() + " " + ref.GetName() + "\n")
		revs.WriteString(ref.GetSha() + "\n")
	}
	header.WriteString("\n")

	bundle, err := os.Create(bundlePath)
	if err != nil {
		return fmt.Errorf("create bundle: %w", err)
	}
	defer bundle.Close()
	if _, err := bundle.WriteString(header.String()); err != nil {
		return fmt.Errorf("write bundle: %w", err)
	}
	cmd := hostGitCommand(ctx, checkout, []string{"GIT_NO_REPLACE_OBJECTS=1"}, "pack-objects", "--revs", "--stdout", "--delta-base-offset", "--quiet")
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(revs.String()), bundle, &stderr
	if err := cmd.Run(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("git pack-objects: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	info, err := bundle.Stat()
	if err != nil {
		return fmt.Errorf("stat checkout bundle: %w", err)
	}
	if info.Size() > MaxGitPackBytes {
		return fmt.Errorf("checkout bundle size %d exceeds limit %d", info.Size(), MaxGitPackBytes)
	}
	return bundle.Close()
}

// checkoutState is the raw material of a checkout's state digest and pack
// metadata.
type checkoutState struct {
	headSHA        string // empty on unborn HEAD
	headRef        string // symbolic HEAD, empty when detached
	objectFormat   string
	refs           string // all branch and tag refs with their targets
	remotes        []*CheckoutRemote
	upstreamRemote string
	remoteDigest   string
	shallow        []string // where a shallow clone's history is cut, sorted
}

func (state checkoutState) digest() string {
	remoteJSON, _ := json.Marshal(state.remotes)
	fields := []string{
		state.headSHA,
		state.headRef,
		state.objectFormat,
		state.refs,
		string(remoteJSON),
		state.upstreamRemote,
		state.remoteDigest,
	}
	if len(state.shallow) > 0 {
		fields = append(fields, strings.Join(state.shallow, " "))
	}
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return hex.EncodeToString(sum[:])
}

// metadata is what the state holds, with what its refs and HEAD resolve to in
// checkout. Those are read from the objects that the state names, not by the
// names of the refs, so they are of this state wherever the refs are by now.
// Replacement objects are left out, as they are from a pack.
func (state checkoutState) metadata(ctx context.Context, checkout string) (*CheckoutMetadata, error) {
	metadata := &CheckoutMetadata{
		StateDigest:    state.digest(),
		HeadSha:        state.headSHA,
		HeadRef:        state.headRef,
		ObjectFormat:   state.objectFormat,
		Refs:           state.refList(),
		Remotes:        state.remotes,
		UpstreamRemote: state.upstreamRemote,
		Shallow:        state.shallow,
	}
	if err := resolveCheckoutRefs(ctx, checkout, metadata.Refs); err != nil {
		return nil, err
	}
	if state.headSHA != "" {
		commit, err := runHostGitBytes(ctx, checkout, []string{"GIT_NO_REPLACE_OBJECTS=1"}, nil, "cat-file", "commit", state.headSHA)
		if err != nil {
			return nil, fmt.Errorf("read HEAD commit: %w", err)
		}
		metadata.HeadCommit = commit
	}
	return metadata, nil
}

// resolveCheckoutRefs sets the types of the objects that refs name, and what each
// annotated tag among them leads to. Git's own for-each-ref follows a tag of a
// tag once or to its end, depending on its version. Resolving an object as ^{}
// always follows it to its end, as the refs that a remote advertises do.
func resolveCheckoutRefs(ctx context.Context, checkout string, refs []*CheckoutRef) error {
	if len(refs) == 0 {
		return nil
	}
	var input strings.Builder
	for _, ref := range refs {
		input.WriteString(ref.Sha + "\n" + ref.Sha + "^{}\n")
	}
	out, err := runHostGitBytes(ctx, checkout, []string{"GIT_NO_REPLACE_OBJECTS=1"}, strings.NewReader(input.String()),
		"cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return fmt.Errorf("resolve refs: %w", err)
	}
	objects := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(objects) != 2*len(refs) {
		return fmt.Errorf("resolve refs: got %d objects for %d refs", len(objects), len(refs))
	}
	for i, ref := range refs {
		_, objectType, _ := strings.Cut(objects[2*i], " ")
		peeledSha, peeledType, _ := strings.Cut(objects[2*i+1], " ")
		// A missing object is reported as "<name> missing".
		if objectType == "missing" || peeledType == "missing" {
			return fmt.Errorf("resolve ref %s: the checkout does not have its object %s", ref.Name, ref.Sha)
		}
		ref.ObjectType = objectType
		if objectType == "tag" {
			ref.PeeledSha, ref.PeeledType = peeledSha, peeledType
		}
	}
	return nil
}

// collectCheckoutState gathers a checkout's git state with host git. HEAD not
// resolving to a commit is a legitimate state (unborn HEAD) as long as the
// repository itself is readable, which listing refs verifies.
func collectCheckoutState(ctx context.Context, checkout string) (checkoutState, error) {
	var state checkoutState

	// for-each-ref doubles as the "is this a usable repository" probe: it
	// fails loudly on a broken layout, where the optional probes below
	// tolerate failure for legitimate reasons.
	refs, err := runHostGit(ctx, checkout, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags")
	if err != nil {
		return state, err
	}
	state.refs = strings.TrimSpace(refs)

	// Fails on unborn HEAD (no commits yet).
	if out, err := runHostGit(ctx, checkout, "rev-parse", "-q", "--verify", "HEAD"); err == nil {
		state.headSHA = strings.TrimSpace(out)
	}
	// Fails when HEAD is detached.
	if out, err := runHostGit(ctx, checkout, "symbolic-ref", "-q", "HEAD"); err == nil {
		state.headRef = strings.TrimSpace(out)
	}
	// Not supported by ancient git; the engine defaults to sha1.
	if out, err := runHostGit(ctx, checkout, "rev-parse", "--show-object-format"); err == nil {
		state.objectFormat = strings.TrimSpace(out)
	}
	state.remotes, state.upstreamRemote, state.remoteDigest, err = checkoutRemoteMetadata(ctx, checkout, state.headRef)
	if err != nil {
		return state, err
	}
	state.shallow, err = checkoutShallow(ctx, checkout)
	if err != nil {
		return state, err
	}
	return state, nil
}

// checkoutShallow returns the commits at which the history of a shallow clone
// is cut, sorted, and nothing for a complete history. Git has no command that
// lists them: they are read from the file Git keeps them in, where Git says it
// is. A git that does not know the question answers with something else, and
// the checkout is read as complete.
func checkoutShallow(ctx context.Context, checkout string) ([]string, error) {
	out, err := runHostGit(ctx, checkout, "rev-parse", "--is-shallow-repository", "--git-path", "shallow")
	if err != nil {
		return nil, err
	}
	isShallow, file, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if isShallow != "true" {
		return nil, nil
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(checkout, file)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read shallow boundary: %w", err)
	}
	shallow := strings.Fields(string(data))
	slices.Sort(shallow)
	return slices.Compact(shallow), nil
}

// refList returns the branch and tag refs the state records.
func (state checkoutState) refList() []*CheckoutRef {
	var refs []*CheckoutRef
	for _, line := range strings.Split(state.refs, "\n") {
		name, sha, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		refs = append(refs, &CheckoutRef{Name: name, Sha: sha})
	}
	return refs
}

// checkoutHaves returns the objects among shas that the checkout has. An
// object the checkout lacks cannot bound what it sends: the engine's
// reconstruction may come from an earlier state, or another repository at the
// same path.
func checkoutHaves(ctx context.Context, checkout string, shas []string) ([]string, error) {
	if len(shas) == 0 {
		return nil, nil
	}
	out, err := runHostGitBytes(ctx, checkout, nil, strings.NewReader(strings.Join(shas, "\n")+"\n"),
		"cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	var haves []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// A missing object is reported as "<name> missing".
		if line == "" || strings.HasSuffix(line, " missing") {
			continue
		}
		haves = append(haves, line)
	}
	return haves, nil
}

// checkoutHasGitEntry reports whether the checkout has a .git entry (directory
// or pointer file) at its root. Its absence is the legitimate "not a git
// checkout" state; discovery of an enclosing repository higher up is
// deliberately not attempted, matching how module contexts and workspaces
// define their git-ness by the .git entry at their own root.
func checkoutHasGitEntry(checkout string) bool {
	_, err := os.Lstat(filepath.Join(checkout, ".git"))
	return err == nil
}

func newCheckoutStateErrorResponse(errorType ErrorInfo_ErrorType, message string) *CheckoutStateResponse {
	return &CheckoutStateResponse{
		Result: &CheckoutStateResponse_Error{
			Error: &ErrorInfo{
				Type:    errorType,
				Message: message,
			},
		},
	}
}
