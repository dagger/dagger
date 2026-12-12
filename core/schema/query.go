package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/introspection"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/secretprovider"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

type querySchema struct{}

var _ SchemaResolvers = &querySchema{}

func (s *querySchema) Install(srv *dagql.Server) {
	installCoreInterfaces(srv)
	introspection.Install[*core.Query](srv)
	dagql.Fields[*core.Query]{
		// Augment introspection with an API that returns the current schema serialized to
		// JSON and written to a core.File. This is currently used internally for calling
		// module SDKs and is thus hidden the same way the rest of introspection is hidden
		// (via the magic __ prefix).
		dagql.NodeFunc("__schemaJSONFile", s.schemaJSONFile).
			// The JSON includes __schemaVersion, so keep results distinct per view
			// even when the visible schema AST is otherwise identical.
			View(AllVersion).
			IsPersistable().
			WithInput(dagql.CurrentSchemaInput).
			WithInput(core.EngineDefaultPlatformImplicitInput).
			Doc("Get the current schema as a JSON file.").
			Args(
				dagql.Arg("hiddenTypes").Doc("Types to hide from the schema JSON file."),
				dagql.Arg("hiddenFields").Doc("Fields to hide from the schema JSON file, formatted as Type.field."),
			),
		dagql.NodeFunc("_remoteGitMirror", s.remoteGitMirror).
			View(AfterVersion("v0.21.0")).
			IsPersistable().
			Doc(`(Internal-only) Returns the persistent bare git mirror for a remote URL.`).
			Args(
				dagql.Arg("remoteURL").Doc("Normalized remote repository URL."),
				dagql.Arg("blobless").View(AfterVersion("v1.0.0-beta.26")).Doc("A separate partial clone of the remote, holding only the file contents asked for."),
			),
		dagql.NodeFunc("_clientFilesyncMirror", s.clientFilesyncMirror).
			View(AfterVersion("v0.21.0")).
			IsPersistable().
			Doc(`(Internal-only) Returns the persistent filesync mirror for a stable client and drive.`).
			Args(
				dagql.Arg("stableClientID").Doc("Stable client identifier."),
				dagql.Arg("drive").Doc("Drive prefix for Windows clients; empty otherwise."),
			),
	}.Install(srv)

	srv.InstallScalar(core.JSON{})
	srv.InstallScalar(core.Void{})

	srv.InstallObject(dagql.NewClass[*core.RemoteGitMirror](srv).View(AfterVersion("v0.21.0")))
	srv.InstallObject(dagql.NewClass[*core.ClientFilesyncMirror](srv).View(AfterVersion("v0.21.0")))
	dagql.Fields[*core.RemoteGitMirror]{}.Install(srv)
	dagql.Fields[*core.ClientFilesyncMirror]{}.Install(srv)

	core.NetworkProtocols.Install(srv)
	core.RegistryProtocols.Install(srv, AfterVersion("v1.0.0-0"))
	core.ImageLayerCompressions.Install(srv)
	core.ImageMediaTypesEnum.Install(srv)
	core.CacheSharingModes.Install(srv)
	core.TypeDefKinds.Install(srv)
	core.ModuleSourceKindEnum.Install(srv)
	core.ReturnTypesEnum.Install(srv)
	core.ModuleSourceExperimentalFeatures.Install(srv)
	core.FunctionCachePolicyEnum.Install(srv)

	dagql.MustInputSpec(PipelineLabel{}).Install(srv)
	dagql.MustInputSpec(core.PortForward{}).Install(srv)
	dagql.MustInputSpec(core.BuildArg{}).Install(srv)

	dagql.Fields[core.EnvVariable]{}.Install(srv)

	dagql.Fields[core.Port]{}.Install(srv)

	dagql.Fields[Label]{}.Install(srv)
	dagql.Fields[HealthcheckConfig]{}.Install(srv)

	dagql.Fields[*core.Query]{
		dagql.Func("pipeline", s.pipeline).
			View(BeforeVersion("v0.13.0")).
			Deprecated("Explicit pipeline creation is now a no-op").
			Doc("Creates a named sub-pipeline.").
			Args(
				dagql.Arg("name").Doc("Name of the sub-pipeline."),
				dagql.Arg("description").Doc("Description of the sub-pipeline."),
				dagql.Arg("labels").Doc("Labels to apply to the sub-pipeline."),
			),

		dagql.Func("version", s.version).
			Doc(`Get the current Dagger Engine version.`),

		dagql.Func("__recipeDifferences", s.recipeDifferences).
			View(AllVersion).
			DoNotCache("Reads the cache as it is when asked.").
			Doc("(Internal-only) Say where the recipes that made two objects part.",
				"Each pair of IDs, one from a and one from b, gets one answer in the order given: the inputs where the recipes differ, each with the calls that lead to it and, for two objects, a handle to each. Nothing is evaluated, and no value an input was given is shown.").
			Args(
				dagql.Arg("a").Doc("Handles to the objects on the first side."),
				dagql.Arg("b").Doc("Handles to the objects on the second side, as many as the first."),
			),

		dagql.Func("currentTimestamp", s.currentTimestamp).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Returns the live current time").
			Doc(`The current UTC time in RFC3339 format. Never cached.`),

		dagql.Func("setSessionTitle", s.setSessionTitle).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Mutates the calling session's title.").
			Experimental("Session APIs are likely to change.").
			Doc(`Name the current session.`,
				`The title renames the session wherever its telemetry is shown (the
				calling client's primary span, e.g. the CLI's command span) and labels
				its engine archive, as listed by dagger agent --resume. The latest
				title wins. Only the session's main client may set it.`).
			Args(
				dagql.Arg("title").Doc(`The title, sanitized to a single printable line.`),
			),

		dagql.Func("shareHost", s.shareHost).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache("Registers the calling client with the engine.").
			Experimental("Host sharing APIs are likely to change.").
			Doc(`Share the calling client's host with other clients of this engine.`,
				`The host of a client is its machine: files, secrets, sockets,
				network tunnels, credentials, and its user-level
				configuration. The engine returns the calling client's host ID, which
				the client proves with its host key. A client that connects with
				this ID runs on the shared host, as a guest: the calling client
				serves the host requests of the guest. The share ends when the
				calling client's session ends. Only a session's main client may
				share its host, and only one time.`).
			Args(
				dagql.Arg("only").Doc(`Lend only these parts of the host: "files",
					"secrets", "network", "git", "docker", or the name of a
					secret provider ("op", "vault"). A guest uses its own host for the
					other parts. In every share, a guest keeps its own terminal,
					prompts and standard streams.`),
			),

		dagql.Func("guestSessions", s.guestSessions).
			View(AfterVersion("v1.0.0-0")).
			WithInput(dagql.PerCallInput).
			NotReplayable("Reads live engine state.").
			Experimental("Host sharing APIs are likely to change.").
			Doc(`List the guest sessions of the calling client's shared host.`,
				`The client that shares its host sees every guest session. A guest
				sees the other sessions that its own host started on the shared
				host, so that it can attach to them.`),
	}.Install(srv)

	dagql.Fields[core.GuestSession]{}.Install(srv)
}

