package daggercmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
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
const artifactListMatrix = "dagger.io/list-matrix"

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
	for _, dimension := range selected {
		allocated := names[dimension.Identifier]
		if dimension.Kind == "MODULE" {
			continue
		}
		// Preserve legacy flags for scripts.
		if dimension.Kind == "NAME" || dimension.Kind == "TYPE" {
			if cmd.Flag(allocated.Key) == nil {
				cmd.Flags().StringArray(allocated.Key, nil, "")
				cmd.Flags().Lookup(allocated.Key).Hidden = true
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
			usage := fmt.Sprintf("Select %s by `%s`. Run '%s' to list keys.", artifactItemLabel(dimension.ItemType), key, values)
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
		addr, err := parseArtifactSelector(address)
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
		if isMatrixPattern(addr) {
			return nil
		}
		// A matrix is included whole, so that the engine loads only the modules
		// that can supply it; the row selectors stay with the filter that
		// follows. A single matrix that a module selector scopes keeps that
		// selector's narrowing below, except a matrix of the workspace's SDKs:
		// its module key names an SDK provider, which can be a built-in one that
		// is no module (the engine loads every module for a path that names it),
		// and the matrix needs no module.
		if addr.Matrix != "" && (len(addresses) > 1 || !selectsModule(addr, keys) || artifact.IsWorkspaceSDKMatrix(addr.Matrix)) {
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

// selectsModule reports whether the address or the flags select a module by
// the module dimension.
func selectsModule(addr *dagaddress.Address, keys []dagaddress.Pair) bool {
	return slices.ContainsFunc(slices.Concat(addr.Query, keys), func(pair dagaddress.Pair) bool {
		return pair.Dimension == artifact.ModuleDimension
	})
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

func artifactTypeCompletions(ctx context.Context, dag *dagger.Client) cobra.CompletionFunc {
	return func(_ *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		addresses, err := parseArtifactAddresses(args)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		all := core.NewQuery(dag).CurrentWorkspace().Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(addresses)})
		types, err := readArtifactTypes(ctx, dag, all)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		var names []string
		for _, typ := range types {
			if strings.HasPrefix(typ.Name, prefix) {
				names = append(names, typ.Name)
			}
			if name := cliName(typ.Name); name != typ.Name && strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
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
		selected, err := commandArtifactsAt(ctx, ec.Dagger(), ws, cmd, addresses, nil, false, flags...)
		if err != nil {
			return err
		}
		selected = listArtifactTargets(selected, cmd)
		selected = applyArtifactFilters(cmd, &dagaddress.Address{}, selected)
		return listArtifactSelection(ctx, ec.Dagger(), selected, cmd)
	})
}

func listArtifactTargets(all *core.Artifacts, cmd *cobra.Command) *core.Artifacts {
	if typeName := cmd.Annotations[artifactListType]; typeName != "" {
		return all.FilterTypes([]string{typeName})
	}
	if matrix := cmd.Annotations[artifactListMatrix]; matrix != "" {
		return all.FilterURI(matrix)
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

// addressDimensionFields are the fields of a selection that name the
// dimensions in its items' addresses: see addressCoordinates.
const addressDimensionFields = "dimensionDefinitions { kind identifier name qualifiedName collectionType itemType }"

// addressCoordinates reads an artifact's dimension keys from its address. A
// matrix address has the keys Artifact.dimensionKeys gives, in the same order,
// each under a name of its dimension. defs are the dimensionDefinitions of a
// selection that has the artifact. An address without a matrix has no dimension
// keys: its query is the artifact's type and path.
func addressCoordinates(defs artifact.Dimensions, addr *dagaddress.Address) ([]coordinate, error) {
	coordinates := []coordinate{}
	if addr.Matrix == "" {
		return coordinates, nil
	}
	for _, pair := range addr.Query {
		if pair.Absent {
			continue
		}
		id := artifact.ModuleDimension
		if pair.Dimension != artifact.ModuleDimension {
			var err error
			if id, err = defs.Resolve(pair.Dimension); err != nil {
				return nil, err
			}
			// Resolve gives back a name that it does not know.
			if !slices.ContainsFunc(defs, func(d *artifact.Dimension) bool { return d.Identifier == id }) {
				return nil, fmt.Errorf("%s: unknown dimension %q", addr, pair.Dimension)
			}
		}
		coordinates = append(coordinates, coordinate{Dimension: id, Key: pair.Key})
	}
	return coordinates, nil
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
	TypeName                   string
	ModuleFlag                 string            `json:"-"`
	OmitTypeKey                bool              `json:"-"`
	OmitCLITypeKey             bool              `json:"-"`
	CLIPath                    string            `json:"-"`
	Presence                   []string          `json:"presence,omitempty"`
	DisplayKeys                map[string]string `json:"-"`
	PresenceNames              map[string]string `json:"-"`
	CollectionItem             bool              `json:"-"`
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
	descriptions  bool
	absolute      bool
	linksOnly     bool
	checkIdentity bool
}

func readListedArtifacts(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, opts artifactListOptions) ([]listedArtifact, error) {
	id, err := selection.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct {
			DimensionDefinitions artifact.Dimensions
			Items                []listedArtifact
		}
	}
	dimensionFields := ""
	if opts.checkIdentity {
		dimensionFields = addressDimensionFields
	}
	read := func(fields string) error {
		query := `query($id: ID!, $absolute: Boolean!) { node(id: $id) { ... on Artifacts {
			` + dimensionFields + `
			items { uri(absolute: $absolute) typeName ` + fields + ` }
		} } }`
		return dag.Do(ctx, &dagger.Request{Query: query, Variables: map[string]any{"id": id, "absolute": opts.absolute}}, &dagger.Response{Data: &response})
	}
	fields := ""
	if opts.checkIdentity {
		fields = "moduleName path loadError description"
	} else if opts.descriptions {
		fields = "description"
	}
	if err := read(fields); err != nil {
		return nil, err
	}
	if !opts.checkIdentity && !opts.linksOnly && slices.ContainsFunc(response.Node.Items, func(item listedArtifact) bool { return !strings.Contains(item.URI, "#") }) {
		if err := read("moduleName loadError description"); err != nil {
			return nil, err
		}
	}
	for i := range response.Node.Items {
		item := &response.Node.Items[i]
		addr, err := setListedAddress(item)
		if err != nil {
			return nil, err
		}
		if opts.checkIdentity {
			if item.Coordinates, err = addressCoordinates(response.Node.DimensionDefinitions, addr); err != nil {
				return nil, err
			}
		}
	}
	return response.Node.Items, nil
}

// checkIdentityFields is what a listing reads of a check, besides its address
// and type, that tells it apart across two workspaces.
const checkIdentityFields = "moduleName path loadError description coordinates: dimensionKeys { dimension key }"

// setListedAddress sets what a row's address says of it, and gives the address.
func setListedAddress(item *listedArtifact) (*dagaddress.Address, error) {
	addr, err := dagaddress.Parse(item.URI)
	if err != nil {
		return nil, err
	}
	if addr.Matrix == "" {
		item.CLIPath = item.URI
	} else {
		item.Matrix = addr
	}
	return addr, nil
}

// executionItem is the row as planning and running read an artifact.
func (item listedArtifact) executionItem() artifactExecutionItem {
	return artifactExecutionItem{
		URI:         item.URI,
		TypeName:    item.TypeName,
		ModuleName:  item.ModuleName,
		Path:        item.Path,
		LoadError:   item.LoadError,
		Coordinates: item.Coordinates,
	}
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
	if len(types) == 0 {
		types = []string{}
		for _, dim := range selected {
			if dim.Kind == "TYPE" {
				types = append(types, dim.ItemType)
			}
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
			Items []struct{ ModuleName string }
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
  static: filterDimensions(dimensions: $collections, exclude: true) { items { moduleName } }
}`, Variables: map[string]any{"id": id, "types": types, "collections": collections}}, &dagger.Response{Data: &response})
	if err != nil {
		return err
	}
	names := func(s scope) []string {
		var names []string
		for _, module := range s.Modules {
			names = append(names, module.Name)
		}
		// Static artifacts can name a provider without a loaded Module.
		for _, item := range s.Static.Items {
			if item.ModuleName != "" {
				names = append(names, item.ModuleName)
			}
		}
		slices.Sort(names)
		return slices.Compact(names)
	}
	registerArtifactModuleFlags(cmd, dimensions, names(response.Node.scope), names(response.Node.FilterTypes))
	return nil
}
