package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/Khan/genqlient/graphql"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/engine/client"
	"github.com/jinzhu/inflection"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const artifactSelectorKeyFlag = "dagger.io/artifact-selector-key"

const artifactDimensionFlag = "dagger.io/artifact-dimension"

const artifactListType = "dagger.io/list-type"
const artifactListCollection = "dagger.io/list-collection"

var listCmd = newListCommand()

func init() {
	inflection.AddUncountable("expertise")
}

func newListCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "list [TYPE | COLLECTION]",
		Short:             "List artifacts or collection items",
		Long:              "List artifact matrices by result type. Use -a to list their items.",
		Args:              cobra.ArbitraryArgs,
		RunE:              runArtifacts,
		ValidArgsFunction: cobra.NoFileCompletions,
	}
	cmd.AddGroup(&cobra.Group{ID: "types", Title: "Types:"}, &cobra.Group{ID: "collections", Title: "Collections:"})
	cmd.PersistentFlags().StringArrayP("type", "t", nil, "Select artifacts of this `TYPE` (repeat to select more)")
	registerArtifactListFlags(cmd)
	cmd.Flags().StringP("format", "f", "table", "Output `FORMAT`: table, link, or cli")
	setCommandCapabilities(cmd, mayCallEngine, maySelectWorkspace, mayReadWorkspaceConfig)
	return cmd
}

func registerArtifactListFlags(cmd *cobra.Command) {
	cmd.Flags().StringArray("module", nil, "Select artifacts from module `NAME`")
	cmd.Flags().Lookup("module").Annotations = map[string][]string{artifactDimensionFlag: {artifact.ModuleDimension}}
	cmd.Flags().BoolP("all", "a", false, "Expand matrices and list each item")
	// Both aliases share one value, including explicit false.
	absolute := new(bool)
	cmd.Flags().BoolVar(absolute, "absolute", false, "Show absolute links (alias: --abs)")
	cmd.Flags().BoolVar(absolute, "abs", false, "Alias for --absolute")
	cmd.Flags().Lookup("abs").Hidden = true
}

// Register only the allocated names. Plural flags select a collection; they do not take keys.
func registerArtifactDimensionHelp(cmd *cobra.Command, dimensions, selected artifact.Dimensions) {
	names := artifactDimensionFlagNames(cmd, dimensions)
	var types []string
	collections := map[string]bool{}
	for _, dimension := range dimensions {
		if dimension.Kind == "TYPE" {
			types = append(types, dimension.ItemType)
		} else if dimension.CollectionType != "" {
			types = append(types, dimension.CollectionType)
			collections[dimension.CollectionType] = true
		}
	}
	slices.Sort(types)
	typeCommands := artifactTypeCommands(slices.Compact(types), collections)
	for _, dimension := range selected {
		allocated := names[dimension.Identifier]
		if dimension.Kind == "MODULE" {
			continue
		}
		if dimension.Kind == "NAME" {
			if cmd.Flag(allocated.Key) == nil {
				cmd.Flags().StringArray(allocated.Key, nil, "Select artifacts by their full local field path `NAME`")
				cmd.Flags().Lookup(allocated.Key).Annotations = map[string][]string{artifactDimensionFlag: {dimension.Identifier}}
			}
			continue
		}
		if cmd.Flag(allocated.Key) == nil {
			key := cliName(dimension.KeyName)
			if key == "" {
				key = "key"
			}
			values := "dagger list " + cliName(dimension.CollectionType) + " -a"
			if dimension.Kind == "TYPE" {
				values = "dagger list --type=" + dimension.ItemType
				if !collections[dimension.ItemType] {
					for name, typ := range typeCommands {
						if typ == dimension.ItemType {
							values = "dagger list " + name
							break
						}
					}
				}
				key = "name"
			}
			usage := fmt.Sprintf("Select %s by `%s`. values: '%s'", artifactItemLabel(dimension.ItemType), key, values)
			if description := strings.TrimSpace(dimension.KeyDescription); description != "" {
				usage += "\n" + strings.ToUpper(key) + ": " + description
			}
			cmd.Flags().StringArray(allocated.Key, nil, usage)
			cmd.Flags().Lookup(allocated.Key).Annotations = map[string][]string{artifactDimensionFlag: {dimension.Identifier}}
		}
		if allocated.Presence != "" && cmd.Flag(allocated.Presence) == nil {
			cmd.Flags().Bool(allocated.Presence, false, "Select all "+artifactItemLabel(dimension.ItemType))
			cmd.Flags().Lookup(allocated.Presence).Annotations = map[string][]string{artifactDimensionFlag: {dimension.Identifier}, artifactPresenceFlag: {"true"}}
		}
	}
}

