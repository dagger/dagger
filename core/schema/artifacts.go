package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	coresdk "github.com/dagger/dagger/core/sdk"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/util/hashutil"
)

type artifactsSchema struct{}

// readsArtifact is why the engine caches nothing for the getters that only
// read an artifact: a listing calls them for every artifact, and each cached
// call would publish an entry.
const readsArtifact = "Only reads its artifact"

func (s *artifactsSchema) Install(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.ArtifactMatrix](srv).View(AfterVersion("v1.0.0-0")))
	dagql.Fields[*core.ArtifactMatrix]{
		dagql.Func("count", s.matrixCount).Doc("The exact number of selected artifacts in this matrix. Resolves collection keys."),
	}.Install(srv)
	dimensionClass := srv.InstallObject(dagql.NewClass[*core.ArtifactDimension](srv).View(AfterVersion("v1.0.0-0"))).(dagql.Class[*core.ArtifactDimension])
	artifactDimensionKinds.Install(srv, AfterVersion("v1.0.0-0"))
	dimensionFields := dagql.Fields[*core.ArtifactDimension]{
		dagql.Func("kind", func(_ context.Context, d *core.ArtifactDimension, _ struct{}) (artifactDimensionKind, error) {
			if d.Kind == "MODULE" {
				return moduleDimension, nil
			}
			if d.Kind == "NAME" {
				return nameDimension, nil
			}
			if d.Kind == "TYPE" {
				return typeDimension, nil
			}
			return collectionDimension, nil
		}).Doc("How this dimension gets its keys."),
		dagql.Func("collectionType", func(_ context.Context, d *core.ArtifactDimension, _ struct{}) (dagql.Nullable[dagql.String], error) {
			if d.Kind != "COLLECTION" {
				return dagql.Null[dagql.String](), nil
			}
			return dagql.NonNull(dagql.String(d.CollectionType)), nil
		}).Doc("The collection type, or null for a static dimension."),
		dagql.Func("identifier", func(_ context.Context, d *core.ArtifactDimension, _ struct{}) (string, error) {
			return d.Identifier, nil
		}).View(AllVersion).Doc("The identifier of this matrix dimension."),
	}
	// These custom accessors only read metadata, just like the reflected
	// dimension fields. Keep their spans as internal trace detail too.
	for _, field := range dimensionFields {
		field.Spec.Trivial = true
	}
	dimensionFields.Install(srv)
	// Cloud can show internal spans at its default verbosity. Use its existing
	// passthrough marker for these pure metadata getters, including reflected
	// fields, so they do not occupy rows even without receiver call payloads.
	for _, spec := range dimensionClass.FieldSpecs("") {
		if !spec.Trivial {
			continue
		}
		field, _ := dimensionClass.Field(spec.Name, "")
		field.Spec = &spec
		dimensionClass.Install(field.PassthroughTelemetry())
	}
	srv.InstallObject(dagql.NewClass[*core.ArtifactDimensionKey](srv).View(AfterVersion("v1.0.0-0")))
	artifactClass := dagql.NewClass[*core.Artifact](srv).View(AfterVersion("v1.0.0-0"))
	srv.InstallObject(artifactClass)
	srv.InstallObject(dagql.NewClass[*core.Artifacts](srv).View(AfterVersion("v1.0.0-0")))
	dagql.Fields[*core.ArtifactDimensionKey]{}.Install(srv)
	dagql.Fields[*core.Artifacts]{
		dagql.NodeFunc("asExpertise", s.asExpertise).View(AllVersion).Doc("Convert the selection to expertise without running the functions. Each must take one LLM! argument and return LLM!; any other arguments must be optional or auto-filled. Agent arguments receive the agent that owns the conversation. A module load failure fails with its load error."),
		dagql.NodeFunc("asGenerators", s.asGenerators).View(AllVersion).Doc("Convert the selection to Generators without running them. Fail if any artifact is not a Generator. Module load failures are skipped: generating can repair them."),
		dagql.NodeFunc("asChecks", s.asChecks).View(AllVersion).DoNotCache("Each selection gets checks that run per their own cache policy.").Doc("Convert the selection to Checks. Fail if any artifact is not a Check. A module load failure is a Check that fails with its load error. Does not apply command filters or run the checks."),
		dagql.NodeFunc("asChangesets", s.asChangesets).View(AllVersion).Doc("Convert the selection to Changesets. Fail if any artifact is not a Changeset; a module load failure fails with its load error. Does not apply command filters."),
		dagql.NodeFunc("asServices", s.asServices).View(AllVersion).Doc("Convert the selection to Services. Fail if any artifact is not a Service; a module load failure fails with its load error. Does not apply command filters or start the services."),
		dagql.Func("dimensionDefinitions", s.dimensionDefinitions).FollowsFromInputs().View(AllVersion).Doc("List dimensions on the selected schema paths, including empty collections. Does not read runtime values."),
		dagql.Func("modules", s.modules).Doc("List the modules represented in this selection without evaluating artifact values."),
		dagql.Func("types", s.types).Doc("List concrete type definitions represented in this selection, sorted by name with no duplicates."),
		dagql.Func("filterDirectives", s.filterDirectives).FollowsFromInputs().Doc("Keep artifacts with any listed directive. Does not filter by type or workspace settings.").Args(dagql.Arg("directives"), dagql.Arg("exclude").Doc("Remove the matching artifacts instead.")),
		dagql.Func("filterParentTypes", s.filterParentTypes).FollowsFromInputs().Doc("Keep artifacts whose immediate parent has any listed object type. Artifacts without a typed parent do not match.").Args(dagql.Arg("types"), dagql.Arg("exclude").Doc("Remove the matching artifacts instead.")),
		dagql.Func("filterParentDirectives", s.filterParentDirectives).FollowsFromInputs().Doc("Keep artifacts whose immediate parent has any listed directive. Artifacts without a parent do not match.").Args(dagql.Arg("directives"), dagql.Arg("exclude").Doc("Remove the matching artifacts instead.")),
		dagql.Func("withoutUri", s.withoutURI).FollowsFromInputs().Doc("Remove artifacts selected by a DAG address. Retain the collection view."),
		dagql.Func("filterTypes", s.filterTypes).FollowsFromInputs().Doc("Keep artifacts of any listed concrete GraphQL type.").Args(dagql.Arg("types"), dagql.Arg("exclude").Doc("Remove the matching artifacts instead.")),
		dagql.Func("filterPath", s.filterPath).FollowsFromInputs().Doc("Match one complete, ordered field sequence exactly."),
		dagql.Func("filterPathPattern", s.filterPathPattern).FollowsFromInputs().Doc("Keep paths that match a glob pattern. A literal path matches exactly. Both module-qualified and workspace main paths match."),
		dagql.Func("filterDimensions", s.filterDimensions).FollowsFromInputs().View(AllVersion).Doc("Keep artifacts selected through any listed dimension.").Args(dagql.Arg("dimensions"), dagql.Arg("exclude").Doc("Remove artifacts with any listed dimension.")),
		dagql.Func("filterDimensionKeys", s.filterDimensionKeys).FollowsFromInputs().View(AllVersion).Doc("Keep artifacts with any listed key in this dimension. Replace collection references with matching subsets. Skip absent keys and leave the source view unchanged."),
		dagql.Func("filterUri", s.filterURI).FollowsFromInputs().View(AllVersion).
			Doc("Select artifacts by matrix, field path, type, and dimension keys.").Args(dagql.Arg("uri").Doc("A matrix link or a path selector.")),
		dagql.NodeFunc("dimensions", s.matrixDimensions).View(AllVersion).
			Doc("List the dimensions of the selected matrix rows.").
			Args(dagql.Arg("all").Doc("Include dimensions of selected matrices with no rows.")),
		dagql.Func("dimensionKeys", s.dimensionKeys).View(AllVersion).Doc("List keys represented in this selection for the given dimension, sorted with no duplicates."),
		dagql.NodeFunc("matrices", s.matrices).FollowsFromInputs().View(AllVersion).Doc("List matrices from the selected schema, including empty collections, without resolving collection keys. Module load failures have no matrix."),
		keptFromContent(dagql.Func("items", s.items).View(AllVersion), artifactsFromContent).Doc("List artifact descriptions with their collection view. Discover collection keys without evaluating leaf values."),
		dagql.NodeFunc("one", s.selectionOne).View(AllVersion).Doc("Require exactly one artifact from the selected items snapshot; fail if there are zero or multiple matches."),
		dagql.Func("uri", s.uri).Doc("The DAG address that selects this whole selection: filterUri(uri) selects the same set."),
	}.Install(srv)
	dagql.Fields[*core.Artifact]{
		dagql.Func("__expertise", func(_ context.Context, a *core.Artifact, _ struct{}) (*core.Expertise, error) {
			return core.NewExpertise(a)
		}).FollowsFromInputs(),
		dagql.NodeFunc("__remoteCheck", s.remoteCheck).FollowsFromInputs().View(AllVersion),
		dagql.Func("__failedCheck", s.failedCheck).FollowsFromInputs(),
		dagql.Func("typeName", func(_ context.Context, a *core.Artifact, _ struct{}) (string, error) {
			return a.TypeName, nil
		}).View(AllVersion).Doc("The GraphQL type name of the artifact value.").DoNotCacheRead(readsArtifact),
		dagql.Func("loadError", s.loadError).Doc("A module load failure, or an empty string if discovery succeeded.").DoNotCacheRead(readsArtifact),
		dagql.Func("arguments", s.arguments).Doc("The arguments accepted by the artifact field."),
		dagql.Func("description", s.description).Doc("The description of the field that supplies this artifact.").DoNotCacheRead(readsArtifact),
		dagql.Func("workspace", s.artifactWorkspace).Doc("The workspace this artifact was discovered in; its address is relative to it. Null for an artifact without a workspace, such as one of an LLM's bound tool objects (see LLM.artifacts).").DoNotCacheRead(readsArtifact),
		dagql.Func("uri", s.artifactURI).View(AllVersion).
			Doc("The DAG address of this matrix row, such as dag://#GolangTest.test&golang-test=TestFoo.").
			Args(
				dagql.Arg("absolute").Doc("Include the workspace Git address and commit."),
			).DoNotCacheRead(readsArtifact),
		dagql.Func("moduleName", func(_ context.Context, a *core.Artifact, _ struct{}) (string, error) {
			return a.ModuleName, nil
		}),
		dagql.Func("path", func(_ context.Context, a *core.Artifact, _ struct{}) ([]string, error) {
			return a.Path, nil
		}),
		dagql.Func("dimensionKeys", func(_ context.Context, a *core.Artifact, _ struct{}) ([]*core.ArtifactDimensionKey, error) {
			return a.MatrixDimensionKeys(), nil
		}).FollowsFromInputs().
			View(AllVersion).
			Doc("The keys that select this row in its matrix."),
	}.Install(srv)
	s.installChanges(srv)
	artifactClass.Extend(dagql.FieldSpec{
		Name: "value", Type: nodeInterfaceType{}, Args: dagql.NewInputSpecs(dagql.InputSpec{Name: "arguments", Type: core.JSON{}, Default: core.JSON("{}"), Description: "Field arguments as a JSON object."}),
		Description: "Evaluate the target in the workspace that supplied this artifact.",
		ViewFilter:  AfterVersion("v1.0.0-0"),
		DoNotCache:  "Evaluate the field with its own cache policy.",
	}, s.value)
}

