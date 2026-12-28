package daggercmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/util/parallel"
	"github.com/dagger/dagger/util/patchpreview"
	telemetry "github.com/dagger/otel-go"
	"github.com/dagger/querybuilder"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type artifactObjectValue struct {
	ID   core.ID
	Type string `json:"__typename"`
}

type artifactValueResult struct {
	Artifact struct {
		URI  string
		Path []string
	}
	Value *artifactObjectValue
	Error *artifactExecutionError
}

type artifactExecutionItem struct {
	ID         core.ID
	URI        string
	Path       []string
	Directives []string
	LoadError  string
	Workspace  *struct{ ID core.ID }
	TypeName   string
	// ModuleName and Coordinates are read for the commands that tell checks
	// apart across two workspaces: see readKeyedEvaluationItems.
	ModuleName  string
	Coordinates []struct{ Dimension, Key string }
	// StartRank is the item's place in its source list's start order.
	StartRank int `json:"-"`
	matrix    string
}

type artifactExecutionError struct {
	Message string
	Values  []struct{ Name, Value string }
}

// evaluateArtifacts evaluates each of artifacts in a job of its own, at most
// maxConcurrency at once. onEvaluated, when set, is called with each artifact
// that evaluated, within its job's span, once the artifact no longer holds
// its concurrency slot.
func evaluateArtifacts(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, failFast bool, maxConcurrency int, onEvaluated func(context.Context, *artifactValueResult)) ([]artifactValueResult, error) {
	if maxConcurrency < 0 {
		return nil, fmt.Errorf("maxConcurrency must not be negative: %d", maxConcurrency)
	}
	items, err := readEvaluationItems(ctx, dag, artifacts, maxConcurrency > 0)
	finishArtifactPreparation(ctx, err)
	if err != nil {
		return nil, err
	}
	return runArtifactItems(ctx, dag, items, failFast, maxConcurrency, onEvaluated)
}

// readEvaluationItems lists the public artifact rows used for execution.
func readEvaluationItems(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, ordered bool) ([]artifactExecutionItem, error) {
	fields := "uri typeName directives workspace { id }"
	if ordered {
		fields += " " + artifactOrderFields
	}
	items, err := readArtifactItems(ctx, dag, artifacts, fields)
	if err == nil && ordered {
		rankArtifactItems(items)
	}
	return items, err
}

const artifactOrderFields = "moduleName coordinates: dimensionKeys { dimension key }"