func artifactItemLabel(typeName string) string {
	if typeName == "" {
		return "items"
	}
	words := strings.Split(cliName(typeName), "-")
	if len(words) > 1 {
		// Keep the author's prefix casing: GoModule -> Go modules.
		words[0] = typeName[:len(words[0])]
	}
	words[len(words)-1] = inflection.Plural(words[len(words)-1])
	return strings.Join(words, " ")
}

// Keep each address intact: its type and dimension filters apply only to its path.
func parseArtifactAddresses(addresses []string) ([]*dagaddress.Address, error) {
	if len(addresses) == 0 {
		addresses = []string{""}
	}
	var parsed []*dagaddress.Address
	for _, address := range addresses {
		addr, err := dagaddress.Parse(address)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, addr)
	}
	return parsed, nil
}

// artifactClientParams binds an absolute address before workspace discovery.
// One command uses one workspace; relative addresses use that same workspace.
func artifactClientParams(params client.Params, addresses []string) (client.Params, error) {
	parsed, err := parseArtifactAddresses(addresses)
	if err != nil {
		return params, err
	}
	var selected string
	for _, address := range parsed {
		if !address.Absolute {
			continue
		}
		ref := address.Workspace + "@" + address.Version
		if selected != "" && selected != ref {
			return params, fmt.Errorf("addresses select different workspaces: %s and %s", selected, ref)
		}
		selected = ref
	}
	if selected != "" {
		params.Workspace = &selected
	}
	return params, nil
}