func (*artifactsSchema) modules(_ context.Context, parent *core.Artifacts, _ struct{}) (dagql.ObjectResultArray[*core.Module], error) {
	parent, err := parent.SchemaSelection()
	if err != nil {
		return nil, err
	}
	result := dagql.ObjectResultArray[*core.Module]{}
	seen := map[uint64]bool{}
	for _, item := range parent.Entries {
		if item.Node == nil || item.Node.Module.Self() == nil {
			continue
		}
		module := item.Node.Module
		id, err := module.ID()
		if err != nil {
			return nil, err
		}
		if !seen[id.EngineResultID()] {
			seen[id.EngineResultID()] = true
			result = append(result, module)
		}
	}
	return result, nil
}

func (*artifactsSchema) types(ctx context.Context, parent *core.Artifacts, _ struct{}) (dagql.ObjectResultArray[*core.TypeDef], error) {
	parent, err := parent.SchemaSelection()
	if err != nil {
		return nil, err
	}
	byName := map[string]dagql.ObjectResult[*core.TypeDef]{}
	for _, artifact := range parent.Entries {
		if artifact.Node != nil && artifact.Node.Type.Self() != nil {
			byName[artifact.TypeName] = artifact.Node.Type
		}
	}
	names := parent.Types()
	if len(byName) < len(names) {
		// Module-load failures have no schema node. Their Check type is
		// already served by the core schema; no module discovery is needed.
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		var definitions dagql.ObjectResultArray[*core.TypeDef]
		if err := srv.Select(ctx, srv.Root(), &definitions, dagql.Selector{Field: "currentTypeDefs"}); err != nil {
			return nil, err
		}
		for _, def := range definitions {
			if name := def.Self().Name; slices.Contains(names, name) {
				if _, ok := byName[name]; !ok {
					byName[name] = def
				}
			}
		}
	}
	result := make(dagql.ObjectResultArray[*core.TypeDef], 0, len(names))
	for _, name := range names {
		def, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("artifact type definition %q is missing", name)
		}
		result = append(result, def)
	}
	return result, nil
}

type artifactTypeFilterArgs struct {
	Types   []string
	Exclude bool `default:"false"`
}

type artifactDirectiveFilterArgs struct {
	Directives []string
	Exclude    bool `default:"false"`
}

func (*artifactsSchema) filterTypes(_ context.Context, parent *core.Artifacts, args artifactTypeFilterArgs) (*core.Artifacts, error) {
	return parent.FilterTypes(args.Types, args.Exclude), nil
}

func (*artifactsSchema) filterParentTypes(_ context.Context, parent *core.Artifacts, args artifactTypeFilterArgs) (*core.Artifacts, error) {
	return parent.FilterParentTypes(args.Types, args.Exclude), nil
}

func (*artifactsSchema) filterParentDirectives(_ context.Context, parent *core.Artifacts, args artifactDirectiveFilterArgs) (*core.Artifacts, error) {
	return parent.FilterParentDirectives(args.Directives, args.Exclude), nil
}

func (*artifactsSchema) filterPath(_ context.Context, parent *core.Artifacts, args struct{ Path []string }) (*core.Artifacts, error) {
	return parent.FilterPath(args.Path), nil
}
func (*artifactsSchema) filterPathPattern(_ context.Context, parent *core.Artifacts, args struct{ Pattern string }) (*core.Artifacts, error) {
	return parent.FilterPattern(args.Pattern)
}

func (*artifactsSchema) filterDimensions(_ context.Context, parent *core.Artifacts, args struct {
	Dimensions []string
	Exclude    bool `default:"false"`
}) (*core.Artifacts, error) {
	if args.Exclude {
		return parent.WithoutDimensions(args.Dimensions), nil
	}
	return parent.FilterDimensions(args.Dimensions), nil
}

func (*artifactsSchema) filterDimensionKeys(ctx context.Context, parent *core.Artifacts, args struct {
	Dimension string
	Keys      []string
}) (*core.Artifacts, error) {
	return parent.FilterMatrixKeys(args.Dimension, args.Keys), nil
}
func (*artifactsSchema) filterURI(_ context.Context, parent *core.Artifacts, args struct{ URI string }) (*core.Artifacts, error) {
	addr, err := dagaddress.Parse(args.URI)
	if err != nil {
		return nil, err
	}
	if err := checkArtifactAddressWorkspace(parent.Entries, addr, args.URI); err != nil {
		return nil, err
	}
	return parent.FilterURI(addr)
}

// checkArtifactAddressWorkspace reserves the absolute form. Only the current
// workspace, at its own commit, is accepted. Artifacts without a workspace
// (see core.BoundArtifacts) never match an absolute address, so they do not
// constrain it.
func checkArtifactAddressWorkspace(entries []*core.Artifact, addr *dagaddress.Address, uri string) error {
	if !addr.Absolute {
		return nil
	}
	notSupported := fmt.Errorf("address selects another workspace; filters cannot change workspace: %s", uri)
	for _, artifact := range entries {
		if artifact.Workspace.Self() == nil {
			continue
		}
		address, commit, err := artifact.Workspace.Self().GitAddress()
		if err != nil || address != addr.Workspace || commit != addr.Version {
			return notSupported
		}
	}
	return nil
}

func (*artifactsSchema) dimensionDefinitions(ctx context.Context, parent *core.Artifacts, _ struct{}) ([]*core.ArtifactDimension, error) {
	var err error
	parent, err = parent.SchemaSelection()
	if err != nil {
		return nil, err
	}
	selected := parent.MatrixDimensions()
	return slices.DeleteFunc(slices.Clone(parent.AllDimensions), func(d *core.ArtifactDimension) bool {
		return !slices.Contains(selected, d.Identifier)
	}), nil
}