func readArtifactItems(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, fields string) ([]artifactExecutionItem, error) {
	ctx = artifactPreparationContext(ctx)
	id, err := artifacts.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Selection struct{ Items []artifactExecutionItem }
	}
	query := `query($id: ID!) { selection: node(id: $id) { ... on Artifacts {
		items { id path loadError ` + fields + ` }
	} } }`
	err = dag.Do(ctx, &dagger.Request{Query: query, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	return response.Selection.Items, err
}

// runArtifactItems evaluates items, as many at once as maxConcurrency says
// (all of them for 0), and returns their results in their order.
func runArtifactItems(ctx context.Context, dag *dagger.Client, items []artifactExecutionItem, failFast bool, maxConcurrency int, onEvaluated func(context.Context, *artifactValueResult)) ([]artifactValueResult, error) {
	groups := newCheckGroups(ctx, items)
	defer groups.close()
	results := make([]artifactValueResult, len(items))
	// Each With method copies the job list. Configure each job from empty
	// defaults and collect it once, so building the list stays linear.
	defaults := parallel.New().WithRollupSpans(true)
	jobs := parallel.New().WithFailFast(failFast)
	jobs.Jobs = make([]parallel.Job, 0, len(items))
	isRemote := func(item artifactExecutionItem) bool {
		return checksScaleOut && item.TypeName == "Check" && item.LoadError == "" && item.Workspace != nil
	}
	// Local items take slots in rank order, even when a selection runs
	// a subset of a list. Remote items do not take local slots.
	var gate *startGate
	var ranks []int
	if maxConcurrency > 0 {
		var local int
		ranks, local = artifactStartRanks(itemStartOrder(items), func(i int) bool { return !isRemote(items[i]) })
		gate = newStartGate(maxConcurrency, local)
	}
	var syncFields sync.Map
	for i, item := range items {
		results[i].Artifact.URI, results[i].Artifact.Path = item.URI, item.Path
		isCheck := item.TypeName == "Check"
		remote := isRemote(item)
		var attrs []attribute.KeyValue
		isGenerator := slices.Contains(item.Directives, "generate")
		if isGenerator {
			attrs = append(attrs, attribute.String(telemetry.GeneratorNameAttr, item.URI))
		}
		job := defaults.WithTracing(!isCheck).WithRollupLogs(!isGenerator).WithJob(dagaddress.SpanLabel(item.URI), func(ctx context.Context) error {
			err := func() error {
				if err := ctx.Err(); err != nil {
					if gate != nil && !remote {
						gate.skip(ranks[i])
					}
					return err
				}
				if gate != nil && !remote {
					if err := gate.acquire(ctx, ranks[i]); err != nil {
						return err
					}
					defer gate.release()
				}
				return evaluateArtifactItem(ctx, dag, item.ID, &results[i], &syncFields)
			}()
			if err == nil && onEvaluated != nil {
				// Past the limit: the caller's follow-up isn't the artifact's
				// work, so it doesn't hold a slot another artifact could use.
				onEvaluated(ctx, &results[i])
			}
			if err != nil {
				if results[i].Error != nil {
					return err
				}
				results[i].Error = &artifactExecutionError{Message: err.Error()}
				var extended interface {
					error
					Extensions() map[string]any
				}
				if errors.As(err, &extended) {
					for name, value := range extended.Extensions() {
						encoded, encodeErr := json.Marshal(value)
						if encodeErr == nil {
							results[i].Error.Values = append(results[i].Error.Values, struct{ Name, Value string }{name, string(encoded)})
						}
					}
				}
				if isGenerator {
					// Exec errors retain their output even on cache hits. Report it
					// on this execution's span instead of relying on old exec logs.
					reportArtifactFailureOutput(ctx, results[i].Error)
				}
			}
			return err
		}, attrs...)
		task := job.Jobs[0]
		if group := groups[item.checkGroupKey()]; group != nil {
			run := task.Run
			task = parallel.Job{Func: func(ctx context.Context) (err error) {
				defer func() { group.finish(err) }()
				return run(group.context(ctx))
			}}
		}
		jobs.Jobs = append(jobs.Jobs, task)
	}
	if err := jobs.Run(ctx); err != nil {
		for i := range results {
			if results[i].Value == nil && results[i].Error == nil {
				results[i].Error = &artifactExecutionError{Message: context.Canceled.Error()}
			}
		}
	}
	return results, nil
}

// artifactStartOrder uses the public row metadata to build a tree of
// modules, fields and collection keys. The matrix name gives the field
// suffix after the nearest collection. The ordered keys go between the
// collection path and that suffix, since the public path omits accessors.
func artifactStartOrder(items []artifactExecutionItem) []int {
	return artifact.TreeOrder(len(items), func(i int) []artifact.OrderSegment {
		item := items[i]
		collectionPathLen := len(item.Path)
		addr, err := dagaddress.Parse(item.URI)
		if err == nil && addr.Matrix != "" {
			collectionPathLen = max(0, collectionPathLen-strings.Count(addr.Matrix, "."))
		}
		path := make([]artifact.OrderSegment, 0, 1+len(item.Path)+len(item.Coordinates))
		path = append(path, artifact.OrderSegment{Name: item.ModuleName})
		for _, field := range item.Path[:collectionPathLen] {
			path = append(path, artifact.OrderSegment{Name: field})
		}
		for _, key := range item.Coordinates {
			if key.Dimension != artifact.ModuleDimension {
				path = append(path, artifact.OrderSegment{Name: key.Key, Key: true})
			}
		}
		for _, field := range item.Path[collectionPathLen:] {
			path = append(path, artifact.OrderSegment{Name: field})
		}
		return path
	})
}

// rankArtifactItems records each item's place in its source list's start order.
func rankArtifactItems(items []artifactExecutionItem) {
	for rank, i := range artifactStartOrder(items) {
		items[i].StartRank = rank
	}
}

// artifactStartRanks gives each item that takes a local slot its rank in
// order, and every other item -1. It returns the ranks by item, and how many
// items have one.
func artifactStartRanks(order []int, local func(int) bool) ([]int, int) {
	ranks := make([]int, len(order))
	n := 0
	for _, i := range order {
		ranks[i] = -1
		if local(i) {
			ranks[i] = n
			n++
		}
	}
	return ranks, n
}

// itemStartOrder is the order to start items in: by StartRank, and in list
// order where ranks are equal, as for items read in separate lists.
func itemStartOrder(items []artifactExecutionItem) []int {
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return items[a].StartRank - items[b].StartRank })
	return order
}