func artifactPaths(addresses []*dagaddress.Address, keys ...dagaddress.Pair) []string {
	var paths []string
	for _, addr := range addresses {
		if len(addresses) > 1 && addr.Matrix != "" {
			paths = append(paths, (&dagaddress.Address{Matrix: addr.Matrix}).String())
			continue
		}
		// A type key can be a suffix. Resolve it against schema paths before
		// narrowing discovery; only an explicit address path is exact here.
		path := addr.Path
		if path == "" {
			// Module selectors are known before schema discovery. Reuse include
			// narrowing without guessing which module owns a type or collection.
			// A type needs no binding, and its key resolves among the selected
			// modules' paths either way.
			var modules []string
			for _, pair := range slices.Concat(addr.Query, keys) {
				if strings.HasPrefix(pair.Dimension, "type:") {
					continue
				}
				if pair.Dimension != artifact.ModuleDimension {
					return nil // Preserve the schema scope used to bind other dimensions.
				}
				if pair.Absent {
					return nil
				}
				if pair.HasKey {
					modules = append(modules, pair.Key)
				}
			}
			if len(modules) == 0 {
				return nil // An unscoped address includes every path.
			}
			paths = append(paths, modules...)
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

func applyArtifactFilters(cmd *cobra.Command, addr *dagaddress.Address, artifacts *core.Artifacts) *core.Artifacts {
	types, _ := cmd.Flags().GetStringArray("type")
	if cmd.Flags().Changed("type") {
		names := make([]string, 0, len(types))
		for _, typ := range types {
			if typ != "" {
				names = append(names, cliName(typ))
			}
		}
		if len(names) == 0 {
			artifacts = artifacts.FilterTypes([]string{})
		} else {
			artifacts = filterArtifactAddress(artifacts, &dagaddress.Address{Types: names})
		}
	}
	return filterArtifactAddress(artifacts, addr)
}

// filterArtifactAddress applies the type and dimension filters of an address.
// It does not apply the path: Workspace.artifacts(include:) selects it.
func filterArtifactAddress(artifacts *core.Artifacts, addr *dagaddress.Address) *core.Artifacts {
	if addr.Matrix != "" {
		return artifacts.FilterURI(addr.String())
	}
	if len(addr.Types) > 0 {
		// Only the engine knows which concrete types these names match.
		artifacts = artifacts.FilterURI((&dagaddress.Address{Types: addr.Types}).String())
	}
	for _, filter := range addr.DimensionFilters() {
		if filter.Absent {
			artifacts = artifacts.FilterURI((&dagaddress.Address{Query: []dagaddress.Pair{{Dimension: filter.Dimension, Absent: true}}}).String())
		} else if filter.Keys == nil {
			artifacts = artifacts.FilterDimensions([]string{filter.Dimension})
		} else {
			artifacts = artifacts.FilterDimensionKeys(filter.Dimension, filter.Keys)
		}
	}
	return artifacts
}

func artifactKeyFlags(cmd *cobra.Command) []dagaddress.Pair {
	var pairs []dagaddress.Pair
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if dimension := flag.Annotations[artifactDimensionFlag]; len(dimension) > 0 {
			if key := flag.Annotations[artifactSelectorKeyFlag]; len(key) > 0 {
				if flag.Value.String() == "true" {
					pairs = append(pairs, dagaddress.Pair{Dimension: dimension[0], Key: key[0], HasKey: true})
				}
				return
			}
			if len(flag.Annotations[artifactPresenceFlag]) > 0 {
				if flag.Value.String() == "true" {
					pairs = append(pairs, dagaddress.Pair{Dimension: dimension[0]})
				}
				return
			}
			// GetStringArray serializes through CSV and loses a single empty key.
			values := flag.Value.(pflag.SliceValue).GetSlice()
			for _, value := range values {
				pairs = append(pairs, dagaddress.Pair{Dimension: dimension[0], Key: value, HasKey: true})
			}
		}
	})
	return pairs
}

func completeArtifactTypes(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	addresses, err := parseArtifactAddresses(args)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	var types []string
	params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, args)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	err = withEngineSilent(cmd.Context(), params, func(ctx context.Context, ec *client.Client) error {
		definitions, err := readArtifactTypes(ctx, ec.Dagger(), core.NewQuery(ec.Dagger()).CurrentWorkspace().Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(addresses)}))
		types = artifactTypeNames(definitions)
		return err
	})
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	for _, typ := range types {
		if name := cliName(typ); name != typ {
			types = append(types, name)
		}
	}
	return types, cobra.ShellCompDirectiveNoFileComp
}

func runArtifacts(cmd *cobra.Command, addresses []string) error {
	parsed, err := parseArtifactAddresses(addresses)
	if err != nil {
		return err
	}
	params, err := artifactClientParams(client.Params{SkipWorkspaceModules: true}, addresses)
	if err != nil {
		return err
	}
	flags := artifactKeyFlags(cmd)
	return withArtifactEngine(cmd.Context(), params, func(ctx context.Context, ec *client.Client) error {
		workspaceID, err := core.NewQuery(ec.Dagger()).CurrentWorkspace().ID(ctx)
		if err != nil {
			return err
		}
		ws := core.Ref[*core.Workspace](core.NewQuery(ec.Dagger()), workspaceID)
		// Flags bind in the combined path scope; address queries bind in their own scope.
		defs, err := artifactDimensions(ctx, ec.Dagger(), ws.Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(parsed, flags...)}))
		if err != nil {
			return err
		}
		if err := validateArtifactDimensionFlags(cmd, defs); err != nil {
			return err
		}
		if err := bindArtifactDimensions(flags, defs); err != nil {
			return err
		}
		selected, err := commandArtifacts(ctx, ec.Dagger(), ws, addresses, false, flags...)
		if err != nil {
			return err
		}
		selected = listArtifactTargets(selected, cmd, defs)
		selected = applyArtifactFilters(cmd, &dagaddress.Address{}, selected)
		return listArtifactSelection(ctx, ec.Dagger(), selected, cmd)
	})
}

