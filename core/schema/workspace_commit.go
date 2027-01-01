package schema

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/hashutil"
	"go.opentelemetry.io/otel/trace"
)

type workspaceWithCommitArgs struct {
	Changes     dagql.ID[*core.Changeset]
	Message     string
	Date        string
	AuthorName  dagql.Optional[dagql.String]
	AuthorEmail dagql.Optional[dagql.String]
	Signoff     bool `default:"false"`
}

func (args workspaceWithCommitArgs) opts() (core.GitCommitOpts, error) {
	opts := core.GitCommitOpts{
		Message: args.Message, Date: args.Date, Signoff: args.Signoff,
		AuthorName: args.AuthorName.Value.String(), AuthorEmail: args.AuthorEmail.Value.String(),
	}
	if _, err := time.Parse(time.RFC3339, args.Date); err != nil {
		return opts, fmt.Errorf("withCommit date must be RFC3339: %w", err)
	}
	if strings.TrimSpace(args.Message) == "" || strings.ContainsRune(args.Message, 0) {
		return opts, fmt.Errorf("withCommit message must be nonempty and contain no NUL")
	}
	if opts.AuthorName == "" {
		opts.AuthorName = "Dagger"
	}
	if opts.AuthorEmail == "" {
		opts.AuthorEmail = "dagger@localhost"
	}
	if err := validateWorkspaceGitAuthor(opts.AuthorName, opts.AuthorEmail); err != nil {
		return opts, err
	}
	return opts, nil
}

func (args workspaceWithCommitArgs) selectors() []dagql.NamedInput {
	return []dagql.NamedInput{
		{Name: "changes", Value: args.Changes},
		{Name: "message", Value: dagql.NewString(args.Message)},
		{Name: "date", Value: dagql.NewString(args.Date)},
		{Name: "authorName", Value: args.AuthorName},
		{Name: "authorEmail", Value: args.AuthorEmail},
		{Name: "signoff", Value: dagql.NewBoolean(args.Signoff)},
	}
}

