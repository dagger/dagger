package schema

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/fsxutil"
	"github.com/dagger/dagger/util/gitutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
)

// A live run takes the caller's defaults from the .env file found up from where
// dagger runs. A workspace that is a commit of the caller's checkout, with or
// without its uncommitted changes, or an edited copy of the live workspace,
// holds that file in its own tree, so its modules take it from there. Each side
// of a comparison of two such workspaces then reads the defaults of its side.

// checkoutWorkspace is a workspace whose files are the calling client's own
// checkout.
type checkoutWorkspace struct {
	// root is the checkout's root on the client's host.
	root string
	// version marks a workspace of a commit, else it is an edited copy of the
	// live workspace.
	version bool
}

// withWorkspaceDotEnv returns the context to load ws's modules with.
func (s *workspaceSchema) withWorkspaceDotEnv(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
) (context.Context, error) {
	wsDigest, err := ws.RecipeDigest(ctx)
	if err != nil {
		return nil, fmt.Errorf("workspace .env: %w", err)
	}
	client, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("workspace .env: %w", err)
	}
	prior := core.WorkspaceDotEnvFromContext(ctx)
	if prior != nil && prior.Workspace == wsDigest.String() && prior.ClientID == client.ClientID {
		return ctx, nil
	}
	env := &core.WorkspaceDotEnv{Workspace: wsDigest.String(), ClientID: client.ClientID}

	checkout, err := asCheckoutWorkspace(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("workspace .env: %w", err)
	}
	if checkout != nil {
		// A .env line runs on the caller's machine, so module code, which can
		// write one, gets none from a workspace's files, and a client with no
		// host has none of its own. Reading a path runs nothing, so
		// checkoutAddressPath doesn't ask who is executing.
		hasHost, err := core.ExecutingClientHasHost(ctx)
		if err != nil {
			return nil, fmt.Errorf("workspace .env: %w", err)
		}
		if !hasHost {
			checkout = nil
		}
	}
	if checkout == nil {
		if prior == nil {
			return ctx, nil
		}
		// Another workspace's lines don't apply to this one.
		return core.ContextWithWorkspaceDotEnv(ctx, env), nil
	}
	if err := s.readCheckoutDotEnv(ctx, ws, wsDigest, checkout, env); err != nil {
		return nil, fmt.Errorf("workspace .env: %w", err)
	}
	ctx = core.ContextWithWorkspaceDotEnv(ctx, env)
	return dagql.WithNamedPerClientCacheScope(ctx, env.Scope), nil
}

// asCheckoutWorkspace reports how ws's files are the checkout of the client ctx
// names, or nil where they aren't.
func asCheckoutWorkspace(ctx context.Context, ws dagql.ObjectResult[*core.Workspace]) (*checkoutWorkspace, error) {
	ref, isRef := ws.Self().SourceGitRef()
	_, edited := ws.Self().OverlayChanges()
	liveCopy := !isRef && edited && ws.Self().ClientLocalBase() && ws.Self().HostPath() != ""
	if !isRef && !liveCopy {
		return nil, nil
	}
	client, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if liveCopy {
		if ws.Self().ClientID != client.ClientID {
			return nil, nil
		}
		return &checkoutWorkspace{root: ws.Self().HostPath()}, nil
	}
	root, err := matchCheckout(ctx, client.ClientID, ws, ref)
	if err != nil || root == "" {
		return nil, err
	}
	return &checkoutWorkspace{root: root, version: true}, nil
}