func listArtifactTargets(all *core.Artifacts, cmd *cobra.Command, definitions artifact.Dimensions) *core.Artifacts {
	if typeName := cmd.Annotations[artifactListType]; typeName != "" {
		return all.FilterTypes([]string{typeName})
	}
	if collectionType := cmd.Annotations[artifactListCollection]; collectionType != "" {
		var dimensions []string
		for _, dimension := range definitions {
			if dimension.CollectionType == collectionType {
				dimensions = append(dimensions, dimension.Identifier)
			}
		}
		return all.FilterDimensions(dimensions)
	}
	return all
}

func artifactDimensions(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) (artifact.Dimensions, error) {
	id, err := artifacts.ID(ctx)
	if err != nil {
		return nil, err
	}
	var res struct {
		Node struct {
			DimensionDefinitions artifact.Dimensions
			Types                []struct{ Name string }
		}
	}
	err = dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Artifacts { dimensionDefinitions { kind identifier name qualifiedName collectionType itemType keyName keyDescription } types { name } } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &res})
	if err != nil {
		return nil, err
	}
	definitions := res.Node.DimensionDefinitions
	if !slices.ContainsFunc(definitions, func(d *artifact.Dimension) bool { return d.Identifier == artifact.NameDimension }) {
		definitions = append(definitions, &artifact.Dimension{Identifier: artifact.NameDimension, Kind: "NAME", Name: "name"})
	}
	for _, typ := range res.Node.Types {
		id := "type:" + typ.Name
		if !slices.ContainsFunc(definitions, func(d *artifact.Dimension) bool { return d.Identifier == id }) {
			definitions = append(definitions, &artifact.Dimension{
				Identifier: id, Kind: "TYPE", Name: cliName(typ.Name),
				QualifiedName: "artifact-" + cliName(typ.Name), ItemType: typ.Name,
			})
		}
	}
	return definitions, nil
}

func validateArtifactDimensionFlags(cmd *cobra.Command, defs artifact.Dimensions) error {
	var err error
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if err != nil || len(flag.Annotations[artifactDimensionFlag]) == 0 {
			return
		}
		if artifact.IsStaticDimension(flag.Annotations[artifactDimensionFlag][0]) {
			return // A static selector can match no artifacts in this path scope.
		}
		var id string
		id, err = defs.Resolve(flag.Annotations[artifactDimensionFlag][0])
		if err != nil {
			return
		}
		if !slices.ContainsFunc(defs, func(def *artifact.Dimension) bool { return def.Identifier == id }) {
			err = fmt.Errorf("unknown flag: --%s", flag.Name)
		}
	})
	return err
}

func bindArtifactDimensions(pairs []dagaddress.Pair, defs artifact.Dimensions) error {
	for i := range pairs {
		id, err := defs.Resolve(pairs[i].Dimension)
		if err != nil {
			return err
		}
		pairs[i].Dimension = id
	}
	return nil
}