func (s *querySchema) shareHost(ctx context.Context, parent *core.Query, args struct {
	Only dagql.Optional[dagql.ArrayInput[dagql.String]]
}) (dagql.String, error) {
	// Without the argument, the share lends every part: only stays nil.
	var only []string
	if args.Only.Valid {
		only = []string{}
		for _, part := range args.Only.Value {
			part := strings.ToLower(strings.TrimSpace(part.String()))
			if !slices.Contains(engine.HostParts, part) && !slices.Contains(secretprovider.Schemes(), part) {
				return "", fmt.Errorf("only: %q is not a part of the host (%s) or a secret provider (%s)",
					part, strings.Join(engine.HostParts, ", "), strings.Join(slices.Sorted(slices.Values(secretprovider.Schemes())), ", "))
			}
			only = append(only, part)
		}
		if len(only) == 0 {
			return "", errors.New("only: name a part of the host. To lend every part, omit the argument")
		}
	}
	id, err := parent.ShareHost(ctx, only)
	return dagql.String(id), err
}

func (s *querySchema) guestSessions(ctx context.Context, parent *core.Query, _ struct{}) (dagql.Array[core.GuestSession], error) {
	sessions, err := parent.GuestSessions(ctx)
	if err != nil {
		return nil, err
	}
	return dagql.Array[core.GuestSession](sessions), nil
}

type setSessionTitleArgs struct {
	Title string
}

func (s *querySchema) setSessionTitle(ctx context.Context, parent *core.Query, args setSessionTitleArgs) (dagql.Nullable[core.Void], error) {
	return dagql.Null[core.Void](), parent.SetSessionTitle(ctx, args.Title)
}

type pipelineArgs struct {
	Name        string
	Description string `default:""`
	Labels      dagql.Optional[dagql.ArrayInput[dagql.InputObject[PipelineLabel]]]
}

type remoteGitMirrorArgs struct {
	RemoteURL string `name:"remoteURL"`
	Blobless  bool   `default:"false"`
}

type clientFilesyncMirrorArgs struct {
	StableClientID string `name:"stableClientID"`
	Drive          string `default:""`
}