func evaluateArtifactItem(ctx context.Context, dag *dagger.Client, id core.ID, result *artifactValueResult, syncFields *sync.Map) error {
	var response struct {
		Node struct {
			Value *artifactObjectValue
		}
	}
	if err := dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Artifact { value { id __typename } } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &response}); err != nil {
		return err
	}
	result.Value = response.Node.Value
	if result.Value == nil {
		return fmt.Errorf("artifact has no value")
	}
	typeName := result.Value.Type
	lookup, _ := syncFields.LoadOrStore(typeName, sync.OnceValues(func() (*introspection.Field, error) {
		var schema struct{ Type introspection.Type }
		err := dag.Do(ctx, &dagger.Request{
			Query: `query($type: String!) { type: __type(name: $type) { fields {
			 name args { defaultValue type { kind } }
			 type { kind name ofType { kind name ofType { kind name ofType { kind name } } } }
			} } }`,
			Variables: map[string]any{"type": typeName},
		}, &dagger.Response{Data: &schema})
		if err != nil {
			return nil, err
		}
		for _, field := range schema.Type.Fields {
			if field.Name == "sync" && !slices.ContainsFunc(field.Args, func(arg introspection.InputValue) bool {
				return arg.TypeRef.Kind == introspection.TypeKindNonNull && arg.DefaultValue == nil
			}) {
				return field, nil
			}
		}
		return nil, nil
	}))
	syncField, err := lookup.(func() (*introspection.Field, error))()
	if err != nil || syncField == nil {
		return err
	}
	returnType := syncField.TypeRef
	for returnType.OfType != nil {
		returnType = returnType.OfType
	}
	selection := "sync"
	retain := syncField.TypeRef.IsObject() && returnType.Name == typeName
	if retain {
		selection += " { id"
		if typeName == "Check" {
			selection += " pass error { message values { name value } }"
		}
		selection += " }"
	} else if returnType.Kind == introspection.TypeKindObject || returnType.Kind == introspection.TypeKindInterface || returnType.Kind == introspection.TypeKindUnion {
		selection += " { __typename }"
	}
	if !retain {
		return dag.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!) { node(id: $id) { ... on ` + typeName + ` { ` + selection + ` } } }`,
			Variables: map[string]any{"id": result.Value.ID},
		}, &dagger.Response{})
	}
	var completed struct {
		Node struct {
			Sync struct {
				ID    core.ID
				Pass  bool
				Error *artifactExecutionError
			}
		}
	}
	err = dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on ` + typeName + ` { ` + selection + ` } } }`,
		Variables: map[string]any{"id": result.Value.ID},
	}, &dagger.Response{Data: &completed})
	if err != nil {
		return err
	}
	if completed.Node.Sync.ID != "" {
		result.Value.ID = completed.Node.Sync.ID
	}
	if typeName == "Check" && !completed.Node.Sync.Pass {
		result.Error = completed.Node.Sync.Error
		if result.Error == nil {
			result.Error = &artifactExecutionError{Message: "check failed"}
		}
		return errors.New(result.Error.Message)
	}
	return nil
}

func artifactResultErrors(results []artifactValueResult) error {
	var failures []error
	for _, result := range results {
		if result.Error != nil {
			failures = append(failures, fmt.Errorf("%s: %s", result.Artifact.URI, result.Error.Message))
		}
	}
	return errors.Join(failures...)
}