func readArtifactTypes(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts) ([]commandListItem, error) {
	id, err := artifacts.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct {
			Types []struct {
				Name     string
				AsObject struct{ Description string }
			}
		}
	}
	err = dag.Do(ctx, &dagger.Request{
		Query: `query($id: ID!) { node(id: $id) { ... on Artifacts {
  types { name asObject { description } }
 } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &response})
	items := make([]commandListItem, 0, len(response.Node.Types))
	for _, typ := range response.Node.Types {
		items = append(items, commandListItem{Name: typ.Name, Comment: firstDescriptionLine(typ.AsObject.Description)})
	}
	return items, err
}

func artifactTypeNames(types []commandListItem) []string {
	names := make([]string, len(types))
	for i, typ := range types {
		names[i] = typ.Name
	}
	return names
}

// artifactURIs prints one address per artifact, in the form filterUri accepts.
func artifactURIs(ctx context.Context, dag *dagger.Client, artifacts *core.Artifacts, absolute bool) ([]string, error) {
	id, err := artifacts.ID(ctx)
	if err != nil {
		return nil, err
	}
	var res struct {
		Node struct{ Items []struct{ URI string } }
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query($id: ID!, $absolute: Boolean!) {
		node(id:$id) { ... on Artifacts { items { uri(absolute:$absolute) } } }
	}`, Variables: map[string]any{"id": id, "absolute": absolute}}, &dagger.Response{Data: &res})
	if err != nil {
		return nil, err
	}
	lines := make([]string, len(res.Node.Items))
	for i, item := range res.Node.Items {
		lines[i] = item.URI
	}
	return lines, nil
}

type listedArtifact struct {
	Matrix                     *dagaddress.Address `json:"-"`
	ResultType                 string              `json:"-"`
	ModuleFlag                 string              `json:"-"`
	OmitTypeKey                bool                `json:"-"`
	OmitCLITypeKey             bool                `json:"-"`
	CLIPath                    string              `json:"-"`
	Presence                   []string            `json:"presence,omitempty"`
	DisplayKeys                map[string]string   `json:"-"`
	PresenceNames              map[string]string   `json:"-"`
	CollectionItem             bool                `json:"-"`
	URI, GroupURI, Description string
	ModuleName                 string
	LoadError                  string
	Name                       string
	Coordinates                []struct{ Dimension, Key string }
	Path                       []string
	DimensionKeys              []struct{ Dimension, Key string }
	// Reason says why a check is listed, when it is listed for a change.
	Reason string `json:"-"`
}

// fullPath is the full path in the artifact's type key. URI is a projection,
// whose type key can be a short suffix; the dimension keys hold the full path.
func (item listedArtifact) fullPath() string {
	for _, key := range item.DimensionKeys {
		if strings.HasPrefix(key.Dimension, "type:") {
			return key.Key
		}
	}
	if len(item.Path) > 0 {
		return strings.Join(item.Path, "/")
	}
	if addr, err := dagaddress.Parse(item.URI); err == nil {
		return addr.ArtifactPath(addr.Types...)
	}
	return ""
}

type artifactListOptions struct {
	absolute     bool
	group        bool
	linksOnly    bool
	descriptions bool
	typeHeadings bool
	dimension    *artifact.Dimension
	project      bool
}

func artifactTypesByScheme(types []struct{ Name string }) map[string]string {
	names := make(map[string]string, len(types))
	for _, typ := range types {
		scheme := cliName(typ.Name)
		if _, exists := names[scheme]; exists {
			names[scheme] = ""
		} else {
			names[scheme] = typ.Name
		}
	}
	return names
}

