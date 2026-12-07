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
	"github.com/dagger/dagger/util/parallel"
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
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
	CheckGroup string
	Workspace  *struct{ ID core.ID }
	TypeURI    string
	// ModuleName and Coordinates are read for the commands that tell checks
	// apart across two workspaces: see readKeyedEvaluationItems.
	ModuleName  string
	Coordinates []struct{ Dimension, Key string }
	// StartRank is the item's place in the engine's start order for the list
	// it was read in (see Artifacts.__evaluationOrder): items take the
	// limit's slots lowest rank first.
	StartRank int `json:"-"`
	matrix    *dagaddress.Address
}

type artifactExecutionError struct {
	Message string
	Values  []struct{ Name, Value string }
}

func evaluateArtifacts(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, failFast bool, maxConcurrency int) ([]artifactValueResult, error) {
	if maxConcurrency < 0 {
		return nil, fmt.Errorf("maxConcurrency must not be negative: %d", maxConcurrency)
	}
	items, err := readEvaluationItems(ctx, dag, artifacts)
	finishArtifactPreparation(ctx, err)
	if err != nil {
		return nil, err
	}
	return runArtifactItems(ctx, dag, items, failFast, maxConcurrency)
}

// readEvaluationItems lists the items of a selection that evaluating it runs,
// one for each check, generator or collection item.
func readEvaluationItems(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) ([]artifactExecutionItem, error) {
	return readEvaluationItemsWith(ctx, dag, artifacts, addressFields)
}

// readKeyedEvaluationItems reads the items with what makes the key of each
// check, in the same query.
func readKeyedEvaluationItems(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) ([]artifactExecutionItem, error) {
	return readEvaluationItemsWith(ctx, dag, artifacts, addressFields+" "+keyFields)
}

const (
	// addressFields reads the address of each item.
	addressFields = "uri(dimensionKeys: true)"
	// keyFields reads what makes the key of each check.
	keyFields = "moduleName coordinates: dimensionKeys(all: true) { dimension key }"
)

// readEvaluationItemsWith reads the items with the fields every run needs, and
// with extraFields.
func readEvaluationItemsWith(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, extraFields string) ([]artifactExecutionItem, error) {
	preparationCtx := artifactPreparationContext(ctx)
	id, err := artifacts.ID(preparationCtx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Selection struct {
			Items []artifactExecutionItem
			Order []int
		}
	}
	// Older engines lack the hidden fields: without __checkGroup they keep
	// their existing reporting, and without __evaluationOrder items start in
	// list order.
	optional := map[string]string{
		"Artifact.__checkGroup":       "checkGroup: __checkGroup ",
		"Artifacts.__evaluationOrder": "order: __evaluationOrder",
	}
	query := `query($id: ID!) { selection: node(id: $id) { ... on Artifacts {
		 items: __evaluationItems { id typeURI: uri(dimensionKeys: false, typeAssertion: true) path directives loadError checkGroup: __checkGroup workspace { id } ` + extraFields + ` }
		 order: __evaluationOrder
		} } }`
	for {
		err = dag.Do(preparationCtx, &dagger.Request{Query: query, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
		stripped := query
		for _, field := range missingQueryFields(err) {
			if text := optional[field]; text != "" {
				stripped = strings.Replace(stripped, text, "", 1)
			}
		}
		if stripped == query {
			break
		}
		query = stripped
	}
	if err != nil {
		return nil, err
	}
	items := response.Selection.Items
	ranks, err := startRanks(response.Selection.Order, len(items))
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].StartRank = ranks[i]
	}
	return items, nil
}