// withCommit crosses the host approval boundary once, then returns a composition
// over a frozen receiver. The cached helper never captures host state, and no
// effectful withCommit/snapshot call is retained in the resulting recipe.
func (s *workspaceSchema) withCommit(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args workspaceWithCommitArgs) (inst dagql.ObjectResult[*core.Workspace], err error) {
	if _, err := args.opts(); err != nil {
		return inst, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if !args.AuthorName.Valid || !args.AuthorEmail.Valid {
		name, email, err := workspaceGitAuthor(ctx)
		if err != nil {
			return inst, err
		}
		if !args.AuthorName.Valid {
			args.AuthorName = dagql.Opt(dagql.NewString(name))
		}
		if !args.AuthorEmail.Valid {
			args.AuthorEmail = dagql.Opt(dagql.NewString(email))
		}
		// Reselect with explicit identity so neither cached commit helpers nor
		// recipe replay depend on the caller's ambient Git configuration.
		err = srv.Select(ctx, parent, &inst, dagql.Selector{Field: "withCommit", Args: args.selectors()})
		return inst, err
	}

	frozen, err := s.freeze(ctx, parent)
	if err != nil {
		return inst, err
	}

	var changes dagql.ObjectResult[*core.Changeset]
	if err := srv.Select(ctx, frozen, &changes,
		dagql.Selector{Field: "git"}, dagql.Selector{Field: "uncommitted"},
	); err != nil {
		return inst, err
	}
	opts, err := args.opts()
	if err != nil {
		return inst, err
	}
	incoming, err := args.Changes.Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	var head dagql.ObjectResult[*core.GitRef]
	if err := srv.Select(ctx, frozen, &head, dagql.Selector{Field: "git"}, dagql.Selector{Field: "head"}); err != nil {
		return inst, err
	}
	workingOnHead, err := core.GitCommitChangesetNativeBase(ctx, head, changes.Self())
	if err != nil {
		return inst, err
	}
	incomingOnHead, err := core.GitCommitChangesetNativeBase(ctx, head, incoming.Self())
	if err != nil {
		return inst, err
	}
	var working dagql.ObjectResult[*core.Changeset]
	if workingOnHead && incomingOnHead {
		// A Git-backed overlay already compares the complete approved source
		// tree against this HEAD. Preserve that delta instead of applying it
		// to HEAD and computing the same changes again. This is provenance
		// reuse, not a shortcut around Git reconciliation or normalization.
		working = changes
	} else {
		// An empty uncommitted changeset may have an empty After tree. Apply
		// the delta to HEAD to recover the complete source tree, excluding
		// mounts, and reconcile off-baseline input against its own base.
		changesID, err := changes.ID()
		if err != nil {
			return inst, err
		}
		var workingTree dagql.ObjectResult[*core.Directory]
		if err := srv.Select(ctx, head, &workingTree,
			dagql.Selector{Field: "tree", Args: []dagql.NamedInput{{Name: "discardGitDir", Value: dagql.NewBoolean(true)}}},
			dagql.Selector{Field: "withChanges", Args: []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](changesID)}}},
		); err != nil {
			return inst, err
		}
		beforeID, err := incoming.Self().Before.ID()
		if err != nil {
			return inst, err
		}
		if err := srv.Select(ctx, workingTree, &working, dagql.Selector{
			Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](beforeID)}},
		}); err != nil {
			return inst, err
		}
	}
	// Merge the same delta into the approved working tree as well as HEAD.
	// Restoring the old tree after committing would undo off-baseline input.
	var mergedAfter dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, working, &mergedAfter, dagql.Selector{Field: "__mergeForWorkspaceCommit", Args: []dagql.NamedInput{
		{Name: "changes", Value: args.Changes},
	}}); err != nil {
		return inst, fmt.Errorf("apply commit changes to working tree: %w", err)
	}
	commitArgs := gitRefWithCommitArgs{Changes: args.Changes, Message: opts.Message, Date: opts.Date, AuthorName: opts.AuthorName, AuthorEmail: opts.AuthorEmail, Signoff: opts.Signoff}
	var committed dagql.ObjectResult[*core.GitRef]
	if err := srv.Select(ctx, head, &committed, dagql.Selector{Field: "withCommit", Args: commitArgs.selectors()}); err != nil {
		return inst, err
	}
	if err := srv.Select(ctx, committed, &inst,
		dagql.Selector{Field: "asWorkspace", Args: []dagql.NamedInput{
			{Name: "cwd", Value: dagql.NewString(frozen.Self().Cwd)},
		}},
	); err != nil {
		return inst, err
	}

	// Only the difference between the merged working tree and new HEAD remains
	// pending. Compatible unselected edits and incoming content both survive.
	var newBase dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, inst, &newBase, dagql.Selector{
		Field: "directory", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString("/")}},
	}); err != nil {
		return inst, err
	}
	baseID, err := newBase.ID()
	if err != nil {
		return inst, err
	}
	var remaining dagql.ObjectResult[*core.Changeset]
	if err := srv.Select(ctx, mergedAfter, &remaining, dagql.Selector{
		Field: "changes", Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](baseID)}},
	}); err != nil {
		return inst, err
	}
	remainingID, err := remaining.ID()
	if err != nil {
		return inst, err
	}
	var overlaid dagql.ObjectResult[*core.Workspace]
	if err := srv.Select(ctx, inst, &overlaid, dagql.Selector{
		Field: "withChanges", Args: []dagql.NamedInput{{Name: "changes", Value: dagql.NewID[*core.Changeset](remainingID)}},
	}); err != nil {
		return inst, err
	}
	return checkpointWorkspaceMetadataComposition(ctx, srv, overlaid, frozen.Self(), frozen.Self().SelectedEnv())
}

// changesetMergeForWorkspaceCommit keeps the native reconciliation result on a
// deterministic private recipe over the approved inputs. It never captures host
// state and does not change the general Directory/Changeset merge contract.
func (s *directorySchema) changesetMergeForWorkspaceCommit(ctx context.Context, parent dagql.ObjectResult[*core.Changeset], args struct {
	Changes dagql.ID[*core.Changeset]
}) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	incoming, err := args.Changes.Load(ctx, srv)
	if err != nil {
		return inst, err
	}
	dir, err := newChangesetMergeDirectory(ctx, &core.DirectoryMergeChangesetsLazy{
		Parent:    parent,
		Changes:   []dagql.ObjectResult[*core.Changeset]{incoming},
		Workspace: true,
	})
	if err != nil {
		return inst, err
	}
	return dagql.NewObjectResultForCurrentCall(ctx, srv, dir)
}