// Read the same public Artifact fields for table, link, and command output.
func readListedArtifacts(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, opts artifactListOptions) ([]listedArtifact, error) {
	id, err := selection.ID(ctx)
	if err != nil {
		return nil, err
	}
	field := "items"
	vars := map[string]any{"id": id, "absolute": opts.absolute}
	args := "$id: ID!, $absolute: Boolean!"
	if opts.project {
		field = "dimensionItems(dimension: $dimension)"
		args += ", $dimension: String!"
		vars["dimension"] = opts.dimension.Identifier
	}
	typeFields := ""
	if opts.typeHeadings {
		typeFields = "types { name }"
	}
	var response struct {
		Node struct {
			Types []struct{ Name string }
			Items []listedArtifact
		}
	}
	read := func(typeFields, fields string) error {
		query := `query(` + args + `) { node(id: $id) { ... on Artifacts {
			` + typeFields + `
			items: ` + field + ` { uri(absolute: $absolute, typeAssertion: true) ` + fields + ` }
		} } }`
		return dag.Do(ctx, &dagger.Request{Query: query, Variables: vars}, &dagger.Response{Data: &response})
	}
	fields := ""
	if opts.descriptions {
		fields = "description"
	}
	if err := read(typeFields, fields); err != nil {
		return nil, err
	}
	items := response.Node.Items
	if len(items) == 0 {
		return nil, nil
	}
	isMatrix := func(item listedArtifact) bool { return strings.Contains(item.URI, "#") }
	if slices.ContainsFunc(items, isMatrix) {
		// A module load failure has no matrix. Keep its diagnostic alongside the other rows.
		if !opts.linksOnly && slices.ContainsFunc(items, func(item listedArtifact) bool { return !isMatrix(item) }) {
			if err := read(typeFields, "moduleName loadError description"); err != nil {
				return nil, err
			}
			items = response.Node.Items
		}
		return resolveMatrixListItems(ctx, dag, selection, items, response.Node.Types, opts.absolute)
	}
	if opts.linksOnly && !opts.group {
		return items, nil
	}
	// Older engines return path-based links. Read their display metadata.
	fields = ""
	if opts.group {
		fields = "groupURI: uri(absolute: $absolute, typeAssertion: true, dimensionKeys: false)"
	}
	if !opts.linksOnly {
		fields += ` description moduleName path loadError
			coordinates: dimensionKeys(all: true) { dimension key }`
		if opts.dimension == nil {
			typeFields = "types { name }"
		}
	}
	response.Node.Items = nil
	err = read(typeFields, fields)
	if artifactSchemaError(err, `Unknown argument "all" on field "Artifact.dimensionKeys"`) {
		err = read(typeFields, strings.Replace(fields, "dimensionKeys(all: true)", "dimensionKeys", 1))
	}
	if err != nil {
		return nil, err
	}
	if opts.linksOnly {
		return response.Node.Items, nil
	}
	names := artifactTypesByScheme(response.Node.Types)
	for i := range response.Node.Items {
		item := &response.Node.Items[i]
		item.CollectionItem = opts.dimension != nil
		if slices.ContainsFunc(item.Coordinates, func(k struct{ Dimension, Key string }) bool { return strings.HasPrefix(k.Dimension, "type:") }) {
			item.DimensionKeys, item.Coordinates = item.Coordinates, nil
			continue
		}
		for _, coordinate := range item.Coordinates {
			if coordinate.Dimension == artifact.NameDimension {
				item.Name = coordinate.Key
			} else {
				item.DimensionKeys = append(item.DimensionKeys, coordinate)
			}
		}
		if opts.dimension != nil {
			item.DimensionKeys = append(item.DimensionKeys, struct{ Dimension, Key string }{"type:" + opts.dimension.ItemType, strings.Join(item.Path, "/")})
			continue
		}
		address, err := dagaddress.Parse(item.URI)
		if err != nil {
			return nil, err
		}
		if len(address.Types) == 1 {
			if typ := names[address.Types[0]]; typ != "" {
				item.DimensionKeys = append(item.DimensionKeys, struct{ Dimension, Key string }{"type:" + typ, strings.Join(item.Path, "/")})
			}
		}
	}
	return response.Node.Items, nil
}

func artifactSchemaError(err error, prefix string) bool {
	var httpErr *graphql.HTTPError
	if !errors.As(err, &httpErr) || len(httpErr.Response.Errors) != 1 {
		return false
	}
	gqlErr := httpErr.Response.Errors[0]
	return gqlErr != nil && len(gqlErr.Path) == 0 &&
		gqlErr.Extensions["code"] == "GRAPHQL_VALIDATION_FAILED" &&
		strings.HasPrefix(gqlErr.Message, prefix)
}