func (s *querySchema) pipeline(ctx context.Context, parent *core.Query, args pipelineArgs) (*core.Query, error) {
	return parent.WithPipeline(args.Name, args.Description), nil
}

func (s *querySchema) version(_ context.Context, _ *core.Query, args struct{}) (string, error) {
	return engine.FullVersion(), nil
}

func (s *querySchema) currentTimestamp(_ context.Context, _ *core.Query, args struct{}) (string, error) {
	return time.Now().UTC().Format(time.RFC3339), nil
}

func (s *querySchema) remoteGitMirror(ctx context.Context, parent dagql.ObjectResult[*core.Query], args remoteGitMirrorArgs) (dagql.Result[*core.RemoteGitMirror], error) {
	mirror := core.NewRemoteGitMirror(args.RemoteURL)
	mirror.Blobless = args.Blobless
	if err := mirror.EnsureCreated(ctx, parent.Self()); err != nil {
		return dagql.Result[*core.RemoteGitMirror]{}, err
	}
	return dagql.NewResultForCurrentCall(ctx, mirror)
}

func (s *querySchema) clientFilesyncMirror(ctx context.Context, parent dagql.ObjectResult[*core.Query], args clientFilesyncMirrorArgs) (dagql.Result[*core.ClientFilesyncMirror], error) {
	if args.StableClientID == "" {
		return dagql.Result[*core.ClientFilesyncMirror]{}, fmt.Errorf("stable client id is empty")
	}
	mirror := &core.ClientFilesyncMirror{
		StableClientID: args.StableClientID,
		Drive:          args.Drive,
	}
	if err := mirror.EnsureCreated(ctx, parent.Self()); err != nil {
		return dagql.Result[*core.ClientFilesyncMirror]{}, err
	}
	return dagql.NewResultForCurrentCall(ctx, mirror)
}

func getSchemaJSON(hiddenTypes, hiddenFields []string, view call.View, srv *dagql.Server) ([]byte, error) {
	dagqlSchema := introspection.WrapSchema(srv.SchemaForView(view))

	introspectionResponse := codegenintrospection.Response{
		SchemaVersion: string(view),
		Schema:        &codegenintrospection.Schema{},
	}
	if queryName := dagqlSchema.QueryType().Name(); queryName != nil {
		introspectionResponse.Schema.QueryType.Name = *queryName
	}
	for _, dagqlType := range dagqlSchema.Types() {
		codeGenType, err := core.DagqlToCodegenType(dagqlType)
		if err != nil {
			return nil, err
		}
		introspectionResponse.Schema.Types = append(introspectionResponse.Schema.Types, codeGenType)
	}
	directives, err := dagqlSchema.Directives()
	if err != nil {
		return nil, err
	}
	for _, dagqlDirective := range directives {
		dd, err := core.DagqlToCodegenDirectiveDef(dagqlDirective)
		if err != nil {
			return nil, err
		}
		introspectionResponse.Schema.Directives = append(introspectionResponse.Schema.Directives, dd)
	}

	for _, rawType := range hiddenTypes {
		introspectionResponse.Schema.ScrubType(rawType)
		introspectionResponse.Schema.ScrubType(dagql.IDTypeNameForRawType(rawType))
	}
	for _, rawField := range hiddenFields {
		rawType, fieldName, ok := strings.Cut(rawField, ".")
		if !ok || rawType == "" || fieldName == "" || strings.Contains(fieldName, ".") {
			return nil, fmt.Errorf("invalid hidden field %q: expected Type.field", rawField)
		}
		introspectionResponse.Schema.ScrubField(rawType, fieldName)
	}

	moduleSchemaJSON, err := json.Marshal(introspectionResponse)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal introspection JSON: %w", err)
	}
	return moduleSchemaJSON, nil
}

type schemaJSONArgs struct {
	HiddenTypes  []string `default:"[]"`
	HiddenFields []string `default:"[]"`
}

func (s *querySchema) schemaJSONFile(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Query],
	args schemaJSONArgs,
) (inst dagql.ObjectResult[*core.File], rerr error) {
	const schemaJSONFilename = "schema.json"
	const perm fs.FileMode = 0o644

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}

	moduleSchemaJSON, err := getSchemaJSON(args.HiddenTypes, args.HiddenFields, dag.View, dag)
	if err != nil {
		return inst, err
	}

	file := &core.File{
		Platform: parent.Self().Platform(),
		File:     new(core.LazyAccessor[string, *core.File]),
		Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.File]),
		Lazy:     &core.FileBlobLazy{LazyState: core.NewLazyState(), Filename: schemaJSONFilename, Contents: slices.Clone(moduleSchemaJSON), Permissions: perm},
	}
	return dagql.NewObjectResultForCurrentCall(ctx, dag, file)
}