type artifactDimensionViewArgs struct {
	All bool `default:"false"`
}

func selectedItems(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts]) ([]*core.Artifact, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var items dagql.ObjectResultArray[*core.Artifact]
	if err := srv.Select(ctx, parent, &items, dagql.Selector{Field: "items", View: srv.View}); err != nil {
		return nil, err
	}
	entries := make([]*core.Artifact, 0, len(items))
	for _, item := range items {
		entries = append(entries, item.Self())
	}
	return entries, nil
}

func (*artifactsSchema) matrixDimensions(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], args artifactDimensionViewArgs) ([]string, error) {
	if args.All {
		schema, err := parent.Self().ItemSchema()
		if err != nil {
			return nil, err
		}
		return schema.MatrixDimensions(), nil
	}
	entries, err := selectedItems(ctx, parent)
	if err != nil {
		return nil, err
	}
	return (&core.Artifacts{Entries: entries}).MatrixDimensions(), nil
}

func (*artifactsSchema) selectionOne(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (*core.Artifact, error) {
	entries, err := selectedItems(ctx, parent)
	if err != nil {
		return nil, err
	}
	snapshot := *parent.Self()
	snapshot.Entries = entries
	return snapshot.One(ctx)
}

func (*artifactsSchema) dimensionKeys(ctx context.Context, parent *core.Artifacts, args struct{ Dimension string }) ([]string, error) {
	return parent.ExpandDimensionKeys(ctx, args.Dimension)
}

func (*artifactsSchema) matrices(_ context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) ([]*core.ArtifactMatrix, error) {
	schema, err := parent.Self().ItemSchema()
	if err != nil {
		return nil, err
	}
	byName := map[string][]*core.Artifact{}
	for _, item := range schema.Entries {
		if item.LoadFailure == nil {
			name := item.MatrixName()
			byName[name] = append(byName[name], item)
		}
	}
	matrices := make([]*core.ArtifactMatrix, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		fields := byName[name]
		description := fields[0].Description()
		for _, field := range fields[1:] {
			if field.Description() != description {
				description = ""
				break
			}
		}
		matrices = append(matrices, &core.ArtifactMatrix{
			Matrix:    artifact.Matrix{Name: name, Description: description, Dimensions: (&core.Artifacts{Entries: fields}).MatrixDimensions()},
			Selection: parent,
		})
	}
	return matrices, nil
}

func (*artifactsSchema) matrixCount(ctx context.Context, matrix *core.ArtifactMatrix, _ struct{}) (int, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return 0, err
	}
	var items dagql.ObjectResultArray[*core.Artifact]
	err = srv.Select(ctx, matrix.Selection, &items,
		dagql.Selector{Field: "filterUri", Args: []dagql.NamedInput{{Name: "uri", Value: dagql.String((&dagaddress.Address{Matrix: matrix.Name}).String())}}, View: srv.View},
		dagql.Selector{Field: "items", View: srv.View},
	)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, item := range items {
		if item.Self().LoadFailure == nil {
			count++
		}
	}
	return count, nil
}

func (*artifactsSchema) items(ctx context.Context, parent *core.Artifacts, _ struct{}) (core.ArtifactItems, error) {
	items, err := keptExpansion(ctx, parent.Items)
	return core.ArtifactItems{Array: items}, err
}

func (*artifactsSchema) uri(_ context.Context, parent *core.Artifacts, _ struct{}) (string, error) {
	var workspaceID uint64
	for _, entry := range parent.Entries {
		// Module and type keys are static. Only collection keys are resolved.
		if slices.ContainsFunc(entry.DimensionKeys, func(key *core.ArtifactDimensionKey) bool {
			return key.Dimension != artifact.ModuleDimension && !strings.HasPrefix(key.Dimension, "type:")
		}) {
			return "", fmt.Errorf("one DAG address cannot express a selection with resolved collection keys")
		}
		// A relative address has no workspace, so it can mix one workspace's
		// artifacts with artifacts that have none (see core.BoundArtifacts),
		// such as an LLM's scope. It cannot tell two workspaces apart.
		if entry.Workspace.Self() == nil {
			continue
		}
		id, err := entry.Workspace.ID()
		if err != nil {
			return "", err
		}
		if workspaceID != 0 && id.EngineResultID() != workspaceID {
			return "", fmt.Errorf("one DAG address cannot select artifacts from multiple workspaces")
		}
		workspaceID = id.EngineResultID()
	}
	bound, err := parent.BindDimensions()
	if err != nil {
		return "", err
	}
	if len(bound.Selector.DimensionAlternatives) > 0 {
		group := bound.Selector.DimensionAlternatives[0]
		if len(group) == 0 {
			return "dag://{}", nil
		}
		return "", fmt.Errorf("one DAG address cannot express alternatives across dimensions %q", group)
	}
	return bound.URI()
}

type artifactURIArgs struct {
	Absolute bool `default:"false"`
}

func (*artifactsSchema) artifactURI(_ context.Context, parent *core.Artifact, args artifactURIArgs) (string, error) {
	return parent.URI(args.Absolute)
}