func resolveMatrixListItems(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, items []listedArtifact, types []struct{ Name string }, absolute bool) ([]listedArtifact, error) {
	names := artifactTypesByScheme(types)
	for i := range items {
		item := &items[i]
		addr, err := dagaddress.Parse(item.URI)
		if err != nil {
			return nil, err
		}
		if len(addr.Types) == 1 {
			item.ResultType = names[addr.Types[0]]
			if item.ResultType == "" {
				item.ResultType = addr.Types[0]
			}
		}
		if addr.Matrix == "" {
			item.CLIPath = item.URI
			continue
		}
		addr.Types = nil
		item.Matrix = addr
		item.URI = addr.String()
	}
	for _, typ := range types {
		scheme := cliName(typ.Name)
		if names[scheme] != "" {
			continue
		}
		// HTTPClient and HttpClient, for example, share a URI scheme.
		typed := selection.FilterTypes([]string{typ.Name})
		rows, err := readListedArtifacts(ctx, dag, typed, artifactListOptions{absolute: absolute, linksOnly: true})
		if err != nil {
			return nil, err
		}
		exact := make(map[string]bool, len(rows))
		for _, row := range rows {
			if row.Matrix != nil {
				exact[row.URI] = true
			}
		}
		for i := range items {
			if items[i].ResultType == scheme && exact[items[i].URI] {
				items[i].ResultType = typ.Name
			}
		}
	}
	return items, nil
}

func registerArtifactFilters(ctx context.Context, dag *dagger.Client, cmd *cobra.Command, dimensions, selected artifact.Dimensions, all *core.Artifacts) error {
	dimensions = artifactSelectorDimensions(dimensions)
	selected = slices.Clone(selected)
	types := commandArtifactTypes(cmd)
	if cmd.Name() == "list" {
		selected = artifactSelectorDimensions(selected)
	}
	if typ := cmd.Annotations[artifactListType]; typ != "" {
		types = append(types, typ)
	}
	for _, d := range dimensions {
		if (d.Identifier == artifact.NameDimension || slices.Contains(types, d.ItemType)) && !slices.ContainsFunc(selected, func(s *artifact.Dimension) bool { return s.Identifier == d.Identifier }) {
			selected = append(selected, d)
		}
	}
	if !slices.ContainsFunc(selected, func(d *artifact.Dimension) bool { return d.Kind == "MODULE" }) {
		selected = append(selected, &artifact.Dimension{Identifier: artifact.ModuleDimension, Kind: "MODULE", Name: "module"})
	}
	registerArtifactDimensionHelp(cmd, dimensions, selected)
	targetTypes := []string{}
	for _, dim := range selected {
		if dim.Kind == "TYPE" {
			targetTypes = append(targetTypes, dim.ItemType)
		}
	}
	id, err := all.ID(ctx)
	if err != nil {
		return err
	}
	collections := []string{}
	for _, d := range dimensions {
		if d.Kind == "COLLECTION" {
			collections = append(collections, d.Identifier)
		}
	}
	type scope struct {
		Modules []struct{ Name string }
		Static  struct {
			Items []struct{ ModuleName, LoadError string }
		}
	}
	var response struct {
		Node struct {
			scope
			FilterTypes scope
		}
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query($id: ID!, $types: [String!]!, $collections: [String!]!) {
  node(id: $id) { ... on Artifacts { ...moduleFlags filterTypes(types: $types) { ...moduleFlags } } }
}
fragment moduleFlags on Artifacts {
  modules { name }
  static: filterDimensions(dimensions: $collections, exclude: true) { items { moduleName loadError } }
}`, Variables: map[string]any{"id": id, "types": targetTypes, "collections": collections}}, &dagger.Response{Data: &response})
	if err != nil {
		return err
	}
	names := func(s scope, failures bool) []string {
		var names []string
		for _, module := range s.Modules {
			names = append(names, module.Name)
		}
		// Static artifacts can name a provider without a loaded Module.
		for _, item := range s.Static.Items {
			if item.ModuleName != "" && (item.LoadError == "" || failures) {
				names = append(names, item.ModuleName)
			}
		}
		slices.Sort(names)
		return slices.Compact(names)
	}
	registerArtifactModuleFlags(cmd, dimensions, names(response.Node.scope, true), names(response.Node.FilterTypes, slices.Contains(targetTypes, "Check")))
	return nil
}
