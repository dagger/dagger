package schema

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

var _ SchemaResolvers = &httpSchema{}

type httpSchema struct{}

// httpSessionScopeInput keys an http call, and the resolution of its HTTP
// state, to the session, unless the call names the bytes it returns and has
// nothing to authorize or reach: it has a checksum, no authHeader, nothing in its
// URL that can authorize it and no service host. Those bytes are the same for every
// session and engine, so any of them answers such a call without asking the
// origin.
var httpSessionScopeInput = dagql.ImplicitInput{
	Name: "httpSessionScope",
	Resolver: func(ctx context.Context, args map[string]dagql.Input) (dagql.Input, error) {
		rawURL, hasURL := args["url"].(dagql.String)
		checksum, hasChecksum := httpOptionalArg(args, "checksum")
		_, hasAuthHeader := httpOptionalArg(args, "authHeader")
		_, hasServiceHost := httpOptionalArg(args, "experimentalServiceHost")
		public := hasURL && !core.HTTPURLMayAuthorize(string(rawURL)) && !hasAuthHeader && !hasServiceHost
		// An empty checksum is no checksum (see core.HTTPState.Resolve).
		if public && hasChecksum && checksum != dagql.String("") {
			return dagql.NewString(""), nil
		}
		return dagql.PerSessionInput.Resolver(ctx, args)
	},
}

// A call keyed to its session by this input is made again in a later session.
func init() {
	dagql.SessionScopedInput(httpSessionScopeInput.Name)
}

// httpOptionalArg returns the value of the call's optional argument name, if the
// call has one.
func httpOptionalArg(args map[string]dagql.Input, name string) (dagql.Typed, bool) {
	arg, ok := args[name]
	if !ok {
		return nil, false
	}
	if optional, ok := arg.(dagql.Derefable); ok {
		return optional.Deref()
	}
	return arg, true
}

func (s *httpSchema) Install(srv *dagql.Server) {
	dagql.Fields[*core.Query]{
		dagql.NodeFunc("http", s.http).
			WithInput(httpSessionScopeInput).World(dagql.WorldInherited).Repeatable().
			Doc(`Returns a file containing an http remote url content.`).
			Args(
				dagql.Arg("url").Doc(`HTTP url to get the content from (e.g., "https://docs.dagger.io").`),
				dagql.Arg("name").Doc(`File name to use for the file. Defaults to the last part of the URL.`),
				dagql.Arg("permissions").Doc(`Permissions to set on the file.`),
				dagql.Arg("checksum").Doc(`Expected digest of the downloaded content (e.g., "sha256:...").`).
					View(AfterVersion("v0.21.0")),
				dagql.Arg("authHeader").Doc(`Secret used to populate the Authorization HTTP header`),
				dagql.Arg("experimentalServiceHost").Doc(`A service which must be started before the URL is fetched.`),
			),
		dagql.NodeFunc("_httpState", s.httpState).FollowsFromInputs().
			View(AfterVersion("v0.21.0")).
			IsPersistable().
			Doc(`(Internal-only) Returns a persistent HTTP state object.`).
			Args(
				dagql.Arg("url").Doc(`HTTP url to get the content from.`),
			),
		dagql.NodeFunc("__httpFile", s.httpFile).FollowsFromInputs().
			View(AllVersion).
			IsPersistable().
			Doc(`(Internal-only) Returns the HTTP file identified by its resolved body.`),
	}.Install(srv)

	srv.InstallObject(dagql.NewClass[*core.HTTPState](srv).View(AfterVersion("v0.21.0")))
	dagql.Fields[*core.HTTPState]{
		dagql.NodeFuncWithDynamicInputs("_resolve", s.httpStateResolve, s.httpStateResolveDynamicInputs).World(dagql.WorldInherited).
			View(AfterVersion("v0.21.0")).
			IsPersistable().
			Doc(`(Internal-only) Resolve the HTTP state, once per session unless a checksum names the body, and return the resulting file.`).
			Args(
				dagql.Arg("checksum").Doc(`Expected digest of the downloaded content.`),
				dagql.Arg("permissions").Doc(`Permissions to set on the file.`),
				dagql.Arg("name").Doc(`Resolved file name to use for the file.`),
			),
	}.Install(srv)
}

type httpArgs struct {
	URL                     string
	Name                    dagql.Optional[dagql.String]
	Permissions             dagql.Optional[dagql.Int]
	Checksum                dagql.Optional[dagql.String]
	AuthHeader              dagql.Optional[core.SecretID]
	ExperimentalServiceHost dagql.Optional[core.ServiceID]
}