func (s *artifactsSchema) value(ctx context.Context, parent dagql.AnyResult, args map[string]dagql.Input) (dagql.AnyResult, error) {
	result, err := s.evaluateValue(ctx, parent, args)
	if err != nil {
		return nil, err
	}
	artifact, _ := dagql.UnwrapAs[*core.Artifact](parent)
	if _, ok := dagql.UnwrapAs[*core.Generator](result); ok {
		return s.labelGenerator(ctx, artifact, result.(dagql.AnyObjectResult))
	}
	if _, ok := dagql.UnwrapAs[*core.Check](result); !ok {
		return result, nil
	}
	opts := artifactURIArgs{}
	address, err := s.artifactURI(ctx, artifact, opts)
	if err != nil {
		return nil, err
	}
	var generatorAddress string
	if generator := artifact.StaleGenerator(); generator != nil {
		generatorAddress, err = s.artifactURI(ctx, generator, opts)
		if err != nil {
			return nil, err
		}
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	labelArgs := []dagql.NamedInput{
		{Name: "address", Value: dagql.String(address)},
		{Name: "collectionItem", Value: dagql.Boolean(artifact.IsCollectionItem())},
		{Name: "generatorAddress", Value: dagql.String(generatorAddress)},
	}
	workspaceArg, err := workspaceLabelArg(artifact)
	if err != nil {
		return nil, err
	}
	labelArgs = append(labelArgs, workspaceArg...)
	moduleArg, err := moduleLabelArg(artifact)
	if err != nil {
		return nil, err
	}
	labelArgs = append(labelArgs, moduleArg...)
	var check dagql.ObjectResult[*core.Check]
	// This engine-owned call uses the new signature even for older clients.
	// Record its version so saved calls can keep using that signature later.
	err = srv.Select(ctx, result.(dagql.AnyObjectResult), &check, dagql.Selector{
		Field: "__withAddress",
		View:  call.View(core.GeneratorProjectionVersion),
		Args:  labelArgs,
	})
	return check, err
}

// labelGenerator labels a generator for its caller. The generator a module
// function plans holds no workspace and no module load, so every client that
// plans the same call shares it. The label holds the workspace the artifact was
// planned in, and the module load it was discovered through, and a run of it
// binds that workspace and its client, and that load. An artifact with no such
// workspace, such as a generator an LLM's tool object exposes, has none to
// hold, and the generator runs in its caller's context.
func (s *artifactsSchema) labelGenerator(ctx context.Context, artifact *core.Artifact, generator dagql.AnyObjectResult) (dagql.AnyResult, error) {
	workspaceArg, err := workspaceLabelArg(artifact)
	if err != nil || len(workspaceArg) == 0 {
		return generator, err
	}
	moduleArg, err := moduleLabelArg(artifact)
	if err != nil {
		return nil, err
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var label dagql.ObjectResult[*core.Generator]
	err = srv.Select(ctx, generator, &label, dagql.Selector{Field: "__withWorkspace", Args: append(workspaceArg, moduleArg...)})
	return label, err
}

// workspaceLabelArg is the workspace argument of a label of what the artifact
// evaluates to: the workspace it evaluates in (see Artifact.EvaluationWorkspace),
// or no argument for an artifact with none.
func workspaceLabelArg(artifact *core.Artifact) ([]dagql.NamedInput, error) {
	workspace := artifact.EvaluationWorkspace()
	if workspace.Self() == nil {
		return nil, nil
	}
	id, err := workspace.ID()
	if err != nil {
		return nil, err
	}
	return []dagql.NamedInput{{Name: "workspace", Value: dagql.Opt(dagql.NewID[*core.Workspace](id))}}, nil
}

// moduleLabelArg is the module argument of a label of what the artifact
// evaluates to: the module load that its tree was discovered through, which
// evaluation selects its values in (see core.Artifact.Evaluate), or no argument
// for an artifact with none.
func moduleLabelArg(artifact *core.Artifact) ([]dagql.NamedInput, error) {
	if artifact.Node == nil || artifact.Node.Module.Self() == nil {
		return nil, nil
	}
	id, err := artifact.Node.Module.ID()
	if err != nil {
		return nil, err
	}
	return []dagql.NamedInput{{Name: "module", Value: dagql.Opt(dagql.NewID[*core.Module](id))}}, nil
}

func (*artifactsSchema) evaluateValue(ctx context.Context, parent dagql.AnyResult, args map[string]dagql.Input) (dagql.AnyResult, error) {
	artifact, ok := dagql.UnwrapAs[*core.Artifact](parent)
	if !ok {
		return nil, fmt.Errorf("expected Artifact, got %T", parent.Unwrap())
	}
	arguments := args["arguments"].(core.JSON)
	inputs, err := artifactInputs(ctx, artifact, arguments)
	if err != nil {
		return nil, err
	}
	// A bound artifact (no workspace) is rooted at a live local value, which a
	// cloud engine cannot reconstruct: its checks always run locally.
	if artifact.TypeName == "Check" && artifact.LoadFailure == nil && artifact.Workspace.Self() != nil {
		md, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return nil, err
		}
		if md.EnableCloudScaleOut {
			srv, err := core.CurrentDagqlServer(ctx)
			if err != nil {
				return nil, err
			}
			values := make(map[string]any, len(inputs))
			for _, input := range inputs {
				values[input.Name], err = artifactCloudInput(ctx, srv, input.Value)
				if err != nil {
					return nil, fmt.Errorf("cloud argument %s: %w", input.Name, err)
				}
			}
			remoteArguments, err := json.Marshal(values)
			if err != nil {
				return nil, fmt.Errorf("encode cloud arguments: %w", err)
			}
			var check dagql.ObjectResult[*core.Check]
			err = srv.Select(ctx, parent.(dagql.AnyObjectResult), &check, dagql.Selector{Field: "__remoteCheck", Args: []dagql.NamedInput{{Name: "arguments", Value: core.JSON(remoteArguments)}}})
			return check, err
		}
	}
	var result dagql.AnyObjectResult
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	if artifact.TypeName == "Expertise" {
		if len(inputs) != 0 {
			return nil, fmt.Errorf("artifacts of type Expertise receive their LLM through LLM.spawn(expertise:) or LLM.compose; artifact arguments are not supported")
		}
		err = srv.Select(ctx, parent.(dagql.AnyObjectResult), &result, dagql.Selector{Field: "__expertise"})
		return result, err
	}
	// A conversation transform is listed without arguments because
	// composition supplies its conversation. Evaluated on its own, say so
	// rather than failing on the missing argument.
	if name := core.ConversationArgument(artifact); name != "" && artifact.LoadFailure == nil &&
		!slices.ContainsFunc(inputs, func(input dagql.NamedInput) bool { return input.Name == name }) {
		uri, err := artifact.URI(false)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%s transforms a conversation: compose it with LLM.compose or LLM.spawn(expertise:) through Artifacts.asExpertise, or pass the conversation as its %q argument", uri, name)
	}
	if err := evaluateArtifact(ctx, artifact, &result, inputs...); err != nil {
		if artifact.TypeName != "Check" {
			return nil, err
		}
		failure := err.Error()
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		if err := srv.Select(ctx, parent.(dagql.AnyObjectResult), &result, dagql.Selector{Field: "__failedCheck", Args: []dagql.NamedInput{{Name: "message", Value: dagql.String(failure)}}}); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// Construct checks through concrete Check fields. An Artifact.value call has
// the interface type Node, which cannot supply the identity of a new Check.
func (s *artifactsSchema) remoteCheck(ctx context.Context, artifact dagql.ObjectResult[*core.Artifact], args struct{ Arguments core.JSON }) (*core.Check, error) {
	address, err := s.artifactURI(ctx, artifact.Self(), artifactURIArgs{})
	if err != nil {
		return nil, err
	}
	return &core.Check{RemoteArtifact: artifact, RemoteArguments: args.Arguments, Address: address}, nil
}

func (*artifactsSchema) failedCheck(ctx context.Context, _ *core.Artifact, args struct{ Message string }) (*core.Check, error) {
	return &core.Check{Failure: args.Message}, nil
}

// Object inputs need recipes on another engine. Scalar strings remain opaque.
func artifactCloudInput(ctx context.Context, srv *dagql.Server, input dagql.Input) (any, error) {
	switch input := input.(type) {
	case dagql.IDable:
		id, err := input.ID()
		if err != nil {
			return nil, err
		}
		if id.IsHandle() {
			value, err := srv.Load(ctx, id)
			if err != nil {
				return nil, err
			}
			id, err = value.RecipeID(ctx)
			if err != nil {
				return nil, err
			}
		}
		return id.Encode()
	case dagql.DynamicOptional:
		if !input.Valid {
			return nil, nil
		}
		return artifactCloudInput(ctx, srv, input.Value)
	case dagql.DynamicArrayInput:
		values := make([]any, len(input.Values))
		for i, value := range input.Values {
			var err error
			values[i], err = artifactCloudInput(ctx, srv, value)
			if err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
		}
		return values, nil
	default:
		return input, nil
	}
}

// evaluateArtifact selects the artifact's value in its own workspace, or in
// the caller's context for an artifact without one.
func evaluateArtifact(ctx context.Context, artifact *core.Artifact, dest any, inputs ...dagql.NamedInput) error {
	ctx, err := artifact.WorkspaceContext(ctx)
	if err != nil {
		return err
	}
	value, err := artifact.EvaluateObject(ctx, inputs...)
	if artifact.LoadFailure != nil {
		err = fmt.Errorf("%s", artifact.LoadFailure.Message)
	}
	if err != nil {
		return err
	}
	srv, srvErr := core.CurrentDagqlServer(ctx)
	if srvErr != nil {
		return srvErr
	}
	if llm, ok := value.Unwrap().(*core.LLM); ok {
		llm.WarnToolNameCollisions(ctx)
	}
	return srv.Select(ctx, value, dest)
}

func (*artifactsSchema) arguments(_ context.Context, artifact *core.Artifact, _ struct{}) (dagql.ObjectResultArray[*core.FunctionArg], error) {
	if node := artifact.Node.ArtifactArgumentNode(); node != nil && node.Parent != nil {
		if obj := node.Parent.ObjectType(); obj != nil {
			if fn, ok := obj.FunctionByName(node.Name); ok {
				return fn.Args, nil
			}
		}
	}
	return dagql.ObjectResultArray[*core.FunctionArg]{}, nil
}

func artifactInputs(ctx context.Context, artifact *core.Artifact, raw core.JSON) ([]dagql.NamedInput, error) {
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("artifact arguments: %w", err)
	}
	if len(values) == 0 {
		return nil, nil
	}
	args, _ := (&artifactsSchema{}).arguments(ctx, artifact, struct{}{})
	inputs := make([]dagql.NamedInput, 0, len(values))
	for _, arg := range args {
		value, ok := values[arg.Self().Name]
		if !ok {
			continue
		}
		input, err := arg.Self().TypeDef.Self().ToInput().Decoder().DecodeInput(value)
		if err != nil {
			return nil, fmt.Errorf("argument %s: %w", arg.Self().Name, err)
		}
		inputs = append(inputs, dagql.NamedInput{Name: arg.Self().Name, Value: input})
		delete(values, arg.Self().Name)
	}
	if len(values) != 0 {
		return nil, fmt.Errorf("unknown artifact arguments: %v", values)
	}
	return inputs, nil
}

func (*artifactsSchema) withoutURI(_ context.Context, parent *core.Artifacts, args struct{ URI string }) (*core.Artifacts, error) {
	address, err := dagaddress.Parse(args.URI)
	if err != nil {
		return nil, err
	}
	if err := checkArtifactAddressWorkspace(parent.Entries, address, args.URI); err != nil {
		return nil, err
	}
	return parent.WithoutURI(address)
}

type workspaceArtifactsArgs struct {
	Include dagql.Optional[dagql.ArrayInput[dagql.String]]
}

func (s *workspaceSchema) artifacts(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args workspaceArtifactsArgs) (*core.Artifacts, error) {
	include := workspaceIncludePatterns(args.Include)
	paths, matrices, err := core.ArtifactIncludes(include)
	if err != nil {
		return nil, err
	}
	if len(matrices) == 0 {
		return s.collectArtifacts(ctx, parent, include, nil)
	}
	all, err := s.collectArtifacts(ctx, parent, paths, matrices)
	if err != nil {
		return nil, err
	}
	return all.IncludeMatrices(paths, matrices)
}

// artifactsCacheKey keys discovery by what it reads besides the workspace.
// Discovery through a workspace identified by its content goes through the
// calling client's loaded modules (see core.workspaceClientMetadata), so it
// is keyed by those, and shared by every client and session that loads them
// the same way. Any other workspace is keyed per call anyway (see
// currentWorkspace), so its discovery stays per client and is not kept.
func (s *workspaceSchema) artifactsCacheKey(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], args workspaceArtifactsArgs, req *dagql.CallRequest) (rerr error) {
	// The key's hook runs before the call's op begins, so its time is recorded
	// as its own op under the caller's.
	ctx, keyOp := wcprof.BeginOp(ctx, wcprof.OpKindIO, "workspace.artifacts.key", wcprof.OpOpts{WorkType: wcprof.WorkTypeEngine})
	defer func() { keyOp.End(core.ProfStepOutcome(rerr)) }()
	if !parent.Self().HasContentIdentity() {
		client, err := dagql.PerClientInput.Resolver(ctx, nil)
		if err != nil {
			return err
		}
		return req.SetImplicitInput(ctx, dagql.PerClientInput.Name, client)
	}
	ctx, err := s.withWorkspaceClientContext(ctx, parent.Self())
	if err != nil {
		return err
	}
	include := workspaceIncludePatterns(args.Include)
	paths, matrices, err := core.ArtifactIncludes(include)
	if err != nil {
		return err
	}
	if len(matrices) > 0 {
		// The matrices narrow the modules the discovery loads, as they do for
		// artifacts, so its key covers the same modules.
		include = paths
	}
	inputs, err := s.profiledArtifactDiscoveryInputs(ctx, "key", parent, artifactModuleIncludes(include), matrices)
	if err != nil {
		return err
	}
	key, err := inputs.profiledDigest(ctx)
	if err != nil {
		return err
	}
	req.IsPersistable = true
	return req.SetImplicitInput(ctx, artifactDiscoveryInput, dagql.NewString(key))
}

const artifactDiscoveryInput = "artifactDiscovery"

// artifactDiscoveryInputs is what discovery reads besides the workspace's
// identity: the effective configuration, which the calling client's selected
// environment and a remote include's current content can change, and from
// the calling client the modules it lists after overlay resolution, which of
// them are workspace mains, and the modules that failed to load.
type artifactDiscoveryInputs struct {
	cfg      *workspace.Config
	mods     []dagql.ObjectResult[*core.Module]
	failures []core.ModuleLoadFailure
	mains    map[string]bool
}

// profiledArtifactDiscoveryInputs is artifactDiscoveryInputs as an op of the
// profile, which step names: "key" for the cache key's hook, "resolve" for the
// resolver of a call that missed, and "session" for a session's shared listing.
func (s *workspaceSchema) profiledArtifactDiscoveryInputs(ctx context.Context, step string, parent dagql.ObjectResult[*core.Workspace], include, matrices []string) (*artifactDiscoveryInputs, error) {
	return core.ProfStepValue(ctx, "workspace.artifacts.inputs", step, func(ctx context.Context, _ *wcprof.Op) (*artifactDiscoveryInputs, error) {
		return s.artifactDiscoveryInputs(ctx, parent, include, matrices)
	})
}

// artifactDiscoveryInputs reads them with ctx already in the workspace's
// client context (see withWorkspaceClientContext).
func (s *workspaceSchema) artifactDiscoveryInputs(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], include, matrices []string) (*artifactDiscoveryInputs, error) {
	cfg, err := core.ProfStepValue(ctx, "workspace.artifacts.inputs.config", "", func(ctx context.Context, _ *wcprof.Op) (*workspace.Config, error) {
		return workspaceEffectiveConfig(ctx, parent.Self())
	})
	if err != nil {
		return nil, err
	}
	mainNames := func() (map[string]bool, error) {
		return core.ProfStepValue(ctx, "workspace.artifacts.inputs.mains", "", func(ctx context.Context, _ *wcprof.Op) (map[string]bool, error) {
			return workspaceMainNames(ctx, parent.Self())
		})
	}
	targetModules := func(step string, names []string, mode core.ModuleLoadMode) ([]dagql.ObjectResult[*core.Module], []core.ModuleLoadFailure, error) {
		ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindIO, "workspace.artifacts.inputs.modules", wcprof.OpOpts{Ident: step, WorkType: wcprof.WorkTypeEngine})
		mods, failures, err := s.workspaceTargetModules(ctx, parent, names, mode)
		op.End(core.ProfStepOutcome(err))
		return mods, failures, err
	}
	load, supplies, none := matrixModuleLoad(cfg, include, matrices, coreObjectType(ctx))
	if none {
		// The rows of the workspace's SDKs come from the configuration.
		mains, err := mainNames()
		if err != nil {
			return nil, err
		}
		withPendingProviderMains(cfg, mains)
		return &artifactDiscoveryInputs{cfg: cfg, mains: mains}, nil
	}
	mods, failures, err := targetModules("load", load, core.ModuleLoadRepairing)
	if err != nil {
		return nil, err
	}
	// Some modules load beside the included ones, quietly: their failures are
	// not the discovery's (see discoveryQuietModules).
	quiet := discoveryQuietModules(cfg, load, len(matrices) == 0)
	var extra []dagql.ObjectResult[*core.Module]
	if len(quiet) > 0 {
		slices.Sort(quiet)
		quiet = slices.Compact(quiet)
		extra, _, err = targetModules("quiet", quiet, core.ModuleLoadMetadata)
		if err != nil {
			return nil, err
		}
	}
	mains, err := mainNames()
	if err != nil {
		return nil, err
	}
	withPendingProviderMains(cfg, mains)
	// An include of paths keeps the main that is served already, such as the
	// client's own, as it keeps the modules that can supply a matrix.
	keep := supplies
	if len(matrices) == 0 {
		keep = func(name string) bool { return mains[name] }
	}
	mods = includedWorkspaceModules(cfg, mods, load, keep)
	for _, mod := range includedWorkspaceModules(cfg, extra, quiet, nil) {
		if !slices.ContainsFunc(mods, func(have dagql.ObjectResult[*core.Module]) bool { return have.Self().Name() == mod.Self().Name() }) {
			mods = append(mods, mod)
		}
	}
	return &artifactDiscoveryInputs{cfg: cfg, mods: mods, failures: failures, mains: mains}, nil
}