// artifactResultErrorsWithOutput also shows the command and output of a
// failed exec. Use it where the frontend does not show the exec's own logs,
// such as a generator's deferred work.
func artifactResultErrorsWithOutput(results []artifactValueResult) error {
	var failures []error
	for _, result := range results {
		if result.Error == nil {
			continue
		}
		msg := result.Artifact.URI + ": " + result.Error.Message
		values := map[string]json.RawMessage{}
		for _, value := range result.Error.Values {
			values[value.Name] = json.RawMessage(value.Value)
		}
		var cmd []string
		if err := json.Unmarshal(values["cmd"], &cmd); err == nil && len(cmd) > 0 {
			msg += "\nCommand: " + strings.Join(cmd, " ")
		}
		for _, stream := range []string{"stdout", "stderr"} {
			var output string
			if err := json.Unmarshal(values[stream], &output); err == nil && strings.TrimSpace(output) != "" {
				msg += "\n" + strings.ToUpper(stream[:1]) + stream[1:] + ":\n" + strings.TrimRight(output, "\n")
			}
		}
		failures = append(failures, errors.New(msg))
	}
	return errors.Join(failures...)
}

func artifactWorkspaceConfig(ctx context.Context, ws *core.Workspace) (*workspace.Config, error) {
	config, err := ws.ConfigRead(ctx, core.WorkspaceConfigReadOpts{Effective: true})
	if err != nil {
		return nil, err
	}
	return workspace.ParseConfig([]byte(config))
}

// commandArtifactsAt applies shared filters to the selected artifacts. If at
// is set, list the selected paths there instead of looking them up again.
func commandArtifactsAt(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses, at []string, strict bool, keys ...dagaddress.Pair) (*core.Artifacts, error) {
	parsed, err := parseArtifactAddresses(addresses)
	if err != nil {
		return nil, err
	}
	workspaceID, err := ws.ID(ctx)
	if err != nil {
		return nil, err
	}
	ws = core.Ref[*core.Workspace](core.NewQuery(dag), workspaceID)
	parsed, err = resolveMatrixSelectors(ctx, dag, ws, cmd, addresses, parsed, keys)
	if err != nil {
		return nil, err
	}
	for _, address := range parsed {
		if address.Matrix != "" || len(address.Query) == 0 {
			continue
		}
		defs, err := artifactDimensions(ctx, dag, ws.Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths([]*dagaddress.Address{address}, keys...)}))
		if err != nil {
			return nil, err
		}
		if err := bindArtifactDimensions(address.Query, defs); err != nil {
			return nil, err
		}
	}
	shared, err := sharedArtifactFilters(parsed)
	if err != nil {
		return nil, err
	}
	shared.Query = append(shared.Query, keys...)
	include := at
	if include == nil {
		include = artifactPaths(parsed, keys...)
	}
	selection := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: include})
	if strict {
		if err := requireArtifactModules(ctx, dag, selection, shared.DimensionFilters()); err != nil {
			return nil, err
		}
	}
	return filterArtifactAddress(selection, shared), nil
}

func sharedArtifactFilters(addresses []*dagaddress.Address) (*dagaddress.Address, error) {
	var previous string
	for i, address := range addresses {
		types := slices.Clone(address.Types)
		slices.Sort(types)
		types = slices.Compact(types)
		filters := address.DimensionFilters()
		for i := range filters {
			slices.Sort(filters[i].Keys)
			filters[i].Keys = slices.Compact(filters[i].Keys)
		}
		slices.SortFunc(filters, func(a, b dagaddress.DimensionFilter) int {
			if order := strings.Compare(a.Dimension, b.Dimension); order != 0 {
				return order
			}
			if a.Absent == b.Absent {
				return 0
			}
			if a.Absent {
				return 1
			}
			return -1
		})
		encoded, err := json.Marshal(struct {
			Types      []string
			Dimensions []dagaddress.DimensionFilter
		}{types, filters})
		if err != nil {
			return nil, err
		}
		if i > 0 && string(encoded) != previous {
			return nil, fmt.Errorf("addresses with different filters require a union of workspace views; use shared filter flags")
		}
		previous = string(encoded)
	}
	shared := &dagaddress.Address{Types: slices.Clone(addresses[0].Types), Query: slices.Clone(addresses[0].Query)}
	if len(addresses) == 1 {
		shared.Matrix = addresses[0].Matrix
	}
	return shared, nil
}