// matchCheckout is checkoutOfRef for ws, a workspace of ref, remembering the
// checkout it finds (see core.CheckoutRegistry).
func matchCheckout(
	ctx context.Context,
	clientID string,
	ws dagql.ObjectResult[*core.Workspace],
	ref dagql.Result[*core.GitRef],
) (_ string, rerr error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	wsDigest, err := ws.RecipeDigest(ctx)
	if err != nil {
		return "", err
	}
	if root, ok := query.MatchedCheckout(clientID, wsDigest); ok {
		return root, nil
	}
	ctx, span := core.Tracer(ctx).Start(ctx, "matching the workspace to the checkout", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	root, err := checkoutOfRef(ctx, query, clientID, ref)
	if err != nil || root == "" {
		return "", err
	}
	query.RememberMatchedCheckout(clientID, wsDigest, root)
	return root, nil
}

// checkoutOfRef returns the root of clientID's checkout ref is a commit of, or
// "" for a ref of any other repository, such as one given by a URL, made from a
// directory, or holding commits pulled from elsewhere.
func checkoutOfRef(ctx context.Context, query *core.Query, clientID string, ref dagql.Result[*core.GitRef]) (string, error) {
	want := ref.Self()
	if want.Ref == nil || want.Repo.Self() == nil {
		return "", nil
	}
	if _, local := want.Repo.Self().Backend.(*core.LocalGitRepository); !local {
		return "", nil
	}
	checkouts, err := query.CheckoutRepositories(clientID)
	if errors.Is(err, core.ErrSharedRootClientState) {
		return "", nil
	}
	if err != nil || len(checkouts) == 0 {
		return "", err
	}
	wantDigest, err := ref.ContentPreferredDigest(ctx)
	if err != nil {
		return "", err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	for _, checkout := range slices.Backward(checkouts) {
		var repos []dagql.ObjectResult[*core.GitRepository]
		if local, ok := checkout.Repo.Self().Backend.(*core.LocalGitRepository); ok && local.Committed.Self() != nil {
			// The repository a ref's workspace is made of (see committedGitRef).
			committed, err := committedRepository(ctx, srv, local)
			if err != nil {
				return "", err
			}
			repos = append(repos, committed)
		}
		repos = append(repos, checkout.Repo)
		for _, repo := range repos {
			same, err := repositoryHoldsRef(ctx, srv, repo, want.Ref, wantDigest.String())
			if err != nil {
				return "", err
			}
			if same {
				return checkout.Path, nil
			}
		}
	}
	return "", nil
}

// repositoryHoldsRef reports whether repo has the commit want names, and the
// ref there is the one identified by wantDigest.
func repositoryHoldsRef(
	ctx context.Context,
	srv *dagql.Server,
	repo dagql.ObjectResult[*core.GitRepository],
	want *gitutil.Ref,
	wantDigest string,
) (bool, error) {
	local, ok := repo.Self().Backend.(*core.LocalGitRepository)
	if !ok {
		return false, nil
	}
	// A ref named by its commit is made without looking for the commit.
	has, err := local.HasCommit(ctx, want.SHA)
	if err != nil || !has {
		return false, err
	}
	found, err := sameNamedRef(ctx, srv, repo, want)
	if err != nil {
		// The checkout has the commit but not by this name, so this isn't its
		// ref.
		slog.Debug("workspace .env: ref not found in checkout", "ref", want.Name, "error", err)
		return false, nil
	}
	got := found.Self().Ref
	if got == nil || got.Name != want.Name || got.SHA != want.SHA {
		return false, nil
	}
	foundDigest, err := found.ContentPreferredDigest(ctx)
	if err != nil {
		return false, err
	}
	return foundDigest.String() == wantDigest, nil
}

// checkoutAddressPath returns where in ws, from its root, a local address names
// a file of the caller's checkout that ws stands for, or "" where the address is
// to be read from the host.
func checkoutAddressPath(ctx context.Context, ws dagql.ObjectResult[*core.Workspace], address string) (string, error) {
	if ws.Self() == nil {
		return "", nil
	}
	checkout, err := asCheckoutWorkspace(ctx, ws)
	if err != nil || checkout == nil {
		return "", err
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return "", err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return "", fmt.Errorf("engine client: %w", err)
	}
	// A relative path is one from where the client runs, as for host.directory.
	abs, err := bk.AbsPath(ctx, getLocalPath(address))
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", address, err)
	}
	// A path that can't be made relative to the checkout is outside it.
	if rel, err := filepath.Rel(checkout.root, abs); err == nil && filepath.IsLocal(rel) {
		return path.Join("/", filepath.ToSlash(rel)), nil
	}
	return "", nil
}

// readCheckoutDotEnv sets on env what env.ClientID's modules take from the .env
// files of ws, worked out the first time and then remembered (see
// core.CheckoutRegistry).
func (s *workspaceSchema) readCheckoutDotEnv(
	ctx context.Context,
	ws dagql.ObjectResult[*core.Workspace],
	wsDigest digest.Digest,
	checkout *checkoutWorkspace,
	env *core.WorkspaceDotEnv,
) error {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("engine client: %w", err)
	}
	if checkout.version {
		// A version's modules are loaded from its files, apart from the
		// checkout, so they can't find their own .env where a local one does.
		env.ModuleFile = func(ctx context.Context, moduleDir string) (*core.EnvFile, bool, error) {
			return s.checkoutDotEnvAt(ctx, bk, ws.Self(), checkout, path.Join(moduleDir, ".env"))
		}
	}
	read, ok := query.CheckoutDotEnv(env.ClientID, wsDigest)
	if !ok {
		read, err = s.findCheckoutDotEnv(ctx, bk, ws.Self(), checkout)
		if err != nil {
			return err
		}
		// Loads that resolve by name, such as a module installed from Git, are
		// the same call for every workspace: the lines they read set them
		// apart. Salted, as the scope is part of call IDs and the lines can
		// hold secrets. The hash is slow on purpose.
		read.Scope = string(core.SecretHandleFromPlaintext(
			query.SecretSalt(),
			[]byte("workspaceDotEnv\x00"+strings.Join(read.Lines.Environ, "\x00")),
		))
		query.RememberCheckoutDotEnv(env.ClientID, wsDigest, read)
	}
	env.Lines, env.Edited, env.Scope = read.Lines, read.Edited, read.Scope
	return nil
}