// discoveryQuietModules names the modules that a discovery loads beside the
// ones its include names, and whose failures it does not report:
//   - the workspace main, for an include of paths. Its paths do not begin with
//     its name, so a path that begins with another install's name can be an
//     item of the main. A matrix names its types, which the main's paths do not
//     change;
//   - the modules whose settings the listing of the included modules, and of the
//     main, reads (see workspacePolicyModules). They load as the workspace loads
//     its modules, from its own tree for a value.
func discoveryQuietModules(cfg *workspace.Config, include []string, paths bool) []string {
	var quiet []string
	if paths {
		quiet = workspaceMainInstalls(cfg, include)
	}
	quiet = append(quiet, workspacePolicyModules(cfg, slices.Concat(include, quiet))...)
	slices.Sort(quiet)
	return slices.Compact(quiet)
}

// workspaceMainInstalls names the installs that are the workspace main, besides
// the modules the include patterns name. It is nil when the patterns select
// every module.
func workspaceMainInstalls(cfg *workspace.Config, include []string) []string {
	wanted := overlayIncludedModuleNames(slices.Collect(maps.Keys(cfg.Modules)), include)
	if wanted == nil {
		return nil
	}
	providers := sdkProviderInstalls(cfg)
	var names []string
	for name, entry := range cfg.Modules {
		if _, ok := wanted[canonicalOverlayModuleName(name)]; !ok && entry.Main && !slices.Contains(providers.builtin, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// matrixModuleLoad is what a discovery loads for matrices, with the include
// patterns it has: the patterns for the loader, nil to load every module, and
// the test of the served modules that it keeps besides (the client's own, which
// the loader serves whatever it loads). none is set when no module is needed.
//
// A matrix that starts with type T has suppliers only among the installs that
// core.MatrixSuppliers finds. A built-in SDK provider is no install the loader
// has (it is no module), so it is not one of them: naming it would make the
// loader load every module.
//
// Every module loads when:
//   - the include has paths too. A path can name an item of a workspace main
//     whose first segment is another install, and the loader leaves the main
//     out when it names that install;
//   - a matrix starts with a core type, or no install can supply a matrix.
//
// The matrices of the workspace's SDKs need no module, unless an SDK provider is
// contextual (legacy-default-path) and another install has a generate.skip: the
// provider inherits it from that install (workspacePolicyModules), so the
// provider loads, and the discovery loads the install with the skip, which can
// be an SDK provider too.
func matrixModuleLoad(cfg *workspace.Config, include, matrices []string, coreType func(name string) bool) (load []string, supplies func(name string) bool, none bool) {
	if len(matrices) == 0 {
		return include, nil, false
	}
	if len(include) > 0 {
		return nil, nil, false
	}
	suppliers := core.NewMatrixSuppliers(matrices, coreType)
	if suppliers.Any() {
		return nil, nil, false
	}
	providers := sdkProviderInstalls(cfg)
	var installs []string
	for name := range cfg.Modules {
		if suppliers.Can(name) && !slices.Contains(providers.builtin, name) {
			installs = append(installs, name)
		}
	}
	if len(installs) == 0 && !suppliers.None() {
		return nil, nil, false
	}
	load = installs
	if suppliers.WorkspaceSDK() {
		// A provider that inherits a skip needs its module loaded, as the
		// listing reads whether it is contextual from there. That is decided
		// for each provider: another provider can be the install that skips
		// (workspacePolicyModules leaves out the modules it is given), and a
		// provider that inherits nothing needs no load.
		for _, provider := range providers.loadable {
			if len(workspacePolicyModules(cfg, []string{provider})) > 0 {
				load = append(load, provider)
			}
		}
	}
	slices.Sort(load)
	load = slices.Compact(load)
	if len(load) == 0 {
		return nil, nil, true
	}
	return load, suppliers.Can, false
}

// sdkProviderSet is the installs that provide the workspace's SDKs.
type sdkProviderSet struct {
	// loadable are the providers that are modules the loader loads.
	loadable []string
	// builtin are the installs of a built-in SDK, whose source is a runtime
	// name and not a module (workspaceConfigPendingModules).
	builtin []string
}

func sdkProviderInstalls(cfg *workspace.Config) sdkProviderSet {
	var providers sdkProviderSet
	for _, sdk := range cfg.SDKs {
		entry, ok := cfg.Modules[sdk.Module]
		switch {
		case !ok:
		case coresdk.IsBuiltinSDKName(entry.Source):
			providers.builtin = append(providers.builtin, sdk.Module)
		default:
			providers.loadable = append(providers.loadable, sdk.Module)
		}
	}
	slices.Sort(providers.loadable)
	slices.Sort(providers.builtin)
	return providers
}

// withPendingProviderMains records, as main, an SDK provider that is a main
// install and is not served: the discovery's SDK rows take their path from it
// (reparentWorkspaceTreeRoot), and the path of a provider that is main is
// without the module's name, as it is when the provider is served. Another
// main served first, such as a client's, leaves the install no main.
func withPendingProviderMains(cfg *workspace.Config, mains map[string]bool) {
	if slices.Contains(slices.Collect(maps.Values(mains)), true) {
		return
	}
	for _, name := range sdkProviderInstalls(cfg).loadable {
		if cfg.Modules[name].Main {
			mains[name] = true
		}
	}
}

// workspacePolicyModules names the modules, besides the included ones, whose
// settings the listing of the included modules reads. A contextual module (one
// whose +defaultPath context is the workspace, legacy-default-path) inherits
// generate.skip from the raw install of its source. The modules that can be
// that install are the ones with a generate.skip of their own, so a
// workspace with no such module reads nothing besides the included modules.
func workspacePolicyModules(cfg *workspace.Config, include []string) []string {
	wanted := overlayIncludedModuleNames(slices.Collect(maps.Keys(cfg.Modules)), include)
	if wanted == nil {
		return nil
	}
	contextual := false
	for name, entry := range cfg.Modules {
		if _, ok := wanted[canonicalOverlayModuleName(name)]; ok && entry.LegacyDefaultPath {
			contextual = true
		}
	}
	if !contextual {
		return nil
	}
	var names []string
	for name, entry := range cfg.Modules {
		if _, ok := wanted[canonicalOverlayModuleName(name)]; !ok && len(entry.Generate.Skip) > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// includedWorkspaceModules keeps the served modules that the include patterns
// name, as the loader selects them (overlayIncludedModuleNames): the modules a
// discovery with an include reads, and nothing the session served for another
// call, so that the discovery and its key cover the same modules whatever else
// is served. Patterns that name no module of the workspace, such as an item of
// a workspace main, select every module. supplies, when set, adds the modules
// that can supply the matrices of the discovery: the client's own modules
// (dagger -m) are no install of the workspace, and the loader serves them
// whatever it loads.
func includedWorkspaceModules(cfg *workspace.Config, mods []dagql.ObjectResult[*core.Module], include []string, supplies func(name string) bool) []dagql.ObjectResult[*core.Module] {
	keep := includedModuleFilter(cfg, include)
	if keep == nil {
		return mods
	}
	return slices.DeleteFunc(slices.Clone(mods), func(mod dagql.ObjectResult[*core.Module]) bool {
		name := mod.Self().Name()
		return !keep(name) && (supplies == nil || !supplies(name))
	})
}

// coreObjectType reports whether a name is an object type of the core API, and
// not one a module defines. A matrix that starts with a core type can come from
// any module (see core.MatrixSuppliers).
func coreObjectType(ctx context.Context) func(name string) bool {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil
	}
	return func(name string) bool {
		class, ok := dag.ObjectType(name)
		if !ok {
			return false
		}
		_, module := class.Typed().(*core.ModuleObject)
		return !module
	}
}

// includedModuleFilter reports whether a module is one the include patterns
// name. It is nil when they select every module.
func includedModuleFilter(cfg *workspace.Config, include []string) func(name string) bool {
	wanted := overlayIncludedModuleNames(slices.Collect(maps.Keys(cfg.Modules)), include)
	if wanted == nil {
		return nil
	}
	return func(name string) bool {
		_, ok := wanted[canonicalOverlayModuleName(name)]
		return ok
	}
}

// profiledDigest is digest as an op of the profile.
func (inputs *artifactDiscoveryInputs) profiledDigest(ctx context.Context) (string, error) {
	return core.ProfStepValue(ctx, "workspace.artifacts.digest", "", func(ctx context.Context, _ *wcprof.Op) (string, error) {
		return inputs.digest(ctx)
	})
}

// digest identifies the inputs. A module counts by its implementation,
// which is the same wherever the same module is loaded, as a workspace
// records its client's modules (see Server.CurrentClientModules).
func (inputs *artifactDiscoveryInputs) digest(ctx context.Context) (string, error) {
	cfg, err := json.Marshal(inputs.cfg)
	if err != nil {
		return "", err
	}
	parts := []string{artifactDiscoveryInput + "/v11", "config", string(cfg)}
	mods := make([]string, 0, len(inputs.mods))
	digests := new(dagql.HeldDigests)
	for _, mod := range inputs.mods {
		dgst, err := core.ModuleCodeDigest(ctx, digests, mod)
		if err != nil {
			return "", fmt.Errorf("module %s: %w", mod.Self().Name(), err)
		}
		mods = append(mods, mod.Self().Name()+"="+dgst.String())
	}
	slices.Sort(mods)
	parts = append(parts, "modules")
	parts = append(parts, mods...)
	mains := make([]string, 0, len(inputs.mains))
	for name, main := range inputs.mains {
		mains = append(mains, fmt.Sprintf("%s=%t", name, main))
	}
	slices.Sort(mains)
	parts = append(parts, "mains")
	parts = append(parts, mains...)
	failures, err := json.Marshal(inputs.failures)
	if err != nil {
		return "", err
	}
	parts = append(parts, "failures", string(failures))
	return hashutil.HashStrings(parts...).String(), nil
}

// artifactModuleIncludes turns include paths into the module tree patterns
// that narrow module loading.
func artifactModuleIncludes(include []string) []string {
	if include == nil {
		return nil
	}
	patterns := make([]string, len(include))
	for i, pattern := range include {
		patterns[i] = strings.ReplaceAll(pattern, "/", ":")
	}
	return patterns
}

// collectArtifacts lists the artifacts that the include patterns select. For a
// matrix include, include holds the module patterns that come with the
// matrices, which only decide the modules loaded: the listing selects every
// entry of the modules loaded, and the matrices select among them afterwards
// (Artifacts.IncludeMatrices).
func (s *workspaceSchema) collectArtifacts(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], include, matrices []string) (*core.Artifacts, error) {
	ctx, err := s.withWorkspaceClientContext(ctx, parent.Self())
	if err != nil {
		return nil, err
	}
	inputs, err := s.profiledArtifactDiscoveryInputs(ctx, "resolve", parent, artifactModuleIncludes(include), matrices)
	if err != nil {
		return nil, err
	}
	if len(matrices) > 0 {
		include = nil
	}
	return s.profiledListArtifacts(ctx, parent, include, inputs)
}

// sessionArtifacts is collectArtifacts with its listing shared in a session by
// the calls that read the same discovery inputs for the same workspace.
func (s *workspaceSchema) sessionArtifacts(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], include, matrices []string) (*core.Artifacts, error) {
	ctx, err := s.withWorkspaceClientContext(ctx, parent.Self())
	if err != nil {
		return nil, err
	}
	inputs, err := s.profiledArtifactDiscoveryInputs(ctx, "session", parent, artifactModuleIncludes(include), matrices)
	if err != nil {
		return nil, err
	}
	if len(matrices) > 0 {
		include = nil
	}
	list := func(ctx context.Context) (*core.Artifacts, error) {
		return s.profiledListArtifacts(ctx, parent, include, inputs)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return list(ctx)
	}
	clientMD, err := engine.ClientMetadataFromContext(ctx)
	if err != nil || clientMD.SessionID == "" {
		return list(ctx)
	}
	wsID, err := parent.ID()
	if err != nil {
		return nil, err
	}
	discovery, err := inputs.profiledDigest(ctx)
	if err != nil {
		// A module with no source has no digest, and the listing needs no key.
		return list(ctx)
	}
	// As in artifactsCacheKey, a workspace identified by its content lists the
	// same for every client that reads the same inputs.
	var client string
	if !parent.Self().HasContentIdentity() {
		client = clientMD.ClientID
	}
	// The arbitrary cache's keys are not scoped by session, so the key is.
	key := fmt.Sprintf("workspace-artifacts:%s:%s:%d:%#v:%#v:%s", clientMD.SessionID, client, wsID.EngineResultID(), include, matrices, discovery)
	res, err := cache.GetOrInitArbitrary(ctx, clientMD.SessionID, key, func(ctx context.Context) (any, error) {
		return list(ctx)
	})
	if err != nil {
		return nil, err
	}
	artifacts, ok := res.Value().(*core.Artifacts)
	if !ok {
		return nil, fmt.Errorf("workspace artifacts: unexpected %T", res.Value())
	}
	return artifacts, nil
}

// profiledListArtifacts is listArtifacts as an op of the profile.
func (s *workspaceSchema) profiledListArtifacts(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], include []string, inputs *artifactDiscoveryInputs) (*core.Artifacts, error) {
	return core.ProfStepValue(ctx, "workspace.artifacts.list", "", func(ctx context.Context, _ *wcprof.Op) (*core.Artifacts, error) {
		return s.listArtifacts(ctx, parent, include, inputs)
	})
}

// listArtifacts lists the artifacts that the include patterns match, from what
// discovery read for them (see artifactDiscoveryInputs).
func (s *workspaceSchema) listArtifacts(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], include []string, inputs *artifactDiscoveryInputs) (*core.Artifacts, error) {
	result := &core.Artifacts{Entries: []*core.Artifact{}}
	if include != nil {
		result.Selector.Paths = make([]string, 0, len(include))
		for _, pattern := range include {
			result.Selector.Paths = append(result.Selector.Paths, core.IncludePatterns(pattern)...)
		}
	}
	include = artifactModuleIncludes(include)
	cfg, mods, failures, mains := inputs.cfg, inputs.mods, inputs.failures, inputs.mains
	sdkProviders := map[string]bool{}
	for _, sdk := range cfg.SDKs {
		sdkProviders[sdk.Module] = true
	}
	var nodes []*core.ModTreeNode
	for _, mod := range mods {
		root, targets, err := core.ModuleArtifactNodes(ctx, mod)
		if err != nil {
			return nil, err
		}
		reparentWorkspaceTreeRoot(root, mod.Self().Name(), mains[mod.Self().Name()])
		for _, node := range targets {
			if node == root {
				continue
			}
			// Installed SDKs supply their engine-managed generator below.
			if sdkProviders[mod.Self().Name()] && artifactGeneratorNode(node) != nil {
				continue
			}
			nodes = append(nodes, node)
		}
	}
	if parent.Self().ConfigFile != "" && len(cfg.SDKs) > 0 {
		sdkNodes, err := s.sdkArtifactNodes(ctx, parent, cfg, mains)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, sdkNodes...)
	}
	// Names resolve against every loaded node, including those the include
	// patterns skip.
	var loaded []*core.Artifact
	for _, node := range nodes {
		path := node.CommandCLIPath()
		if len(path) == 0 {
			path = node.CLIPath()
		}
		entry := &core.Artifact{
			ModuleName: node.Path()[0], Path: path, DimensionKeys: []*core.ArtifactDimensionKey{},
			Directives: node.Directives, TypeName: node.ObjectType().Name, Node: node, Workspace: parent,
		}
		loaded = append(loaded, entry)
		match, err := matchWorkspaceInclude(node, include)
		if err != nil {
			return nil, err
		}
		if match {
			result.Entries = append(result.Entries, entry)
		}
	}
	for _, entry := range loadFailureArtifacts(parent, cfg, mains, mods, failures) {
		loaded = append(loaded, entry)
		match, err := matchLoadFailureInclude(entry, include)
		if err != nil {
			return nil, err
		}
		if match {
			result.Entries = append(result.Entries, entry)
		}
	}
	result.CompleteSchema = len(failures) == 0
	if err := result.SetSchema(ctx, loaded); err != nil {
		return nil, err
	}
	skipped, err := workspaceSkippedPaths(ctx, result, mods, cfg)
	if err != nil {
		return nil, err
	}
	result.Entries = slices.DeleteFunc(result.Entries, func(entry *core.Artifact) bool {
		return entry.LoadFailure == nil && skipped[strings.Join(entry.Path, "/")]
	})
	slices.SortFunc(result.Entries, func(a, b *core.Artifact) int { return slices.Compare(a.Path, b.Path) })
	if err := validateArtifactPaths(result.Entries); err != nil {
		return nil, err
	}
	return result, nil
}