// runArtifactItems evaluates items, as many at once as maxConcurrency says
// (all of them for 0), and returns their results in their order.
func runArtifactItems(ctx context.Context, dag *dagger.Client, items []artifactExecutionItem, failFast bool, maxConcurrency int) ([]artifactValueResult, error) {
	for i := range items {
		item := &items[i]
		addr, err := dagaddress.Parse(item.URI)
		if err == nil && addr.Matrix != "" {
			item.matrix = addr
			item.CheckGroup = ""
			if len(addr.Query) > 0 {
				item.CheckGroup = addr.Matrix
			}
		}
	}
	groups := newCheckGroups(ctx, items)
	defer groups.close()
	results := make([]artifactValueResult, len(items))
	// Each With method copies the job list. Configure each job from empty
	// defaults and collect it once, so building the list stays linear.
	defaults := parallel.New().WithRollupSpans(true)
	jobs := parallel.New().WithFailFast(failFast)
	jobs.Jobs = make([]parallel.Job, 0, len(items))
	isRemote := func(item artifactExecutionItem) bool {
		isCheck := strings.HasPrefix(item.TypeURI, "dag+check://")
		return isCheck && checksScaleOut && item.LoadError == "" && item.Workspace != nil
	}
	// Local items take the limit's slots in the engine's start order, lowest
	// StartRank first, whether they are all of a list's items or some of
	// them. Remote ones never take a slot, so they have no rank.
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
		isCheck := strings.HasPrefix(item.TypeURI, "dag+check://")
		remote := isRemote(item)
		var attrs []attribute.KeyValue
		isGenerator := slices.Contains(item.Directives, "generate")
		if isGenerator {
			attrs = append(attrs, attribute.String(telemetry.GeneratorNameAttr, item.URI))
		}
		job := defaults.WithTracing(!isCheck).WithRollupLogs(!isGenerator).WithJob(dagaddress.SpanLabel(item.URI), func(ctx context.Context) error {
			err := ctx.Err()
			if gate != nil && !remote {
				if err != nil {
					gate.skip(ranks[i])
				} else if err = gate.acquire(ctx, ranks[i]); err == nil {
					defer gate.release()
				}
			}
			if err == nil {
				err = evaluateArtifactItem(ctx, dag, item.ID, &results[i], &syncFields)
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

// artifactStartOrder checks the engine's start order for n items (see
// Artifacts.__evaluationOrder): indexes into the items, each named once. An
// engine without the field gives none, and items start in list order.
func artifactStartOrder(order []int, n int) ([]int, error) {
	if order == nil {
		order = make([]int, n)
		for i := range order {
			order[i] = i
		}
		return order, nil
	}
	if len(order) != n {
		return nil, fmt.Errorf("start order names %d items of %d", len(order), n)
	}
	seen := make([]bool, n)
	for _, i := range order {
		if i < 0 || i >= n || seen[i] {
			return nil, fmt.Errorf("start order is not a permutation of %d items", n)
		}
		seen[i] = true
	}
	return order, nil
}

// startRanks gives each of n items its place in the engine's start order
// for their list (see artifactStartOrder), by item.
func startRanks(order []int, n int) ([]int, error) {
	order, err := artifactStartOrder(order, n)
	if err != nil {
		return nil, err
	}
	ranks := make([]int, n)
	for rank, i := range order {
		ranks[i] = rank
	}
	return ranks, nil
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

// commandArtifacts applies shared filters to one selection of paths.
func commandArtifacts(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses []string, strict bool, keys ...dagaddress.Pair) (*core.Artifacts, error) {
	return commandArtifactsAt(ctx, dag, ws, cmd, addresses, nil, strict, keys...)
}

// commandArtifactsAt is commandArtifacts listing the paths at, when there are
// any, in place of those the addresses name: paths of what they select.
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
	if slices.ContainsFunc(shared.Query, func(p dagaddress.Pair) bool { return p.HasKey && strings.HasPrefix(p.Dimension, "type:") }) {
		var targets *core.Artifacts
		if cmd.Name() == "list" || cmd.Annotations[artifactListType] != "" || cmd.Annotations[artifactListCollection] != "" {
			defs, err := artifactDimensions(ctx, dag, selection)
			if err != nil {
				return nil, err
			}
			targets = listArtifactTargets(selection, cmd, defs)
		} else {
			targets, err = commandArtifactTargets(ctx, dag, ws, cmd, selection)
			if err != nil {
				return nil, err
			}
		}
		paths, err := readArtifactListPaths(ctx, dag, targets)
		if err != nil {
			return nil, err
		}
		selection, err = filterArtifactTypeKeys(selection, paths, shared)
		if err != nil {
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

type artifactLoadFailure struct{ URI, LoadError string }

func artifactLoadFailures(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) ([]artifactLoadFailure, error) {
	// Read schema metadata so a collection's own load field stays deferred.
	artifacts = artifacts.FilterPathPattern("*/load")
	id, err := artifacts.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct{ PathDefinitions []artifactLoadFailure }
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query ArtifactLoadErrors($id: ID!) {
  node(id: $id) { ... on Artifacts { pathDefinitions(typeAssertion: true) { uri loadError } } }
 }`, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	var failures []artifactLoadFailure
	for _, item := range response.Node.PathDefinitions {
		if item.LoadError != "" {
			failures = append(failures, item)
		}
	}
	return failures, nil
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
	if flag := cmd.Flags().Lookup("format"); flag != nil && (isArtifactCommand(cmd) || cmd.Name() == "list" || cmd.Annotations[artifactListType] != "" || cmd.Annotations[artifactListCollection] != "") {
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