func requireArtifactModules(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, filters []dagaddress.DimensionFilter) error {
	// A failed module has no schema. Module selectors can exclude it; type
	// and collection selectors cannot prove that it has no matching artifacts.
	for _, filter := range filters {
		if filter.Dimension == artifact.ModuleDimension && filter.Absent {
			selection = selection.FilterURI("dag://?!module")
		} else if filter.Dimension == artifact.ModuleDimension && filter.Keys != nil {
			selection = selection.FilterDimensionKeys(filter.Dimension, filter.Keys)
		}
	}
	failures, err := artifactLoadFailures(ctx, dag, selection)
	if err != nil {
		return err
	}
	if len(failures) == 0 {
		return nil
	}
	messages := make([]string, len(failures))
	for i, failure := range failures {
		messages[i] = failure.LoadError
	}
	return fmt.Errorf("workspace modules could not be loaded: %s", strings.Join(messages, "\n"))
}

type artifactLoadFailure struct{ URI, ModuleName, Description, LoadError string }

func artifactLoadFailures(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) ([]artifactLoadFailure, error) {
	id, err := artifacts.FilterPathPattern("*/load").ID(ctx)
	if err != nil {
		return nil, err
	}
	selected := querybuilder.Query().Client(dag.GraphQLClient()).Select("node").Arg("id", id).InlineFragment("Artifacts")
	var modules []struct{ Name string }
	if err := selected.Select("modules").SelectFields("name").Bind(&modules).Execute(ctx); err != nil {
		return nil, err
	}
	// A healthy module can expose a collection item field called load.
	// Remove its schema paths before items enumerates that collection.
	for _, module := range modules {
		selected = selected.Select("withoutUri").Arg("uri", module.Name+"/**")
	}
	var items []artifactLoadFailure
	err = selected.Select("items").SelectFields("uri", "moduleName", "description", "loadError").Bind(&items).Execute(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(item artifactLoadFailure) bool { return item.LoadError == "" }), nil
}

// Command list output uses the same dimension flags as command execution.
func registerCommandArtifactFlags(cmd *cobra.Command) {
	registerArtifactListFlags(cmd)
	cmd.Flags().StringP("format", "f", "table", "Output `FORMAT`: table, link, or cli (requires --list)")
}

func isArtifactCommand(cmd *cobra.Command) bool {
	return len(commandArtifactTypes(cmd)) > 0
}

func commandArtifactsWithFlags(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses []string, strict bool) (*core.Artifacts, error) {
	return commandArtifactsWithFlagsAt(ctx, dag, ws, cmd, addresses, nil, strict)
}

// commandArtifactsWithFlagsAt is commandArtifactsWithFlags listing the paths
// at, as commandArtifactsAt does.
func commandArtifactsWithFlagsAt(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses, at []string, strict bool) (*core.Artifacts, error) {
	keys := artifactKeyFlags(cmd)
	if len(keys) > 0 {
		parsed, err := parseArtifactAddresses(addresses)
		if err != nil {
			return nil, err
		}
		defs, err := artifactDimensions(ctx, dag, ws.Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(parsed, keys...)}))
		if err != nil {
			return nil, err
		}
		if err := validateArtifactDimensionFlags(cmd, defs); err != nil {
			return nil, err
		}
		if err := bindArtifactDimensions(keys, defs); err != nil {
			return nil, err
		}
	}
	return commandArtifactsAt(ctx, dag, ws, cmd, addresses, at, strict, keys...)
}

func validateArtifactListFlags(cmd *cobra.Command) error {
	return checkArtifactListFlags(cmd, cmd.Flags().Changed, func(flag *pflag.Flag) string { return flag.Value.String() })
}