type workspaceGitDirectoryArgs struct {
	// Tags is the listing that the directory's tags are chosen from.
	Tags dagql.Optional[core.JSONValueID] `internal:"true"`
	// Checkout is what names the checkout that the directory is of (gitTreeManifest),
	// or "" for one with no such name.
	Checkout string `internal:"true" default:""`
}

// workspaceGitDirectoryCacheKey has the call take the tags that the repository
// lists now, and names the directory by its checkout, as captureGitTreeTags does
// for the checkout itself. The call takes that name too: the workspace of a client
// says which checkout is its, and not what HEAD is there.
func (s *workspaceSchema) workspaceGitDirectoryCacheKey(ctx context.Context, parent dagql.ObjectResult[*core.WorkspaceGit], args workspaceGitDirectoryArgs, req *dagql.CallRequest) error {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	head, err := workspaceGitCheckoutRef(ctx, srv, parent)
	if err != nil {
		return err
	}
	checkout, err := gitTreeTagsInput(ctx, req, gitTreeOfRef(head, 0, true), args.Tags)
	if err != nil {
		return err
	}
	if checkout == "" {
		return nil
	}
	withManifestDigest(req, hashutil.HashStrings("directory", checkout.String(), ".git"))
	return req.SetArgInput(ctx, "checkout", dagql.NewString(checkout.String()), false)
}

func (s *workspaceSchema) workspaceGitDirectory(ctx context.Context, parent dagql.ObjectResult[*core.WorkspaceGit], args workspaceGitDirectoryArgs) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	headCtx := ctx
	if args.Checkout != "" {
		// The key of the call names what this finds.
		headCtx = dagql.WithoutWorldReads(ctx)
	}
	head, err := workspaceGitCheckoutRef(headCtx, srv, parent)
	if err != nil {
		return inst, err
	}
	listed, tags, err := loadGitTags(ctx, srv, head.Self().Repo, true, args.Tags)
	if err != nil {
		return inst, err
	}
	if args.Checkout != "" {
		checkout, err := gitTreeManifest(ctx, gitTreeOfRef(head, 0, true), &listed)
		if err != nil {
			return inst, err
		}
		if checkout.String() != args.Checkout {
			// HEAD moved since the call was named by it.
			dagql.DeclineReuse(ctx)
		}
	}
	return selectTaggedCheckout(ctx, srv, head, tags,
		dagql.Selector{Field: "directory", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString(".git")}}},
	)
}

// workspaceGitCheckoutRef is the ref that a checkout of the workspace is of.
func workspaceGitCheckoutRef(ctx context.Context, srv *dagql.Server, parent dagql.ObjectResult[*core.WorkspaceGit]) (head dagql.ObjectResult[*core.GitRef], _ error) {
	if err := srv.Select(ctx, parent, &head, dagql.Selector{Field: "head"}); err != nil {
		return head, fmt.Errorf("workspace Git checkout requires a HEAD commit: %w", err)
	}
	return head, nil
}

func (s *workspaceSchema) workspaceGitFullCheckout(ctx context.Context, parent dagql.ObjectResult[*core.WorkspaceGit], _ struct{}) (inst dagql.ObjectResult[*core.Directory], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	head, err := workspaceGitCheckoutRef(ctx, srv, parent)
	if err != nil {
		return inst, err
	}
	// Cache the retained full checkout on the resolved GitRef, not on workspace
	// state: public trees and workspaces with pending edits share its snapshot.
	err = srv.Select(ctx, head, &inst, dagql.Selector{Field: "__fullCheckout"})
	return inst, err
}

// workspaceGitCheckout materializes HEAD once, with full history and Git
// metadata regardless of the public repository's shallow/discard-Git defaults.
// It has no tags: what is stored of it takes core.GitStorageCheckout.
func workspaceGitCheckout(ctx context.Context, srv *dagql.Server, ws dagql.ObjectResult[*core.Workspace]) (inst dagql.ObjectResult[*core.Directory], err error) {
	err = srv.Select(ctx, ws, &inst,
		dagql.Selector{Field: "git"},
		dagql.Selector{Field: "__checkout"},
	)
	return inst, err
}

func validateWorkspaceGitAuthor(name, email string) error {
	if strings.ContainsAny(name, "\x00\r\n<>") || strings.ContainsAny(email, "\x00\r\n<>") {
		return fmt.Errorf("git author name and email must not contain NUL, newlines, or angle brackets")
	}
	return nil
}