type httpStateArgs struct {
	URL string
}

type httpStateResolveArgs struct {
	Checksum    dagql.Optional[dagql.String]
	Permissions int
	Name        string
}

func (s *httpSchema) httpPath(args httpArgs) (string, error) {
	if args.Name.Valid {
		return string(args.Name.Value), nil
	}

	parsed, err := url.Parse(args.URL)
	if err != nil {
		return "", err
	}
	filename := filepath.Base(parsed.Path)
	if filename == "" || filename == "." || filename == "/" {
		filename = "index"
	}
	return filename, nil
}

func (s *httpSchema) http(ctx context.Context, parent dagql.ObjectResult[*core.Query], args httpArgs) (inst dagql.ObjectResult[*core.File], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql server: %w", err)
	}

	filename, err := s.httpPath(args)
	if err != nil {
		return inst, err
	}
	permissions := int(args.Permissions.GetOr(dagql.Int(0600)))
	direct := args.AuthHeader.Valid || args.ExperimentalServiceHost.Valid
	if direct || core.HTTPURLMayAuthorize(args.URL) {
		if err := core.RefuseReplay(ctx, "the URL is read through a service or with credentials"); err != nil {
			return inst, err
		}
	}

	if direct {
		// Whether the origin answers depends on the credentials or the service that
		// this caller has, whatever checksum the body must have.
		dagql.MarkUnverifiableRead(ctx)
		authHeader, detach, err := s.resolveHTTPSessionContext(ctx, parent.Self(), srv, args)
		if err != nil {
			return inst, err
		}
		if detach != nil {
			defer detach()
		}

		fetched, err := core.FetchHTTPFile(ctx, parent.Self(), core.FetchHTTPRequestOpts{
			URL:                 args.URL,
			Filename:            filename,
			Permissions:         permissions,
			Checksum:            args.Checksum,
			AuthorizationHeader: authHeader,
			ServiceHost:         args.ExperimentalServiceHost.Valid,
		})
		if err != nil {
			return inst, err
		}
		return s.newHTTPFileResult(ctx, srv, fetched, permissions, args.Checksum)
	}

	if err := srv.Select(ctx, parent, &inst, dagql.Selector{
		Field: "_httpState",
		Args: []dagql.NamedInput{
			{Name: "url", Value: dagql.String(args.URL)},
		},
	}, dagql.Selector{
		Field: "_resolve",
		Args: []dagql.NamedInput{
			{Name: "checksum", Value: args.Checksum},
			{Name: "permissions", Value: dagql.Int(permissions)},
			{Name: "name", Value: dagql.String(filename)},
		},
	}); err != nil {
		return inst, err
	}
	return inst, nil
}

func (s *httpSchema) httpState(ctx context.Context, parent dagql.ObjectResult[*core.Query], args httpStateArgs) (*core.HTTPState, error) {
	return &core.HTTPState{URL: args.URL}, nil
}

// httpStateResolveDynamicInputs keys HTTPState._resolve as
// httpSessionScopeInput keys the http call that makes it. The URL it asks about
// is the receiver's.
func (s *httpSchema) httpStateResolveDynamicInputs(
	ctx context.Context,
	parent dagql.ObjectResult[*core.HTTPState],
	args httpStateResolveArgs,
	req *dagql.CallRequest,
) error {
	scope, err := httpSessionScopeInput.Resolver(ctx, map[string]dagql.Input{
		"url":      dagql.NewString(parent.Self().URL),
		"checksum": args.Checksum,
	})
	if err != nil {
		return err
	}
	return req.SetImplicitInput(ctx, httpSessionScopeInput.Name, scope)
}

func (s *httpSchema) httpStateResolve(ctx context.Context, parent dagql.ObjectResult[*core.HTTPState], args httpStateResolveArgs) (inst dagql.ObjectResult[*core.File], err error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dagql server: %w", err)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return inst, fmt.Errorf("engine cache: %w", err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, fmt.Errorf("current query: %w", err)
	}
	fetched, err := parent.Self().Resolve(ctx, query, args.Checksum, args.Permissions, args.Name)
	if err != nil {
		return inst, err
	}
	defer func() { err = errors.Join(err, fetched.File.OnRelease(context.WithoutCancel(ctx))) }()
	if err := cache.SyncResultSnapshotOwnerLeases(ctx, parent); err != nil {
		return inst, fmt.Errorf("sync http state snapshot owner leases: %w", err)
	}
	err = srv.Select(ctx, srv.Root(), &inst, dagql.Selector{
		Field: "__httpFile",
		Args: []dagql.NamedInput{
			{Name: "url", Value: dagql.String(parent.Self().URL)},
			{Name: "bodyDigest", Value: dagql.String(fetched.ContentDigest.String())},
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "permissions", Value: dagql.Int(args.Permissions)},
			{Name: "checksum", Value: args.Checksum},
			{Name: "lastModified", Value: dagql.String(fetched.LastModified)},
			{Name: "platform", Value: fetched.File.Platform},
		},
	})
	return inst, err
}