// findCheckoutDotEnv reads the .env file a run started where the client runs
// would find, were the checkout as ws has it: the nearest one up to the
// checkout's root, else the one above it on the host.
func (s *workspaceSchema) findCheckoutDotEnv(
	ctx context.Context,
	bk *engineutil.Client,
	ws *core.Workspace,
	checkout *checkoutWorkspace,
) (read core.CheckoutDotEnv, rerr error) {
	ctx, span := core.Tracer(ctx).Start(ctx, "reading the workspace's .env", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	cwd, err := bk.AbsPath(ctx, ".")
	if err != nil {
		return read, fmt.Errorf("client working directory: %w", err)
	}
	rel, err := filepath.Rel(checkout.root, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		read.Lines, err = findUpHostDotEnv(ctx, bk, cwd)
		return read, err
	}
	var candidates []string
	for dir := filepath.ToSlash(rel); ; dir = path.Dir(dir) {
		candidates = append(candidates, path.Join(dir, ".env"))
		if dir == "." {
			break
		}
	}
	read.Edited = !checkout.version && slices.ContainsFunc(candidates, ws.OverlayPathTouched)
	for _, p := range candidates {
		lines, found, err := s.checkoutDotEnvAt(ctx, bk, ws, checkout, p)
		if err != nil {
			return read, fmt.Errorf("%s: %w", p, err)
		}
		if found {
			read.Lines = lines
			return read, nil
		}
	}
	read.Lines, err = findUpHostDotEnv(ctx, bk, filepath.Dir(checkout.root))
	return read, err
}

// checkoutDotEnvAt reads the .env file at p, relative to the workspace's root,
// as ws has it.
func (s *workspaceSchema) checkoutDotEnvAt(
	ctx context.Context,
	bk *engineutil.Client,
	ws *core.Workspace,
	checkout *checkoutWorkspace,
	p string,
) (*core.EnvFile, bool, error) {
	onHost := filepath.Join(checkout.root, p)
	// What a live copy hasn't edited is on the host, where reading it leaves no
	// copy of its secrets on the engine's disk.
	if !checkout.version && !ws.OverlayPathTouched(p) {
		return hostDotEnv(ctx, bk, onHost)
	}
	lines, found, err := s.treeDotEnv(ctx, ws, p)
	if err != nil || found || !checkout.version {
		return lines, found, err
	}
	// Git leaves ignored files out of every commit, so a version has none of its
	// own to compare: the one on the host applies to it too.
	lines, found, err = hostDotEnv(ctx, bk, onHost)
	if err != nil || !found {
		return nil, false, err
	}
	ignored, err := checkoutIgnores(ctx, checkout.root, p)
	if err != nil || !ignored {
		return nil, false, err
	}
	return lines, true, nil
}

var globEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// treeDotEnv reads the .env file at p in the workspace's tree. As on the host,
// only a regular file holds lines: anything else by that name, a symlink too, is
// found and holds none.
func (s *workspaceSchema) treeDotEnv(
	ctx context.Context,
	ws *core.Workspace,
	p string,
) (*core.EnvFile, bool, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, false, err
	}
	// Selecting the one file keeps a Git workspace from being checked out whole.
	// The source alone: a mount over it supplies no defaults (see
	// resolveReadRootfs).
	root, err := s.resolveRootfs(ctx, ws, ".", core.CopyFilter{Include: []string{globEscaper.Replace(p)}}, false)
	if err != nil {
		return nil, false, err
	}
	stat, err := root.Self().Stat(ctx, root, srv, p, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if stat.FileType != core.FileTypeRegular {
		return &core.EnvFile{}, true, nil
	}
	var file dagql.ObjectResult[*core.File]
	if err := srv.Select(ctx, root, &file, dagql.Selector{
		Field: "file",
		Args:  []dagql.NamedInput{{Name: "path", Value: dagql.NewString(p)}},
	}); err != nil {
		return nil, false, err
	}
	contents, err := file.Self().Contents(ctx, file, nil, nil)
	if err != nil {
		return nil, false, err
	}
	lines, err := core.NewEnvFile(true).WithContents(string(contents))
	if err != nil {
		return nil, false, fmt.Errorf("parse: %w", err)
	}
	return lines, true, nil
}

// hostDotEnv reads the .env file at path on the client's host. Anything else by
// that name is found, and holds no lines.
func hostDotEnv(ctx context.Context, bk *engineutil.Client, path string) (*core.EnvFile, bool, error) {
	_, stat, err := core.NewCallerStatFS(bk).Stat(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if stat.FileType != core.FileTypeRegular {
		return &core.EnvFile{}, true, nil
	}
	lines, err := core.ReadCallerEnvFile(ctx, bk, path, int64(stat.Size))
	if err != nil {
		return nil, false, err
	}
	return lines, true, nil
}

// findUpHostDotEnv reads the nearest .env file of start and its parents on the
// client's host, with no lines where there is none.
func findUpHostDotEnv(ctx context.Context, bk *engineutil.Client, start string) (*core.EnvFile, error) {
	dir, found, err := core.Host{}.FindUp(ctx, core.NewCallerStatFS(bk), start, ".env")
	if err != nil {
		return nil, fmt.Errorf("find .env above %s: %w", start, err)
	}
	if !found {
		return &core.EnvFile{}, nil
	}
	lines, found, err := hostDotEnv(ctx, bk, filepath.Join(dir, ".env"))
	if err != nil {
		return nil, err
	}
	if !found {
		return &core.EnvFile{}, nil
	}
	return lines, nil
}

// checkoutIgnores reports whether the checkout's .gitignore files exclude the
// file at p, relative to its root.
func checkoutIgnores(ctx context.Context, root, p string) (bool, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return false, err
	}
	rules := moduleIgnoreFiles(path.Dir(p))
	include := make(dagql.ArrayInput[dagql.String], len(rules))
	for i, rule := range rules {
		include[i] = dagql.String(rule)
	}
	var dir dagql.ObjectResult[*core.Directory]
	if err := srv.Select(ctx, srv.Root(), &dir,
		dagql.Selector{Field: "host"},
		dagql.Selector{Field: "directory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.NewString(root)},
			{Name: "include", Value: include},
			{Name: "noCache", Value: dagql.NewBoolean(true)},
		}},
	); err != nil {
		return false, fmt.Errorf("read .gitignore files: %w", err)
	}
	var ignored bool
	err = dir.Self().Mount(ctx, dir, func(mounted string) error {
		ignored, err = ignoredByRules(mounted, p)
		return err
	})
	return ignored, err
}

// ignoredByRules reports whether the .gitignore files in the directory at root
// exclude the file at p, reading them within root.
func ignoredByRules(root, p string) (bool, error) {
	matcher, err := fsxutil.NewGitIgnoreMatcherInRoot(root)
	if err != nil {
		return false, err
	}
	return matcher.Matches(p, false)
}