// workspaceGitAuthor resolves the identity of a commit made without an explicit
// author: the owning client's effective Git configuration at its working
// directory. Outside a checkout, Git uses system/global config.
//
// The owner is the trusted client before the first module boundary below the
// nearest client owning its host (see Server.AuthorizeGitIdentity): module
// and SDK clients run with inert session attachables (the engine denies them
// host access by design), so a commit made from module code — an agent's
// commit tool, for example — samples the identity of the client that called
// it. Sharing it with an agent or a module takes the owner's approval (see
// Server.AuthorizeGitIdentity). Unset fields default to Dagger
// <dagger@localhost>. When the owner does not share it, the commit is made as
// whoever asked instead (see notSharedGitAuthor).
func workspaceGitAuthor(ctx context.Context) (string, string, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", "", err
	}
	identity, err := query.AuthorizeGitIdentity(ctx)
	if err != nil {
		if !errors.Is(err, core.ErrGitIdentityNotShared) {
			return "", "", fmt.Errorf("resolve Git author: %w", err)
		}
		// Not sharing an identity means "don't attribute this commit to me",
		// not "don't commit": commit as whoever asked. To fail the commit
		// instead, return the error here.
		name, email := notSharedGitAuthor(ctx, err)
		return name, email, nil
	}
	name, email := identity.Name, identity.Email
	if name == "" {
		name = workspaceDefaultGitAuthorName
	}
	if email == "" {
		email = workspaceDefaultGitAuthorEmail
	}
	return name, email, nil
}

// The identity commits are made as when the owner's is not set, or not shared
// outside a trace.
const (
	workspaceDefaultGitAuthorName  = "Dagger"
	workspaceDefaultGitAuthorEmail = "dagger@localhost"
)

// notSharedGitAuthor is who a commit is attributed to when the owner did not
// share their Git identity (err, wrapping core.ErrGitIdentityNotShared): the
// agent that asked, as <agent>@<trace ID>, named for the agent. Without an
// agent, the module asking stands in for it, then "dagger". The trace ID (32
// hex digits) ties the commit to the run that made it, where the trace shows
// what the agent did; without a trace, the commit is made as Dagger
// <dagger@localhost>.
//
// The identity names the run, so nothing carrying it may be reused for
// another: Workspace.withCommit and withCommitsFrom are never cached, and
// record it explicitly in the recipe they reselect with, while a module
// function that asked is never reused at all (see
// core.FunctionCall.MarkOwnerSecretRead).
func notSharedGitAuthor(ctx context.Context, err error) (string, string) {
	traceID := trace.SpanContextFromContext(ctx).TraceID()
	if !traceID.IsValid() {
		return workspaceDefaultGitAuthorName, workspaceDefaultGitAuthorEmail
	}
	var askers []string
	var notShared *core.GitIdentityNotSharedError
	if errors.As(err, &notShared) {
		askers = append(askers, notShared.Agent, notShared.Module)
	}
	name, local := workspaceDefaultGitAuthorName, "dagger"
	for _, asker := range askers {
		if n := gitAuthorName(asker); n != "" {
			name = n
			break
		}
	}
	for _, asker := range askers {
		if l := gitEmailLocalPart(asker); l != "" {
			local = l
			break
		}
	}
	return name, local + "@" + traceID.String()
}

// gitAuthorName is s as a commit author name: without the characters a name
// must not hold (see validateWorkspaceGitAuthor), its whitespace collapsed.
func gitAuthorName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '<' || r == '>' || r == 0:
			return -1
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// gitEmailLocalPart is s as an email address's local part: letters, digits,
// '.', '_', '+' and '-', anything else replaced with '-', no leading,
// trailing or repeated separators, at most 64 bytes.
func gitEmailLocalPart(s string) string {
	var b strings.Builder
	var pending byte // the separator owed before the next kept character
	for _, r := range s {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)), r == '_', r == '+':
			if pending != 0 && b.Len() > 0 {
				b.WriteByte(pending)
			}
			pending = 0
			b.WriteRune(r)
		case r == '.':
			pending = '.'
		case pending == 0:
			pending = '-'
		}
	}
	local := b.String()
	if len(local) > 64 {
		local = strings.TrimRight(local[:64], ".-")
	}
	return local
}