// checkArtifactListFlags is validateArtifactListFlags over flag values that
// value reads, and changed reports, so a command line can be checked without
// parsing it into cmd.
func checkArtifactListFlags(cmd *cobra.Command, changed func(string) bool, value func(*pflag.Flag) string) error {
	if isArtifactCommand(cmd) {
		if flag := cmd.Flags().Lookup("list"); flag == nil || value(flag) != "true" {
			for _, name := range []string{"all", "absolute", "abs", "format"} {
				if changed(name) {
					return fmt.Errorf("--%s requires --list", name)
				}
			}
		}
	}
	if flag := cmd.Flags().Lookup("format"); flag != nil && (isArtifactCommand(cmd) || cmd.Name() == "list" || cmd.Annotations[artifactListType] != "" || cmd.Annotations[artifactListMatrix] != "") {
		return validateArtifactListFormat(value(flag))
	}
	return nil
}

// Preserve explicit check selection policy when a listed row is copied.
func artifactListReplayArgs(cmd *cobra.Command) []string {
	var args []string
	workspace, selected := "", false
	if flag := cmd.Flag("workspace"); flag != nil && flag.Changed {
		workspace, selected = flag.Value.String(), true
	}
	if addresses, err := parseArtifactAddresses(cmd.Flags().Args()); err == nil {
		for _, address := range addresses {
			if address.Absolute {
				workspace, selected = address.Workspace+"@"+address.Version, true
				break
			}
		}
	}
	if selected {
		args = append(args, "-W", workspace)
	}
	if cmd.Flags().Changed("generated") {
		args = append(args, "--generated="+cmd.Flag("generated").Value.String())
	}
	skip, _ := cmd.Flags().GetStringArray("skip")
	for _, pattern := range skip {
		args = append(args, "--skip="+pattern)
	}
	return args
}

// reportGeneratorChanges records what a generator changed on its span (see
// telemetryattrs.GeneratorChangesAttr): its changeset's diff stat, so the
// report can say the generator changed files, and which. A generator that
// changed nothing, or whose stat can't be read, gets no attribute: the stat
// is for display, and the changeset is still applied as usual. dir is the
// directory, from the workspace root, that the generator's changeset is
// relative to ("" for the root), so its paths read from the root, as the
// changes `dagger generate` applies do.
func reportGeneratorChanges(ctx context.Context, dag *dagger.Client, value *artifactObjectValue, dir string) {
	if value == nil || value.Type != "Generator" {
		return
	}
	generatorSpan := trace.SpanFromContext(ctx)
	// Reading the stat is bookkeeping, not the generator's work: keep its
	// queries out of the generator's row.
	statCtx, statSpan := Tracer().Start(ctx, "diff stat", telemetry.Internal(), telemetry.Encapsulate())
	entries, err := idtui.PreviewPatch(statCtx, dag, core.Ref[*core.Generator](core.NewQuery(dag), value.ID).Changeset())
	statSpan.End()
	if err != nil {
		slog.Debug("failed to read a generator's diff stat", "error", err)
		return
	}
	if len(entries) == 0 {
		return
	}
	if dir != "" {
		for i := range entries {
			entries[i].Path = dir + "/" + entries[i].Path
			if entries[i].OldPath != "" {
				entries[i].OldPath = dir + "/" + entries[i].OldPath
			}
		}
	}
	entries = patchpreview.Normalize(entries)
	changes := dagui.GeneratorChanges{Files: len(entries)}
	for i, entry := range entries {
		changes.Added += entry.Added
		changes.Removed += entry.Removed
		if i < dagui.MaxGeneratorChangeEntries {
			changes.Entries = append(changes.Entries, dagui.GeneratorChange{
				Path: entry.Path, OldPath: entry.OldPath, Kind: entry.Kind,
				Added: entry.Added, Removed: entry.Removed,
			})
		}
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		return
	}
	generatorSpan.SetAttributes(attribute.String(telemetryattrs.GeneratorChangesAttr, string(encoded)))
}

func reportArtifactFailureOutput(ctx context.Context, failure *artifactExecutionError) {
	if failure == nil {
		return
	}
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()
	for _, value := range failure.Values {
		var output string
		if value.Name != "stdout" && value.Name != "stderr" {
			continue
		}
		if err := json.Unmarshal([]byte(value.Value), &output); err != nil || output == "" {
			continue
		}
		if value.Name == "stdout" {
			fmt.Fprint(stdio.Stdout, output)
		} else {
			fmt.Fprint(stdio.Stderr, output)
		}
	}
}