func matchLoadFailureInclude(entry *core.Artifact, include []string) (bool, error) {
	if len(include) == 0 {
		return true, nil
	}
	selection := &core.Artifacts{Entries: []*core.Artifact{entry}}
	for _, include := range include {
		for _, pattern := range core.IncludePatterns(include) {
			selected, err := selection.FilterPattern(pattern)
			if err != nil {
				return false, err
			}
			if len(selected.Entries) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// loadFailureArtifacts stands each module that failed to load up as a
// <module>/load check, named like the module's artifacts would be.
func loadFailureArtifacts(
	parent dagql.ObjectResult[*core.Workspace],
	cfg *workspace.Config,
	mains map[string]bool,
	mods []dagql.ObjectResult[*core.Module],
	failures []core.ModuleLoadFailure,
) []*core.Artifact {
	// A main's shorthand paths cannot start with another module's
	// address name. Name every module the workspace has, not only those the
	// include patterns loaded.
	var moduleNames []string
	addModule := func(name string) {
		if name := core.ArtifactTypeName(name); !slices.Contains(moduleNames, name) {
			moduleNames = append(moduleNames, name)
		}
	}
	for name := range cfg.Modules {
		addModule(name)
	}
	for name := range mains {
		addModule(name)
	}
	for _, mod := range mods {
		addModule(mod.Self().Name())
	}
	for _, failure := range failures {
		addModule(failure.Name)
	}
	slices.Sort(moduleNames)
	var entries []*core.Artifact
	seen := map[string]bool{}
	for _, failure := range failures {
		if seen[failure.Name] {
			continue
		}
		seen[failure.Name] = true
		name := core.ArtifactTypeName(failure.Name)
		// The loader reports whether the failed module is the main;
		// the policy that names healthy mains covers the rest.
		if failure.Entrypoint || mains[failure.Name] {
			failure.Entrypoint = true
			failure.Siblings = slices.DeleteFunc(slices.Clone(moduleNames), func(sibling string) bool { return sibling == name })
		}
		entries = append(entries, &core.Artifact{
			ModuleName: failure.Name, Path: []string{name, "load"}, DimensionKeys: []*core.ArtifactDimensionKey{},
			Directives: []string{"check"}, TypeName: "Check", LoadFailure: &failure, Workspace: parent,
		})
	}
	return entries
}

func (s *workspaceSchema) sdkArtifactNodes(ctx context.Context, parent dagql.ObjectResult[*core.Workspace], cfg *workspace.Config, mains map[string]bool) ([]*core.ModTreeNode, error) {
	var nodes []*core.ModTreeNode
	sdks, err := s.sdks(ctx, parent, struct{}{})
	if err != nil {
		return nil, err
	}
	for _, sdk := range sdks {
		root, err := core.NewArtifactTree(ctx, sdk)
		if err != nil {
			return nil, err
		}
		provider := cfg.SDKs[sdk.Self().Name].Module
		reparentWorkspaceTreeRoot(root, provider, mains[provider])
		targets, err := core.ArtifactNodes(ctx, root)
		if err != nil {
			return nil, err
		}
		sdkName := sdk.Self().Name
		if displayName := map[string]string{
			"go": "Go", "python": "Python", "typescript": "TypeScript",
			"php": "PHP", "dang": "Dang", "java": "Java", "elixir": "Elixir",
		}[sdkName]; displayName != "" {
			sdkName = displayName
		}
		for _, target := range targets {
			if target.Parent == root && target.Name == "generate" {
				target.Description = fmt.Sprintf("re-generate modules and clients managed by the %s SDK", sdkName)
			}
			if target != root {
				nodes = append(nodes, target)
			}
		}
	}
	return nodes, nil
}

// Entries must be sorted by path before checking for duplicate paths.
func validateArtifactPaths(entries []*core.Artifact) error {
	for i := 1; i < len(entries); i++ {
		if slices.Equal(entries[i-1].Path, entries[i].Path) && len(entries[i-1].DimensionDefinitions()) == len(entries[i].DimensionDefinitions()) {
			return fmt.Errorf("ambiguous artifact path %q", strings.Join(entries[i].Path, "/"))
		}
	}
	return nil
}

func artifactGeneratorNode(node *core.ModTreeNode) *core.ModTreeNode {
	for ; node != nil; node = node.Parent {
		if slices.Contains(node.Directives, "generate") {
			return node
		}
	}
	return nil
}

func (*artifactsSchema) filterDirectives(_ context.Context, parent *core.Artifacts, args artifactDirectiveFilterArgs) (*core.Artifacts, error) {
	return parent.FilterDirectives(args.Directives, args.Exclude), nil
}

func (*artifactsSchema) description(_ context.Context, parent *core.Artifact, _ struct{}) (string, error) {
	return parent.Description(), nil
}

func (*artifactsSchema) artifactWorkspace(_ context.Context, parent *core.Artifact, _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.Workspace]], error) {
	if parent.Workspace.Self() == nil {
		return dagql.Null[dagql.ObjectResult[*core.Workspace]](), nil
	}
	return dagql.NonNull(parent.Workspace), nil
}

func (*artifactsSchema) loadError(_ context.Context, artifact *core.Artifact, _ struct{}) (string, error) {
	if artifact.LoadFailure != nil {
		return artifact.LoadFailure.Message, nil
	}
	return "", nil
}

func (*artifactsSchema) asExpertise(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (dagql.ObjectResultArray[*core.Expertise], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var items dagql.ObjectResultArray[*core.Artifact]
	if err := srv.Select(ctx, parent, &items, dagql.Selector{Field: "items", View: currentCallView(ctx)}); err != nil {
		return nil, err
	}
	// Validate every signature before creating any entry. Artifact types still
	// reflect return types; an explicit selection may include plain LLM transforms.
	for _, item := range items {
		// A broken module under the selection fails with its load error, not
		// as an artifact that is not a source of expertise.
		if failure := item.Self().LoadFailure; failure != nil {
			return nil, fmt.Errorf("%s", failure.Message)
		}
		if _, err := core.NewExpertise(item.Self()); err != nil {
			return nil, err
		}
	}
	entries := make(dagql.ObjectResultArray[*core.Expertise], len(items))
	for i, item := range items {
		if err := srv.Select(ctx, item, &entries[i], dagql.Selector{Field: "__expertise"}); err != nil {
			return nil, err
		}
	}
	return entries, nil
}
func (*artifactsSchema) asGenerators(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (dagql.ObjectResultArray[*core.Generator], error) {
	return artifactValuesAs[*core.Generator](ctx, parent)
}

// Generation can repair a module that fails to load, so a load failure does
// not stop the other generators. Other conversions report it.
func skipsLoadFailures(typeName string) bool {
	return typeName == "Generator"
}

// checkValueConcurrency is how many checks asChecks evaluates at once.
// Evaluating a check's value doesn't run it.
const checkValueConcurrency = 100

func (*artifactsSchema) asChecks(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (dagql.ScheduledObjectResultArray[*core.Check], error) {
	srv, items, err := artifactItemsAs[*core.Check](ctx, parent)
	if err != nil {
		return dagql.ScheduledObjectResultArray[*core.Check]{}, err
	}
	view := currentCallView(ctx)
	values := make(dagql.ObjectResultArray[*core.Check], len(items))
	errs := make([]error, len(items))
	var group errgroup.Group
	group.SetLimit(checkValueConcurrency)
	// Many checks run through the same collections: evaluate each of those once.
	ctx = core.WithSharedArtifactCollections(ctx)
	for i, item := range items {
		group.Go(func() error {
			errs[i] = srv.Select(ctx, item, &values[i], dagql.Selector{Field: "value", View: view})
			return nil
		})
	}
	_ = group.Wait()
	// Report the first error in list order, as evaluating one after another
	// would.
	for _, err := range errs {
		if err != nil {
			return dagql.ScheduledObjectResultArray[*core.Check]{}, err
		}
	}
	artifacts := make([]*core.Artifact, len(items))
	for i, item := range items {
		artifacts[i] = item.Self()
	}
	return dagql.ScheduledObjectResultArray[*core.Check]{
		ObjectResultArray: values,
		StartOrder:        core.ArtifactTreeOrder(artifacts),
	}, nil
}
func (*artifactsSchema) asChangesets(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (dagql.ObjectResultArray[*core.Changeset], error) {
	return artifactValuesAs[*core.Changeset](ctx, parent)
}
func (*artifactsSchema) asServices(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], _ struct{}) (dagql.ObjectResultArray[*core.Service], error) {
	return artifactValuesAs[*core.Service](ctx, parent)
}

func artifactValuesAs[T dagql.Typed](ctx context.Context, parent dagql.ObjectResult[*core.Artifacts]) (dagql.ObjectResultArray[T], error) {
	srv, items, err := artifactItemsAs[T](ctx, parent)
	if err != nil {
		return nil, err
	}
	view := currentCallView(ctx)
	values := make(dagql.ObjectResultArray[T], len(items))
	for i, item := range items {
		if err := srv.Select(ctx, item, &values[i], dagql.Selector{Field: "value", View: view}); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// artifactItemsAs returns the selection's artifacts to convert to T, each
// validated to be one.
func artifactItemsAs[T dagql.Typed](ctx context.Context, parent dagql.ObjectResult[*core.Artifacts]) (*dagql.Server, dagql.ObjectResultArray[*core.Artifact], error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, nil, err
	}
	var value T
	typeName := value.Type().NamedType
	var items dagql.ObjectResultArray[*core.Artifact]
	if err := srv.Select(ctx, parent, &items, dagql.Selector{Field: "items", View: currentCallView(ctx)}); err != nil {
		return nil, nil, err
	}
	if skipsLoadFailures(typeName) {
		items = slices.DeleteFunc(slices.Clone(items), func(item dagql.ObjectResult[*core.Artifact]) bool {
			return item.Self().LoadFailure != nil
		})
	}
	// Validate the whole selection before evaluating any artifact.
	for _, item := range items {
		if err := item.Self().AssertType(ctx, []string{core.ArtifactTypeName(typeName)}); err != nil {
			return nil, nil, err
		}
	}
	return srv, items, nil
}