type httpFileArgs struct {
	URL          string
	BodyDigest   string
	Name         string
	Permissions  int
	Checksum     dagql.Optional[dagql.String]
	LastModified string
	Platform     core.Platform
}

func (s *httpSchema) httpFile(ctx context.Context, _ dagql.ObjectResult[*core.Query], args httpFileArgs) (inst dagql.ObjectResult[*core.File], err error) {
	bodyDigest, err := digest.Parse(args.BodyDigest)
	if err != nil {
		return inst, fmt.Errorf("HTTP File body digest: %w", err)
	}
	if bodyDigest.Algorithm() != digest.SHA256 {
		return inst, fmt.Errorf("HTTP File body digest must be SHA-256")
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	file := &core.File{
		Platform: args.Platform,
		File:     new(core.LazyAccessor[string, *core.File]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.File]),
		Lazy:     &core.FileHTTPResolveLazy{LazyState: core.NewLazyState(), URL: args.URL, Filename: args.Name, Permissions: args.Permissions, Checksum: args.Checksum, BodyDigest: bodyDigest, LastModified: args.LastModified},
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, file)
	if err != nil {
		return inst, err
	}
	outputDigest := hashutil.HashStrings(args.Name, fmt.Sprint(args.Permissions), bodyDigest.String(), args.LastModified, string(args.Checksum.GetOr(dagql.String(""))))
	return inst.WithContentDigest(ctx, outputDigest)
}

func (s *httpSchema) resolveHTTPSessionContext(
	ctx context.Context,
	query *core.Query,
	srv *dagql.Server,
	args httpArgs,
) (authHeader string, detach func(), err error) {
	if args.AuthHeader.Valid {
		secret, err := args.AuthHeader.Value.Load(ctx, srv)
		if err != nil {
			return "", nil, err
		}
		authHeaderRaw, err := secret.Self().Plaintext(ctx)
		if err != nil {
			return "", nil, err
		}
		authHeader = string(authHeaderRaw)
	}

	if args.ExperimentalServiceHost.Valid {
		svc, err := args.ExperimentalServiceHost.Value.Load(ctx, srv)
		if err != nil {
			return "", nil, err
		}
		svcDig, err := svc.ContentPreferredDigest(ctx)
		if err != nil {
			return "", nil, err
		}
		host, err := svc.Self().Hostname(ctx, svcDig)
		if err != nil {
			return "", nil, err
		}
		binding := core.ServiceBinding{
			Service:  svc,
			Hostname: host,
		}
		svcs, err := query.Services(ctx)
		if err != nil {
			return "", nil, fmt.Errorf("failed to get services: %w", err)
		}
		detach, _, err = svcs.StartBindings(ctx, []core.ServiceBinding{binding})
		if err != nil {
			return "", nil, err
		}
	}

	return authHeader, detach, nil
}

func (s *httpSchema) newHTTPFileResult(
	ctx context.Context,
	srv *dagql.Server,
	fetched *core.HTTPFetchResult,
	permissions int,
	checksum dagql.Optional[dagql.String],
) (inst dagql.ObjectResult[*core.File], err error) {
	filePath, _ := fetched.File.File.Peek()
	outputDigest := hashutil.HashStrings(
		filePath,
		fmt.Sprint(permissions),
		fetched.ContentDigest.String(),
		fetched.LastModified,
		string(checksum.GetOr(dagql.String(""))),
	)
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, srv, fetched.File)
	if err != nil {
		_ = fetched.File.OnRelease(context.WithoutCancel(ctx))
		return inst, err
	}
	inst, err = inst.WithContentDigest(ctx, outputDigest)
	if err != nil {
		_ = fetched.File.OnRelease(context.WithoutCancel(ctx))
		return inst, err
	}
	return inst, nil
}

func parseChecksumArg(checksum *string) (digest.Digest, error) {
	if checksum == nil || *checksum == "" {
		return "", nil
	}
	parsed, err := digest.Parse(*checksum)
	if err != nil {
		return "", fmt.Errorf("invalid checksum %q: %w", *checksum, err)
	}
	return parsed, nil
}
