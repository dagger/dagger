package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

// ArtifactDimensionKey selects an item from a named dimension.
type ArtifactDimensionKey struct {
	Dimension string `field:"true" doc:"The dimension identifier, fixed across the workspace schema."`
	Key       string `field:"true" doc:"The dimension item's key."`
}

func (*ArtifactDimensionKey) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactDimensionKey", NonNull: true}
}

// ArtifactPath describes a schema path without constructing its collections.
type ArtifactPath struct {
	ModuleName  string   `field:"true" doc:"The installed module name."`
	URI         string   `field:"true" doc:"The DAG address of this path, without dimension keys."`
	Description string   `field:"true" doc:"The description of the field at this path."`
	LoadError   string   `field:"true" doc:"A module load failure for this path, or an empty string."`
	Dimensions  []string `field:"true" doc:"The dimension identifiers required by this path."`
}

func (*ArtifactPath) Type() *ast.Type {
	return &ast.Type{NamedType: "ArtifactPath", NonNull: true}
}

func (*ArtifactPath) TypeDescription() string {
	return "A schema path and its dimensions. The path can exist even when its collections have no runtime items."
}

// Artifact holds a complete address and its deferred object value. The module
// tree and workspace are retained so evaluation does not depend on the caller.
//
// A workspace artifact has a Workspace and a tree rooted at a fresh
// construction of its module. A bound artifact (see BoundArtifacts) has no
// Workspace: its tree is rooted at a live object value (ModTreeNode.RootValue),
// e.g. an LLM's bound tool object. It evaluates in its ContextWorkspace, if
// any, else in the caller's context.
type Artifact struct {
	View           *ArtifactView
	ModuleName     string `field:"true" doc:"The installed module name."`
	DimensionNames map[string]string
	Path           []string `field:"true" doc:"Ordered, literal fields to follow. Workspace main targets use their shorthand."`
	DimensionKeys  []*ArtifactDimensionKey

	dimensionDisplay *artifactDimensionDisplay

	dimensionDisplaySource dagql.ObjectResult[*Artifacts]
	TypeName               string
	// TypeKeyName is the shortest type key that names this path among the
	// paths with its collection dimensions (see artifact.ShortTypeKey), or
	// empty for the full path. Addresses with item keys print it.
	TypeKeyName  string
	links        *artifact.Links
	addressPlans *artifactAddressPlans
	Directives   []string `field:"true" doc:"The directives carried by this artifact."`
	LoadFailure  *ModuleLoadFailure
	Node         *ModTreeNode
	// Workspace is the workspace that supplied the artifact: its address is
	// relative to it, and it names the artifact's identity. Unset for a
	// bound artifact.
	Workspace dagql.ObjectResult[*Workspace]
	// ContextWorkspace is the workspace a bound artifact evaluates in — for an
	// LLM's scope, the conversation's workspace — so a required Workspace
	// argument along its path is the same whoever evaluates it, a module
	// function included. It is not part of the address or identity; a
	// workspace artifact evaluates in its own Workspace instead.
	ContextWorkspace dagql.ObjectResult[*Workspace]
}

// Clone gives each API result its own writable dependency wrappers. Attachment
// rewrites those wrappers, including the module tree's parent chain.
func (a *Artifact) Clone() *Artifact {
	copy := *a
	if a.dimensionDisplay != nil {
		copy.dimensionDisplay = &artifactDimensionDisplay{Dimensions: slices.Clone(a.dimensionDisplay.Dimensions)}
	}
	parent := &copy.Node
	for node := a.Node; node != nil; node = node.Parent {
		cloned := *node
		*parent = &cloned
		parent = &cloned.Parent
	}
	return &copy
}

func (*Artifact) Type() *ast.Type { return &ast.Type{NamedType: "Artifact", NonNull: true} }
func (*Artifact) TypeDescription() string {
	return "One workspace value with a complete path and all required dimension keys. Reading metadata does not evaluate the value. Different addresses remain distinct even if they return the same object."
}

// ArtifactURIOpts selects the parts of an artifact's DAG address.
type ArtifactURIOpts struct {
	Absolute      bool
	DimensionKeys bool
	TypeAssertion bool

	Matrix    bool
	Canonical bool
	// Full prints the full path in the type key instead of its shortest
	// unambiguous name in the loaded workspace (see TypeKeyName). A schema
	// change can alter the short name, so persisted selectors use the full path.
	Full bool
}

// IsCollectionItem reports whether the artifact runs under a collection member.
// Inspect the receiver path, not address keys: a legacy whole-collection check
// can retain selected keys without executing as an individual item.
func (a *Artifact) IsCollectionItem() bool {
	for node := a.Node; node != nil; node = node.Parent {
		if node.CollectionDimension != nil && node.CollectionKey != nil {
			return true
		}
	}
	return false
}

// URI returns the artifact's DAG address in the requested schema view.
func (a *Artifact) URI(opts ArtifactURIOpts) (string, error) {
	addr := &dagaddress.Address{HasScheme: true}
	if opts.Matrix {
		addr.Matrix = a.MatrixName()
	}
	if addr.Matrix == "" {
		a.setLegacyURISelector(addr, opts)
	} else if opts.DimensionKeys {
		for _, key := range a.MatrixDimensionKeys() {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: a.dimensionName(key.Dimension), Key: key.Key, HasKey: true})
		}
		for _, d := range a.Node.MatrixShape.Absent {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: a.dimensionName(d), Absent: true})
		}
	}
	if opts.TypeAssertion {
		addr.Types = []string{ArtifactTypeName(a.TypeName)}
	}
	if opts.Absolute {
		if a.Workspace.Self() == nil {
			return "", fmt.Errorf("%s has no absolute address: it is not a workspace artifact", addr.String())
		}
		workspace, commit, err := a.Workspace.Self().GitAddress()
		if err != nil {
			return "", err
		}
		addr.Absolute = true
		addr.Workspace = workspace
		addr.Version = commit
	}
	return addr.String(), nil
}

func (a *Artifact) setLegacyURISelector(addr *dagaddress.Address, opts ArtifactURIOpts) {
	var keys []dagaddress.Pair
	var dimensions []string
	if opts.DimensionKeys {
		keys, dimensions = a.uriDimensionKeys(opts.Canonical)
	}
	path := strings.Join(a.Path, "/")
	shortCanonical := opts.Canonical && !opts.Full
	plan := a.addressPlan(opts.TypeAssertion)
	usePlan := shortCanonical && opts.DimensionKeys && plan != nil
	switch {
	case usePlan:
		for _, selector := range plan.Selectors {
			selector.Dimension = a.dimensionName(selector.Dimension)
			addr.Query = append(addr.Query, selector)
		}
		keys = nil
	case shortCanonical:
		addr.Path = path
		var link *artifact.Link
		if a.links != nil {
			link = a.links.Untyped
			if opts.TypeAssertion {
				link = a.links.Typed
			}
		}
		if !opts.TypeAssertion && a.TypeName != "" && (link == nil || link.TypeKey != "") {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: "type:" + a.TypeName, Key: "/" + path, HasKey: true})
		}
		if link != nil && link.ExactDimensions {
			for i := range keys {
				keys[i].Dimension = dimensions[i]
			}
		}
	case a.TypeName == "":
		addr.Path = path
	default:
		key := a.uriTypeKey(path, dimensions, opts)
		addr.Query = append(addr.Query, dagaddress.Pair{Dimension: a.dimensionName("type:" + a.TypeName), Key: key, HasKey: true})
	}
	if (opts.Canonical || opts.TypeAssertion) && !usePlan && a.links != nil {
		a.addCanonicalURIQualifiers(addr, opts)
	}
	addr.Query = append(addr.Query, keys...)
}

func (a *Artifact) uriTypeKey(path string, dimensions []string, opts ArtifactURIOpts) string {
	if !opts.Canonical && opts.TypeAssertion && a.links != nil && (a.links.Typed == nil || strings.HasPrefix(a.links.Typed.TypeKey, "/")) {
		return "/" + path
	}
	if !opts.Full && a.TypeKeyName != "" && len(dimensions) > 0 && slices.Equal(dimensions, a.projectedDimensions()) {
		return a.TypeKeyName
	}
	return path
}

func (a *Artifact) uriDimensionKeys(canonical bool) ([]dagaddress.Pair, []string) {
	var keys []dagaddress.Pair
	var dimensions []string
	coordinates := a.DimensionKeys
	if canonical {
		coordinates = a.CanonicalDimensionKeys()
	}
	for _, key := range coordinates {
		if artifact.IsStaticDimension(key.Dimension) {
			continue
		}
		keys = append(keys, dagaddress.Pair{Dimension: a.dimensionName(key.Dimension), Key: key.Key, HasKey: true})
		if !slices.Contains(dimensions, key.Dimension) {
			dimensions = append(dimensions, key.Dimension)
		}
	}
	return keys, dimensions
}

func (a *Artifact) addCanonicalURIQualifiers(addr *dagaddress.Address, opts ArtifactURIOpts) {
	absent, presence, module := a.links.UntypedAbsent, a.links.UntypedPresence, a.links.UntypedModule
	if opts.TypeAssertion {
		absent, presence, module = a.links.TypedAbsent, a.links.TypedPresence, a.links.TypedModule
	}
	if module {
		addr.Query = append(addr.Query, dagaddress.Pair{Dimension: artifact.ModuleDimension, Key: a.ModuleName, HasKey: a.ModuleName != "", Absent: a.ModuleName == ""})
	}
	if !opts.DimensionKeys {
		// A literal collection path selects the collection. Its dimension
		// selects the items under that path.
		if node := a.Node; node != nil && node.CollectionKey != nil && node.CollectionDimension != nil {
			id := node.CollectionDimension.CollectionType
			if id != "" && !slices.Contains(presence, id) {
				addr.Query = append(addr.Query, dagaddress.Pair{Dimension: id})
			}
		}
		for _, id := range presence {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: id})
		}
	}
	for _, id := range absent {
		addr.Query = append(addr.Query, dagaddress.Pair{Dimension: id, Absent: true})
	}
}

// projectedDimensions are the collection dimensions a projected address keys.
func (a *Artifact) projectedDimensions() []string {
	var dimensions []string
	for _, dim := range a.DimensionDefinitions() {
		if !artifact.IsStaticDimension(dim.Identifier) && !slices.Contains(dimensions, dim.Identifier) {
			dimensions = append(dimensions, dim.Identifier)
		}
	}
	return dimensions
}

func (a *Artifact) StaleGenerator() *Artifact {
	node := a.Node.ArtifactArgumentNode()
	if node == a.Node || len(a.Path) == 0 {
		return nil
	}
	parent := *a
	parent.Node = node
	parent.Path = a.Path[:len(a.Path)-1]
	parent.TypeName, parent.Directives = "Generator", node.Directives
	parent.TypeKeyName, parent.addressPlans, parent.links = "", nil, nil
	if a.links != nil {
		parent.links = a.links.Generator
	}
	parent.setStaticDimensions()
	return &parent
}

// Description is the description of the field that supplies the artifact. A
// load failure describes the module that could not be loaded; a generator's
// stale check is described from its generator.
func (a *Artifact) Description() string {
	if a.LoadFailure != nil {
		if a.Workspace.Self() == nil {
			return "this bound tool object could not be loaded"
		}
		return "this workspace module could not be loaded"
	}
	if a.Node == nil {
		return ""
	}
	generator := a.Node.Parent
	if a.Node.Name == "stale" && generator != nil && slices.Contains(generator.Directives, "generate") {
		if obj := generator.ObjectType(); obj != nil && obj.Name == "Generator" && obj.SourceModuleName == "" {
			description, _, _ := strings.Cut(generator.Description, "\n")
			description = strings.TrimRight(strings.TrimSpace(description), ".:;!?")
			if description == "" {
				return "staleness check"
			}
			first, size := utf8.DecodeRuneInString(description)
			return "staleness check: " + string(unicode.ToLower(first)) + description[size:]
		}
	}
	return a.Node.Description
}

// PathDefinitions lists the entries' schema paths, one per address (without
// dimension keys), sorted by address. It reads no runtime values: apply
// SchemaSelection first so the selection's filters are bound.
func (a *Artifacts) PathDefinitions(opts ArtifactURIOpts) ([]*ArtifactPath, error) {
	opts.DimensionKeys = false
	paths := map[string]*ArtifactPath{}
	for _, entry := range a.Entries {
		uri, err := entry.URI(opts)
		if err != nil {
			return nil, err
		}
		path := paths[uri]
		if path == nil {
			path = &ArtifactPath{ModuleName: entry.ModuleName, URI: uri, Description: entry.Description(), Dimensions: []string{}}
			paths[uri] = path
		}
		if entry.LoadFailure != nil {
			path.LoadError = entry.LoadFailure.Message
		}
		for _, dimension := range entry.DimensionDefinitions() {
			identifier := dimension.Identifier
			moduleAxis := identifier == artifact.ModuleDimension && entry.Node != nil && entry.Node.MatrixShape.Module
			if opts.Matrix && dimension.Kind != "COLLECTION" && !moduleAxis {
				continue
			}
			if opts.Canonical {
				switch dimension.Kind {
				case "COLLECTION":
					identifier = dimension.CollectionType
				case "TYPE":
					identifier = artifact.NameDimension
				}
			}
			if !slices.Contains(path.Dimensions, identifier) {
				path.Dimensions = append(path.Dimensions, identifier)
			}
		}
	}
	result := make([]*ArtifactPath, 0, len(paths))
	for _, path := range paths {
		result = append(result, path)
	}
	slices.SortFunc(result, func(a, b *ArtifactPath) int { return strings.Compare(a.URI, b.URI) })
	return result, nil
}

// artifactReferenceChainKey carries the chain of artifact references being
// resolved in a context, to detect reference cycles.
type artifactReferenceChainKey struct{}

// WithArtifactReference records that the reference ref (a canonical address)
// is being resolved in ctx. It fails if ref is already being resolved further
// up the chain: evaluating it would construct itself, e.g. through a module
// whose constructor defaults to an address of its own artifact.
func WithArtifactReference(ctx context.Context, ref string) (context.Context, error) {
	chain, _ := ctx.Value(artifactReferenceChainKey{}).([]string)
	if slices.Contains(chain, ref) {
		return nil, fmt.Errorf("module reference cycle detected: %s -> %s", strings.Join(chain, " -> "), ref)
	}
	return context.WithValue(ctx, artifactReferenceChainKey{}, append(slices.Clip(chain), ref)), nil
}

// ArtifactTypeName is the CLI-case form of a GraphQL type name, as used in a
// DAG address scheme: Container gives "container", ProviderDocs gives
// "provider-docs". Artifacts and DAG addresses only exist for clients at
// engine version v1.0.0 and up, so it always uses the latest naming rules;
// a type name doesn't say which module, and so which rules, it came from.
func ArtifactTypeName(typeName string) string {
	return LatestNamer.CLIName(typeName)
}

// GitAddress is the workspace's Git address as a Go import path, and the commit
// it is pinned to. Only workspaces loaded from a Git ref have one.
func (ws *Workspace) GitAddress() (address, commit string, err error) {
	if ws == nil {
		return "", "", fmt.Errorf("workspace has no Git address")
	}
	ref, ok := ws.SourceGitRef()
	if !ok || ref.Self() == nil {
		return "", "", fmt.Errorf("workspace %s has no Git address", ws.Address)
	}
	// The address is <cloneRef>[/<subdir>]@<version>; the version is what the
	// user requested, and the ref carries the commit it resolved to.
	urls, err := gitutil.ParseCloneURL(ws.Address)
	if err != nil {
		return "", "", fmt.Errorf("parse workspace Git address: %w", err)
	}
	location := urls[0]
	address = workspace.NormalizeGitRemote(location.Remote())
	if address == "" {
		return "", "", fmt.Errorf("workspace %s has no Git address", ws.Address)
	}
	if gitRef := ref.Self().Ref; gitRef != nil && gitutil.IsCommitSHA(gitRef.SHA) {
		commit = gitRef.SHA
	} else if location.Fragment != nil && gitutil.IsCommitSHA(location.Fragment.Ref) {
		commit = location.Fragment.Ref
	} else {
		return "", "", fmt.Errorf("workspace %s is not pinned to a commit", ws.Address)
	}
	return address, commit, nil
}

type ArtifactDimensionFilter struct {
	Dimension  string
	Keys       []string
	Absent     bool
	MatrixKeys bool `json:",omitempty"`
}

// ArtifactSelector records the filters applied to a selection, so the
// selection can be printed as one DAG address. Nil slices are unfiltered.
type ArtifactSelector struct {
	Matrix          string   `json:",omitempty"`
	IncludeMatrices []string `json:",omitempty"`
	// Paths lists path patterns; an artifact matches any of them. An empty
	// non-nil list matches nothing.
	Paths []string
	// Types lists GraphQL type names; an artifact matches any of them. An
	// empty non-nil list matches nothing.
	Types []string
	// Dimensions are combined with AND.
	Dimensions []ArtifactDimensionFilter
	// Each group requires any one dimension; separate groups use AND.
	DimensionAlternatives [][]string
	// Explicit collection endpoints select the collection unless its own
	// dimension is requested. Keep this distinct from normalized path patterns.
	CollectionPaths []string
	// Apply keyed exclusions after collection expansion.
	ExcludedURIs []string
}

// Artifacts selects workspace fields and the collection view used to evaluate them.
type Artifacts struct {
	Entries         []*Artifact
	CollectionRoots []*Artifact
	Selector        ArtifactSelector
	// AllDimensions lists the dimensions of every loaded module. Names resolve
	// against it, so a filter cannot change what a name means. It omits
	// modules that are not loaded, but names start with their module, so
	// those modules cannot change a name either.
	AllDimensions artifact.Dimensions
	// AllPaths lists the schema paths of every loaded module. Short type keys
	// resolve and print against it, as names do against AllDimensions.
	AllPaths artifact.Paths

	CompleteSchema bool
	// exact makes load failures match filters only by their own path and
	// keys, not by what their module could have held (see
	// Artifact.mayContainPath). Exclusions and resolution use it internally.
	exact bool
}

var _ dagql.PersistedObject = (*Artifact)(nil)
var _ dagql.PersistedObjectDecoder = (*Artifact)(nil)
var _ dagql.HasDependencyResults = (*Artifact)(nil)
var _ dagql.PersistedObject = (*Artifacts)(nil)
var _ dagql.PersistedObjectDecoder = (*Artifacts)(nil)
var _ dagql.HasDependencyResults = (*Artifacts)(nil)

func (*Artifacts) Type() *ast.Type { return &ast.Type{NamedType: "Artifacts", NonNull: true} }
func (*Artifacts) TypeDescription() string {
	return "A selection of workspace artifacts and their immutable collection view. Collection key filters replace collection references with subsets. Static filters change only membership. Listed types, dimensions, and keys use OR; chained filters use AND. Empty alternatives match nothing; unknown names match nothing but module load failures. Filters never change addresses or dimension identifiers. Module keys match a module's configured or kebab-case name. A module that failed to load has no schema, so its load failure stands in for whatever it would hold: a filter keeps it when the module could hold something the filter selects, and an exclusion drops it only by its own address, such as <module>/** or ?module=<module>."
}

func (a *Artifacts) filter(matches func(*Artifact) bool) *Artifacts {
	selected := &Artifacts{Entries: make([]*Artifact, 0, len(a.Entries)), Selector: a.Selector.clone(), AllDimensions: a.AllDimensions, AllPaths: a.AllPaths, CompleteSchema: a.CompleteSchema, exact: a.exact}
	if selected.AllDimensions == nil {
		selected.AllDimensions = a.DimensionDefinitions()
	}
	for _, root := range a.CollectionRoots {
		selected.CollectionRoots = append(selected.CollectionRoots, root.Clone())
	}
	for _, artifact := range a.Entries {
		if matches(artifact) {
			selected.Entries = append(selected.Entries, artifact.Clone())
		}
	}
	return selected
}

func (sel ArtifactSelector) clone() ArtifactSelector {
	cloned := ArtifactSelector{
		Matrix:          sel.Matrix,
		IncludeMatrices: slices.Clone(sel.IncludeMatrices),
		Paths:           slices.Clone(sel.Paths),
		Types:           slices.Clone(sel.Types),
		CollectionPaths: slices.Clone(sel.CollectionPaths),
		ExcludedURIs:    slices.Clone(sel.ExcludedURIs),
	}
	for _, dim := range sel.Dimensions {
		cloned.Dimensions = append(cloned.Dimensions, ArtifactDimensionFilter{Dimension: dim.Dimension, Keys: slices.Clone(dim.Keys), Absent: dim.Absent, MatrixKeys: dim.MatrixKeys})
	}
	for _, group := range sel.DimensionAlternatives {
		cloned.DimensionAlternatives = append(cloned.DimensionAlternatives, slices.Clone(group))
	}
	return cloned
}

// exactPaths lists the entries' own paths, as patterns that match only them.
// It is the normal form of chained path filters, whose intersection has no
// general pattern form.
func (a *Artifacts) exactPaths() []string {
	paths := make([]string, 0, len(a.Entries))
	for _, artifact := range a.Entries {
		paths = append(paths, strings.Join(artifact.Path, "/"))
	}
	// Preserve an empty, non-nil list: nil means no path filter.
	slices.Sort(paths)
	return slices.Compact(paths)
}

func (a *Artifacts) FilterDirectives(directives []string, exclude bool) *Artifacts {
	selected := a.filter(func(artifact *Artifact) bool {
		return slices.ContainsFunc(artifact.Directives, func(dir string) bool { return slices.Contains(directives, dir) }) != exclude
	})
	selected.Selector.Paths = selected.exactPaths()
	return selected
}

// FilterTypes keeps artifacts of any listed type. A module that failed to
// load has no schema, so its load failure can hide artifacts of any type. The
// failure stays in the selection, unless the filter can match nothing, so
// consumers report the error instead of an incomplete result.
func (a *Artifacts) FilterTypes(types []string, exclude bool) *Artifacts {
	return a.filterTypes(types, exclude, exclude || len(types) > 0)
}

func (a *Artifacts) filterTypes(types []string, exclude, keepLoadFailures bool) *Artifacts {
	selected := a.filter(func(artifact *Artifact) bool {
		if artifact.LoadFailure != nil && keepLoadFailures {
			return true
		}
		return slices.Contains(types, artifact.TypeName) != exclude
	})
	if exclude {
		selected.Selector.Paths = selected.exactPaths()
		return selected
	}
	if a.Selector.Types == nil {
		selected.Selector.Types = slices.Clone(types)
	} else {
		selected.Selector.Types = slices.DeleteFunc(selected.Selector.Types, func(typ string) bool { return !slices.Contains(types, typ) })
	}
	return selected
}

// Parent filters inspect the immediately preceding object in the schema path.
// A root or module-load failure has no typed parent and does not match.
func (a *Artifacts) FilterParentTypes(types []string, exclude bool) *Artifacts {
	selected := a.filter(func(artifact *Artifact) bool {
		match := false
		if artifact.Node != nil {
			if parent := artifact.Node.Parent.ObjectType(); parent != nil {
				match = slices.Contains(types, parent.Name)
			}
		}
		return match != exclude
	})
	selected.Selector.Paths = selected.exactPaths()
	return selected
}

func (a *Artifacts) FilterParentDirectives(directives []string, exclude bool) *Artifacts {
	selected := a.filter(func(artifact *Artifact) bool {
		match := false
		if artifact.Node != nil && artifact.Node.Parent != nil {
			match = slices.ContainsFunc(artifact.Node.Parent.Directives, func(dir string) bool { return slices.Contains(directives, dir) })
		}
		return match != exclude
	})
	selected.Selector.Paths = selected.exactPaths()
	return selected
}

// identity distinguishes addresses in different workspaces, or rooted at
// different bound values, even if their values happen to be the same object.
func (a *Artifact) identity() (string, error) {
	scope, err := a.scope()
	if err != nil {
		return "", err
	}
	return scope + ":" + artifactIdentity(a), nil
}

// scope names what the artifact's address is relative to: its workspace
// ("w<result ID>"), else the live value its tree is rooted at ("v<result ID>"),
// else nothing ("").
func (a *Artifact) scope() (string, error) {
	if a.Workspace.Self() != nil {
		id, err := a.Workspace.ID()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("w%d", id.EngineResultID()), nil
	}
	if root := a.BoundRoot(); root != nil {
		id, err := root.ID()
		if err != nil {
			return "", fmt.Errorf("artifact %s root: %w", strings.Join(a.Path, "/"), err)
		}
		return fmt.Sprintf("v%d", id.EngineResultID()), nil
	}
	return "", nil
}

// BoundRoot returns the live value a bound artifact's tree is rooted at, or
// nil for a workspace artifact, which is evaluated from a fresh construction.
func (a *Artifact) BoundRoot() dagql.AnyObjectResult {
	if root := a.boundRootNode(); root != nil {
		return root.RootValue
	}
	return nil
}

// boundRootNode returns the node a bound artifact's tree is rooted at: the
// one holding the live value. Nil for a workspace artifact.
func (a *Artifact) boundRootNode() *ModTreeNode {
	if a.Workspace.Self() != nil {
		return nil
	}
	for node := a.Node; node != nil; node = node.Parent {
		if node.RootValue != nil {
			return node
		}
	}
	return nil
}

// unqualifiedPath is the path of a bound artifact whose tree was qualified by
// its bound type (see qualifyCollidingTrees) without that segment: the path
// the address would have had if no other bound object collided with it. Nil
// for any other artifact.
func (a *Artifact) unqualifiedPath() []string {
	root := a.boundRootNode()
	if root == nil || root.Parent == nil || root.Parent.Name == "" {
		return nil
	}
	path := a.Node.CLIPath()
	qualifier := len(root.Path()) - 1
	if qualifier < 0 || qualifier >= len(path) {
		return nil
	}
	return slices.Delete(path, qualifier, qualifier+1)
}

// WorkspaceContext binds the workspace the artifact evaluates in into ctx:
// its owning client for host routing, and the workspace itself for
// contextual and Workspace-typed arguments. That is the artifact's own
// Workspace, else its ContextWorkspace (see BoundArtifacts); with neither,
// ctx is left as is.
func (a *Artifact) WorkspaceContext(ctx context.Context) (context.Context, error) {
	ws := a.Workspace
	if ws.Self() == nil {
		ws = a.ContextWorkspace
	}
	return withWorkspaceForEvaluation(ctx, ws)
}

func (a *Artifacts) WithoutArtifacts(other *Artifacts) (*Artifacts, error) {
	excluded := map[string]bool{}
	for _, artifact := range other.Entries {
		key, err := artifact.identity()
		if err != nil {
			return nil, err
		}
		excluded[key] = true
	}
	var matchErr error
	selected := a.filter(func(artifact *Artifact) bool {
		key, err := artifact.identity()
		if err != nil {
			matchErr = err
		}
		return !excluded[key]
	})
	selected.Selector.Paths = selected.exactPaths()
	return selected, matchErr
}

// FilterTypeNames keeps artifacts whose type has any of the listed CLI-case
// names, as written in a DAG address scheme.
func (a *Artifacts) FilterTypeNames(names []string) *Artifacts {
	var types []string
	for _, artifact := range a.Entries {
		if slices.Contains(names, ArtifactTypeName(artifact.TypeName)) && !slices.Contains(types, artifact.TypeName) {
			types = append(types, artifact.TypeName)
		}
	}
	if types == nil {
		types = []string{}
	}
	return a.filterTypes(types, false, len(names) > 0)
}

func (a *Artifacts) Types() []string {
	types := map[string]struct{}{}
	for _, artifact := range a.Entries {
		types[artifact.TypeName] = struct{}{}
	}
	return slices.Sorted(maps.Keys(types))
}

func (a *Artifacts) withPathFilter(matches func(*Artifact) bool, patterns []string) *Artifacts {
	selected := a.filter(matches)
	// A question mark starts a URI query, and an empty URI path means all
	// paths. Materialize either filter so replay cannot broaden the selection.
	if a.Selector.Paths == nil && !slices.ContainsFunc(patterns, func(pattern string) bool { return pattern == "" || strings.Contains(pattern, "?") }) {
		selected.Selector.Paths = patterns
	} else {
		selected.Selector.Paths = selected.exactPaths()
	}
	return selected
}

func (a *Artifacts) FilterPath(path []string) *Artifacts {
	selected := a.filter(func(artifact *Artifact) bool {
		return slices.Equal(path, artifact.Path) || !a.exact && artifact.mayContainPath(strings.Join(path, "/"), false)
	})
	// A literal path is not a pattern. Record only the matching paths so an
	// empty path, glob character, or different case cannot broaden URI().
	selected.Selector.Paths = selected.exactPaths()
	selected.Selector.CollectionPaths = append(selected.Selector.CollectionPaths, strings.Join(path, "/"))
	return selected
}

// FilterPattern keeps artifacts whose path matches the pattern, with the
// same glob rules as include patterns. A literal pattern matches one path
// exactly. The qualified path with the module name also matches, so an
// workspace main artifact answers to both its shorthand and its full path.
func (a *Artifacts) FilterPattern(pattern string) (*Artifacts, error) {
	pattern = artifactPattern(pattern)
	var matchErr error
	selected := a.withPathFilter(func(artifact *Artifact) bool {
		match, err := artifact.matchesPattern(pattern)
		if err != nil {
			matchErr = err
		}
		return match || !a.exact && artifact.mayContainPath(pattern, true)
	}, []string{pattern})
	if matchErr != nil {
		return nil, matchErr
	}
	if !strings.ContainsAny(pattern, "*?[{") {
		// Only artifacts are collection endpoints, not load failures.
		endpoints := selected.filter(func(artifact *Artifact) bool { return artifact.LoadFailure == nil })
		selected.Selector.CollectionPaths = append(selected.Selector.CollectionPaths, endpoints.exactPaths()...)
	}
	return selected, nil
}

// artifactPattern spells a path pattern using the current CLI naming rules,
// independently of the backing modules' GraphQL views. Explicit user glob
// alternatives are preserved; no legacy alternatives are added.
func artifactPattern(pattern string) string {
	segments := strings.Split(pattern, "/")
	for i, segment := range segments {
		segments[i] = LatestNamer.CLIName(segment)
	}
	return strings.Join(segments, "/")
}

// IncludePatterns returns the canonical DAG address pattern with the same
// meaning as a Workspace.artifacts include: a literal path also selects its
// children. The slice shape is shared with callers combining several includes.
func IncludePatterns(include string) []string {
	return []string{artifactPattern(strings.ReplaceAll(include, ":", "/")) + "/**"}
}

func (a *Artifact) matchesPattern(pattern string) (bool, error) {
	if match, err := doublestar.PathMatch(pattern, strings.Join(a.Path, "/")); err != nil || match {
		return match, err
	}
	if a.Node == nil {
		return false, nil
	}
	if match, err := doublestar.PathMatch(pattern, strings.Join(a.Node.CLIPath(), "/")); err != nil || match {
		return match, err
	}
	// A bound tree qualified by its type still answers to the plain path,
	// which then selects the artifact of every colliding bound object.
	if path := a.unqualifiedPath(); path != nil {
		return doublestar.PathMatch(pattern, strings.Join(path, "/"))
	}
	return false, nil
}

func (a *Artifacts) FilterDimensions(dimensions []string) *Artifacts {
	selected := a.filter(func(*Artifact) bool { return true })
	if len(dimensions) == 1 {
		selected.Selector.addDimension(ArtifactDimensionFilter{Dimension: dimensions[0]})
	} else {
		selected.Selector.DimensionAlternatives = append(selected.Selector.DimensionAlternatives, slices.Clone(dimensions))
	}
	return selected
}

func (a *Artifacts) WithoutDimensions(dimensions []string) *Artifacts {
	selected := a.filter(func(*Artifact) bool { return true })
	for _, dimension := range dimensions {
		selected.Selector.addDimension(ArtifactDimensionFilter{Dimension: dimension, Absent: true})
	}
	return selected
}

func (a *Artifacts) FilterDimensionKeys(dimension string, keys []string) *Artifacts {
	return a.filterDimensionKeys(dimension, keys, false)
}

func (a *Artifacts) FilterMatrixKeys(dimension string, keys []string) *Artifacts {
	return a.filterDimensionKeys(dimension, keys, true)
}

func (a *Artifacts) filterDimensionKeys(dimension string, keys []string, matrix bool) *Artifacts {
	selected := a.filter(func(*Artifact) bool { return true })
	if keys == nil {
		keys = []string{}
	}
	selected.Selector.addDimension(ArtifactDimensionFilter{Dimension: dimension, Keys: slices.Clone(keys), MatrixKeys: matrix})
	return selected
}

// addDimension combines a dimension filter with the selector: the same
// dimension intersects its keys, and a new dimension is another AND term.
func (sel *ArtifactSelector) addDimension(filter ArtifactDimensionFilter) {
	filter.Keys = slices.Clone(filter.Keys)
	for i, existing := range sel.Dimensions {
		if existing.Dimension != filter.Dimension || existing.Absent != filter.Absent || existing.MatrixKeys != filter.MatrixKeys {
			continue
		}
		switch {
		case existing.Keys == nil:
			sel.Dimensions[i].Keys = filter.Keys
		case filter.Keys == nil:
		default:
			sel.Dimensions[i].Keys = slices.DeleteFunc(existing.Keys, func(key string) bool { return !slices.Contains(filter.Keys, key) })
		}
		return
	}
	sel.Dimensions = append(sel.Dimensions, filter)
}

func (a *Artifacts) RepresentedDimensions() []string {
	names := map[string]struct{}{}
	for _, artifact := range a.Entries {
		for _, key := range artifact.DimensionKeys {
			names[key.Dimension] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func (a *Artifacts) Dimensions() []string {
	rows := make([][]flattening.Coordinate, len(a.Entries))
	for i, entry := range a.Entries {
		rows[i] = entry.CanonicalCoordinates()
	}
	return artifact.VisibleDimensions(rows)
}

func (a *Artifacts) SchemaDimensions() []string {
	dims := a.AllDimensions
	if dims == nil {
		dims = a.DimensionDefinitions()
	}
	names := map[string]struct{}{}
	for _, dim := range dims {
		switch {
		case dim.Kind == "COLLECTION" && dim.CollectionType != "":
			names[dim.CollectionType] = struct{}{}
		case dim.Identifier == artifact.ModuleDimension:
			names[dim.Identifier] = struct{}{}
		case dim.Identifier == artifact.NameDimension, strings.HasPrefix(dim.Identifier, "type:"):
			names[artifact.NameDimension] = struct{}{}
		}
	}

	if a.AllDimensions == nil {
		for _, entry := range a.Entries {
			for _, coordinate := range entry.CanonicalCoordinates() {
				names[coordinate.Dimension] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

type artifactDimensionDisplay struct{ Dimensions []string }

func (a *Artifact) WithDimensionDisplay(dimensions []string) *Artifact {
	result := a.Clone()
	result.dimensionDisplay = &artifactDimensionDisplay{Dimensions: slices.Clone(dimensions)}
	result.dimensionDisplaySource = dagql.ObjectResult[*Artifacts]{}
	return result
}

func (a *Artifact) WithDimensionDisplaySource(source dagql.ObjectResult[*Artifacts]) *Artifact {
	result := a.Clone()
	result.dimensionDisplay = nil
	result.dimensionDisplaySource = source
	return result
}

func (a *Artifact) DimensionDisplaySource() dagql.ObjectResult[*Artifacts] {
	return a.dimensionDisplaySource
}

func (a *Artifact) DisplayDimensionKeys(all bool) []*ArtifactDimensionKey {
	result := make([]*ArtifactDimensionKey, 0, len(a.DimensionKeys))
	for _, key := range a.CanonicalDimensionKeys() {
		if all || a.dimensionDisplay == nil || slices.Contains(a.dimensionDisplay.Dimensions, key.Dimension) {
			copy := *key
			result = append(result, &copy)
		}
	}
	return result
}

func (a *Artifacts) DimensionKeys(dimension string) []string {
	keys := map[string]struct{}{}
	for _, artifact := range a.Entries {
		coordinates := artifact.CanonicalDimensionKeys()
		if strings.HasPrefix(dimension, "/") || strings.HasPrefix(dimension, "type:") {
			coordinates = artifact.DimensionKeys
		}
		for _, key := range coordinates {
			if key.Dimension == dimension {
				keys[key.Key] = struct{}{}
			}
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

// FilterURI applies a DAG address as one filter: the chain of path, type, and
// dimension-key filters the address encodes. An absolute address names a
// workspace, so it never selects an artifact without one (see BoundArtifacts);
// callers check that the workspace is the selection's own.
//
// Like the filters it chains, it keeps a module's load failure when the
// module could have held what the address selects (see
// Artifact.mayContainPath and Artifact.mayHaveDimension).
func (a *Artifacts) FilterURI(addr *dagaddress.Address) (*Artifacts, error) {
	return a.filterURI(addr, false)
}

// filterURI is FilterURI; with exact, a load failure matches only by its own
// path and keys. Exclusions are exact: excluding part of a broken module must
// not hide its failure, while excluding all of it (dag://staff/**) still
// does. Resolution is exact too: a load failure is not the artifact it names.
func (a *Artifacts) filterURI(addr *dagaddress.Address, exact bool) (*Artifacts, error) {
	if exact != a.exact {
		a = a.filter(func(*Artifact) bool { return true })
		a.exact = exact
	}
	selected := a
	if addr.Absolute && slices.ContainsFunc(a.Entries, func(artifact *Artifact) bool { return artifact.Workspace.Self() == nil }) {
		selected = a.filter(func(artifact *Artifact) bool { return artifact.Workspace.Self() != nil })
		selected.Selector.Paths = selected.exactPaths()
	}
	if addr.Matrix != "" {
		conflict := selected.Selector.Matrix != "" && selected.Selector.Matrix != addr.Matrix
		scoped := slices.ContainsFunc(addr.Query, func(p dagaddress.Pair) bool {
			return p.Dimension == artifact.ModuleDimension && p.HasKey
		})
		// A different installation can supply the same matrix as the failed one.
		keepFailures := !exact && !conflict && (scoped || selected.missingMatrix([]string{addr.Matrix}))
		selected = selected.filter(func(e *Artifact) bool {
			return e.MatrixName() == addr.Matrix || keepFailures && e.LoadFailure != nil
		})
		if conflict {
			selected.Selector.Paths = []string{}
		}
		selected.Selector.Matrix = addr.Matrix
	}
	if addr.Path != "" {
		var err error
		selected, err = selected.FilterPattern(addr.Path)
		if err != nil {
			return nil, err
		}
	}
	if len(addr.Types) > 0 {
		selected = selected.FilterTypeNames(addr.Types)
	}
	for _, filter := range addr.DimensionFilters() {
		if filter.Absent {
			selected = selected.WithoutDimensions([]string{filter.Dimension})
		} else if filter.Keys == nil {
			selected = selected.FilterDimensions([]string{filter.Dimension})
		} else {
			selected = selected.filterDimensionKeys(filter.Dimension, filter.Keys, addr.Matrix != "")
		}
	}
	return selected, nil
}

func (a *Artifacts) selectorForURI() (ArtifactSelector, error) {
	sel := a.Selector.clone()
	if len(sel.ExcludedURIs) > 0 {
		return sel, fmt.Errorf("one DAG address cannot express exclusion of %s", strings.Join(sel.ExcludedURIs, ", "))
	}
	if len(sel.IncludeMatrices) > 0 {
		return sel, fmt.Errorf("one DAG address cannot express a union of matrices and paths")
	}
	if sel.Matrix == "" && !slices.ContainsFunc(sel.Dimensions, func(f ArtifactDimensionFilter) bool { return f.MatrixKeys }) {
		return sel, nil
	}
	installs := map[string]map[string]bool{}
	for _, root := range a.CollectionRoots {
		node := root.Node
		if node == nil || node.CollectionDimension == nil {
			continue
		}
		id := node.CollectionDimension.CollectionType
		if installs[id] == nil {
			installs[id] = map[string]bool{}
		}
		installs[id][node.CollectionInstall] = true
	}
	qualified := func(f ArtifactDimensionFilter) bool {
		prefixes := installs[f.Dimension]
		return f.Keys != nil && (len(prefixes) > 1 || len(prefixes) == 1 && !prefixes[""])
	}
	if sel.Matrix == "" && slices.ContainsFunc(sel.Dimensions, func(f ArtifactDimensionFilter) bool { return f.MatrixKeys && qualified(f) }) {
		selected, err := a.SchemaSelection()
		if err != nil {
			return sel, err
		}
		if len(selected.Entries) == 0 {
			sel.Paths = []string{}
			return sel, nil
		}
		sel.Matrix = selected.Entries[0].MatrixName()
		if sel.Matrix == "" || slices.ContainsFunc(selected.Entries, func(e *Artifact) bool { return e.MatrixName() != sel.Matrix }) {
			return sel, fmt.Errorf("one DAG address cannot express install-qualified keys across multiple matrices")
		}
	}
	if sel.Matrix == "" {
		return sel, nil
	}
	if len(sel.Paths) > 0 {
		return sel, fmt.Errorf("one DAG address cannot express both a matrix and a path filter")
	}
	filters := sel.Dimensions
	sel.Dimensions = nil
	for _, f := range filters {
		if !f.MatrixKeys && qualified(f) {
			keys := f.Keys
			f.Keys = []string{}
			for _, prefix := range slices.Sorted(maps.Keys(installs[f.Dimension])) {
				for _, k := range keys {
					if prefix != "" {
						k = prefix + "." + k
					}
					f.Keys = append(f.Keys, k)
				}
			}
		}
		f.MatrixKeys = true
		sel.addDimension(f)
	}
	return sel, nil
}

// URI is the selector for the whole selection: filterUri(uri) selects the
// same set. Include patterns and chained filters are normalized; an empty
// selection prints as the empty alternation "{}".
func (a *Artifacts) URI() (string, error) {
	sel, err := a.selectorForURI()
	if err != nil {
		return "", err
	}
	addr := &dagaddress.Address{HasScheme: true, Matrix: sel.Matrix}
	empty := sel.Paths != nil && len(sel.Paths) == 0 || sel.Types != nil && len(sel.Types) == 0
	for _, dim := range sel.Dimensions {
		if dim.Keys != nil && len(dim.Keys) == 0 {
			empty = true
		}
	}
	if empty {
		addr.Matrix = ""
		addr.Path = "{}"
		return addr.String(), nil
	}
	for _, typ := range slices.Sorted(slices.Values(sel.Types)) {
		if name := ArtifactTypeName(typ); !slices.Contains(addr.Types, name) {
			addr.Types = append(addr.Types, name)
		}
	}
	switch len(sel.Paths) {
	case 0:
	case 1:
		addr.Path = sel.Paths[0]
		// A normalized wildcard can leave one collection endpoint. Preserve
		// its pattern form so a URI round trip still includes the items.
		if !strings.ContainsAny(addr.Path, "*?[{") && !slices.Contains(sel.CollectionPaths, addr.Path) && a.hasCollections() {
			addr.Path = "{" + addr.Path + "}"
		}
	default:
		addr.Path = "{" + strings.Join(sel.Paths, ",") + "}"
	}
	var names map[string]string
	if addr.Matrix != "" {
		names = a.displayNames()
	}
	for _, dim := range sel.Dimensions {
		if name := names[dim.Dimension]; name != "" {
			dim.Dimension = name
		}
		if dim.Absent {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: dim.Dimension, Absent: true})
			continue
		}
		if dim.Keys == nil {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: dim.Dimension})
			continue
		}
		for _, key := range dim.Keys {
			addr.Query = append(addr.Query, dagaddress.Pair{Dimension: dim.Dimension, Key: key, HasKey: true})
		}
	}
	return addr.String(), nil
}

// ErrNoArtifactMatch reports a selection that requires one artifact and has
// none.
var ErrNoArtifactMatch = errors.New("no artifact matches")

// One requires exactly one artifact. Several matches are listed, one address
// per line, so the caller can copy the correct one.
func (a *Artifacts) One(ctx context.Context) (*Artifact, error) {
	if len(a.Entries) == 1 {
		return a.Entries[0].WithDimensionDisplay(a.Dimensions()), nil
	}
	label, err := a.URI()
	if err != nil {
		label = "selection"
	}
	switch len(a.Entries) {
	case 0:
		return nil, fmt.Errorf("%w %s", ErrNoArtifactMatch, label)
	default:
		lines := make([]string, 0, len(a.Entries))
		for _, artifact := range a.Entries {
			uri, err := artifact.URI(ArtifactURIOpts{DimensionKeys: true, Matrix: Supports(ctx, ArtifactMatrixVersion), Canonical: Supports(ctx, ArtifactMatrixVersion)})
			if err != nil {
				return nil, err
			}
			lines = append(lines, uri)
		}
		return nil, fmt.Errorf("%s matches %d artifacts:\n%s", label, len(a.Entries), strings.Join(lines, "\n"))
	}
}

// AssertType checks a type assertion from a DAG address against this artifact.
func (a *Artifact) AssertType(ctx context.Context, types []string) error {
	if len(types) == 0 || slices.Contains(types, ArtifactTypeName(a.TypeName)) {
		return nil
	}
	if a.LoadFailure != nil {
		// A load failure is a failed check. The module has no schema to
		// show that it has no artifact of the asserted type.
		return errors.New(a.LoadFailure.Message)
	}
	uri, err := a.URI(ArtifactURIOpts{DimensionKeys: true, Matrix: Supports(ctx, ArtifactMatrixVersion), Canonical: Supports(ctx, ArtifactMatrixVersion)})
	if err != nil {
		return err
	}
	return fmt.Errorf("%s is a %s, not %s", uri, a.TypeName, strings.Join(types, " or "))
}

func (a *Artifacts) ResolveURI(ctx context.Context, addr *dagaddress.Address, expand func(context.Context, *Artifacts) (*Artifacts, error)) (*Artifact, error) {
	// Resolution names one artifact; a load failure is not it.
	selected, err := a.filterURI(addr, true)
	if err != nil {
		return nil, err
	}
	selected, err = expand(ctx, selected)
	if err != nil {
		return nil, err
	}
	if len(selected.Entries) == 0 {
		return nil, a.noArtifactMatches(addr)
	}
	return selected.One(ctx)
}

// noArtifactMatches reports an address that resolves to nothing, naming the
// modules that failed to load and could have held it.
func (a *Artifacts) noArtifactMatches(addr *dagaddress.Address) error {
	err := ErrNoArtifactMatch
	failures, filterErr := a.filterURI(addr, false)
	if filterErr == nil {
		failures, filterErr = failures.SchemaSelection()
	}
	if filterErr != nil {
		return err
	}
	for _, failure := range failures.Entries {
		if failure.LoadFailure != nil {
			err = fmt.Errorf("%w; module %q failed to load: %s", err, failure.LoadFailure.Name, failure.LoadFailure.Message)
		}
	}
	return err
}

// BoundArtifacts discovers the artifacts of a module rooted at a live value of
// one of its objects rather than a fresh construction of its main object:
// evaluating one selects its path from root. Paths are qualified with the
// module name, as a workspace module's are, but never use workspace main
// shorthand. Unlike workspace discovery, a constructor that requires
// arguments does not hide the tree, since it is never called.
func BoundArtifacts(ctx context.Context, mod dagql.ObjectResult[*Module], root dagql.AnyObjectResult) (*Artifacts, error) {
	tree, err := NewModTree(ctx, mod)
	if err != nil {
		return nil, err
	}
	// Root the tree at the bound value's own type: the main object, or
	// another object of the module (e.g. a narrower view of it).
	rootType, ok := tree.types[root.Type().Name()]
	if !ok {
		return nil, fmt.Errorf("module %q has no object type %q", mod.Self().Name(), root.Type().Name())
	}
	tree.Type = rootType
	var nodes []*ModTreeNode
	if err := walkArtifactNodes(ctx, tree, func(node *ModTreeNode) { nodes = append(nodes, node) }, map[string]bool{}); err != nil {
		return nil, err
	}
	// Name the root after the module under a synthetic parent, like a
	// workspace module root, so paths and dimension names match.
	tree.RootValue = root
	tree.Parent = &ModTreeNode{}
	tree.Name = mod.Self().Name()
	artifacts := &Artifacts{Entries: []*Artifact{}}
	for _, node := range nodes {
		if node == tree {
			continue
		}
		artifacts.Entries = append(artifacts.Entries, &Artifact{
			ModuleName: tree.Name, Path: node.CLIPath(), DimensionKeys: []*ArtifactDimensionKey{},
			Directives: node.Directives, TypeName: node.ObjectType().Name, Node: node,
		})
	}
	slices.SortFunc(artifacts.Entries, func(a, b *Artifact) int { return slices.Compare(a.Path, b.Path) })
	if err := artifacts.SetSchema(ctx, artifacts.Entries); err != nil {
		return nil, err
	}
	return artifacts, nil
}

// Evaluate selects the artifact's value in the caller's session. The cached
// module tree carries the dagql server that discovered it, whose field specs
// reference module provenance results owned by that session. The caller's own
// server for the module binds the provenance to results this session owns, so
// evaluation does not depend on the discovering session being alive.
func (a *Artifact) Evaluate(ctx context.Context, dest any, inputs ...dagql.NamedInput) error {
	if a.Node == nil {
		return fmt.Errorf("artifact %s has no module tree", strings.Join(a.Path, "/"))
	}
	artifact := a.Clone()
	// Within an expansion, start from the nearest receiver it has already
	// evaluated rather than selecting every ancestor again.
	if receivers := artifactReceiversFrom(ctx); receivers != nil {
		for node, clone := a.Node.Parent, artifact.Node.Parent; node != nil; node, clone = node.Parent, clone.Parent {
			if value, ok := receivers.load(a, node); ok {
				clone.RootValue = value
				break
			}
		}
	}
	servers := map[uint64]*dagql.Server{}
	for node := artifact.Node; node != nil; node = node.Parent {
		if node.Module.Self() == nil {
			srv, err := CurrentDagqlServer(ctx)
			if err != nil {
				return err
			}
			node.DagqlServer = srv
			continue
		}
		moduleID, err := node.Module.ID()
		if err != nil {
			return fmt.Errorf("artifact module ID: %w", err)
		}
		key := moduleID.EngineResultID()
		srv, ok := servers[key]
		if !ok {
			srv, err = dagqlServerForModule(ctx, node.Module)
			if err != nil {
				return fmt.Errorf("artifact %s: %w", strings.Join(artifact.Path, "/"), err)
			}
			servers[key] = srv
		}
		node.DagqlServer = srv
	}
	if a.View != nil {
		ctx = dagql.WithResultScope(ctx, a.View)
	}
	return artifact.Node.dagqlValue(ctx, dest, inputs)
}

// ModuleArtifactNodes discovers object fields without evaluating their values.
// Module fields are artifacts; core fields are artifacts only with a target
// directive. Both can lead to further artifacts.
func ModuleArtifactNodes(ctx context.Context, mod dagql.ObjectResult[*Module]) (*ModTreeNode, []*ModTreeNode, error) {
	root, err := NewModTree(ctx, mod)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := ArtifactNodes(ctx, root)
	return root, nodes, err
}

func ArtifactNodes(ctx context.Context, root *ModTreeNode) ([]*ModTreeNode, error) {
	if obj := root.ObjectType(); obj != nil && obj.Constructor.Valid && functionRequiresCallerArgs(obj.Constructor.Value.Self()) {
		return nil, nil
	}
	var nodes []*ModTreeNode
	err := walkArtifactNodes(ctx, root, func(node *ModTreeNode) { nodes = append(nodes, node) }, map[string]bool{})
	return nodes, err
}

// Persist both individual artifacts and selections. One tree encoding shares
// module and type references across all entries in a selection.
type persistedArtifact struct {
	ModuleName             string
	DimensionNames         map[string]string
	LoadFailure            *ModuleLoadFailure
	Path                   []string
	DimensionKeys          []*ArtifactDimensionKey
	TypeName               string
	TypeKeyName            string                    `json:",omitempty"`
	DimensionDisplay       *artifactDimensionDisplay `json:",omitempty"`
	DimensionDisplaySource uint64                    `json:",omitempty"`
	AddressPlans           *artifactAddressPlans     `json:",omitempty"`
	Links                  *artifact.Links           `json:",omitempty"`
	Directives             []string
	Node                   int
	Workspace              uint64
	// ContextWorkspace is Artifact.ContextWorkspace; zero when unset.
	ContextWorkspace uint64                 `json:",omitempty"`
	View             *persistedArtifactView `json:",omitempty"`
}

const artifactSnapshotVersion = 5

type persistedArtifacts struct {
	Version         int
	Tree            persistedModTree
	Entries         []persistedArtifact
	CollectionRoots []persistedArtifact
	Selector        ArtifactSelector
	AllDimensions   artifact.Dimensions
	AllPaths        artifact.Paths `json:",omitempty"`
	CompleteSchema  bool           `json:",omitempty"`
}

func encodeArtifacts(enc *dagql.PersistEncodeContext, entries, roots []*Artifact, selector ArtifactSelector, allDimensions artifact.Dimensions, allPaths artifact.Paths, completeSchema bool) (dagql.PersistedObjectEncoding, error) {
	tree := newPersistedModTreeEncoder(enc)
	payload := persistedArtifacts{Version: artifactSnapshotVersion, Selector: selector, AllDimensions: allDimensions, AllPaths: allPaths, CompleteSchema: completeSchema}
	for i, group := range [][]*Artifact{entries, roots} {
		for _, a := range group {
			p := persistedArtifact{ModuleName: a.ModuleName, LoadFailure: a.LoadFailure, Path: a.Path, DimensionKeys: a.DimensionKeys, TypeName: a.TypeName, TypeKeyName: a.TypeKeyName, Directives: a.Directives}
			p.DimensionNames = a.DimensionNames
			p.DimensionDisplay = a.dimensionDisplay
			p.Links = a.links
			p.AddressPlans = a.addressPlans
			var err error
			p.View, err = a.View.encode(enc)
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			p.Node, err = tree.Add(a.Node)
			if err != nil {
				return dagql.PersistedObjectEncoding{}, err
			}
			if a.Workspace.Self() != nil {
				p.Workspace, err = encodePersistedObjectRef(enc, a.Workspace, "artifact workspace")
				if err != nil {
					return dagql.PersistedObjectEncoding{}, err
				}
			}
			if a.ContextWorkspace.Self() != nil {
				p.ContextWorkspace, err = encodePersistedObjectRef(enc, a.ContextWorkspace, "artifact context workspace")
				if err != nil {
					return dagql.PersistedObjectEncoding{}, err
				}
			}
			if a.dimensionDisplaySource.Self() != nil {
				p.DimensionDisplaySource, err = encodePersistedObjectRef(enc, a.dimensionDisplaySource, "artifact dimension display source")
				if err != nil {
					return dagql.PersistedObjectEncoding{}, err
				}
			}
			if i == 0 {
				payload.Entries = append(payload.Entries, p)
			} else {
				payload.CollectionRoots = append(payload.CollectionRoots, p)
			}
		}
	}
	payload.Tree = tree.tree
	return encodePersistedObjectPayload(payload)
}
func decodeArtifacts(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (*Artifacts, error) {
	var payload persistedArtifacts
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if payload.Version != artifactSnapshotVersion {
		return nil, fmt.Errorf("unsupported artifact snapshot version %d", payload.Version)
	}
	nodes, err := decodePersistedModTree(ctx, dec, payload.Tree)
	if err != nil {
		return nil, err
	}
	result := &Artifacts{Selector: payload.Selector, AllDimensions: payload.AllDimensions, AllPaths: payload.AllPaths, CompleteSchema: payload.CompleteSchema}
	for i, group := range [][]persistedArtifact{payload.Entries, payload.CollectionRoots} {
		for _, p := range group {
			a := &Artifact{ModuleName: p.ModuleName, LoadFailure: p.LoadFailure, Path: p.Path, DimensionKeys: p.DimensionKeys, TypeName: p.TypeName, TypeKeyName: p.TypeKeyName, Directives: p.Directives, Node: nodes[p.Node]}
			a.View, err = p.View.decode(ctx, dec)
			if err != nil {
				return nil, err
			}
			a.DimensionNames = p.DimensionNames
			a.dimensionDisplay = p.DimensionDisplay
			a.links = p.Links
			a.addressPlans = p.AddressPlans
			if a.DimensionKeys == nil {
				a.DimensionKeys = []*ArtifactDimensionKey{}
			}
			if a.Node == nil && a.LoadFailure == nil {
				return nil, fmt.Errorf("artifact references missing tree node %d", p.Node)
			}
			a.Workspace, err = loadPersistedObjectResultByResultID[*Workspace](ctx, dec, p.Workspace, "artifact workspace")
			if err != nil {
				return nil, err
			}
			a.ContextWorkspace, err = loadPersistedObjectResultByResultID[*Workspace](ctx, dec, p.ContextWorkspace, "artifact context workspace")
			if err != nil {
				return nil, err
			}
			a.dimensionDisplaySource, err = loadPersistedObjectResultByResultID[*Artifacts](ctx, dec, p.DimensionDisplaySource, "artifact dimension display source")
			if err != nil {
				return nil, err
			}
			if i == 0 {
				result.Entries = append(result.Entries, a)
			} else {
				result.CollectionRoots = append(result.CollectionRoots, a)
			}
		}
	}
	return result, nil
}
func (a *Artifact) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return encodeArtifacts(enc, []*Artifact{a}, nil, ArtifactSelector{}, nil, nil, false)
}
func (*Artifact) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	result, err := decodeArtifacts(ctx, dec, raw)
	if err != nil {
		return nil, err
	}
	if len(result.Entries) != 1 {
		return nil, fmt.Errorf("invalid persisted artifact count: %d", len(result.Entries))
	}
	return result.Entries[0], nil
}
func (a *Artifacts) EncodePersistedObject(_ context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	return encodeArtifacts(enc, a.Entries, a.CollectionRoots, a.Selector, a.AllDimensions, a.AllPaths, a.CompleteSchema)
}
func (*Artifacts) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, raw json.RawMessage) (dagql.Typed, error) {
	return decodeArtifacts(ctx, dec, raw)
}

// ArtifactItems is a list of artifacts that owns what they reference, as
// each artifact does as a result of its own. A list of plain values owns
// nothing, so a kept list of artifacts would store references to results it
// doesn't keep.
type ArtifactItems struct {
	dagql.Array[*Artifact]
}

var _ dagql.HasDependencyResults = ArtifactItems{}

func (items ArtifactItems) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	for _, item := range items.Array {
		deps, err := item.AttachDependencyResults(ctx, nil, attach)
		if err != nil {
			return nil, err
		}
		owned = append(owned, deps...)
	}
	return owned, nil
}

func (a *Artifact) AttachDependencyResults(_ context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	owned, err := attachModTreeNodeDependencyResults(a.Node, attach)
	if err != nil {
		return nil, err
	}
	if a.Workspace.Self() != nil {
		value, err := attach(a.Workspace)
		if err != nil {
			return nil, err
		}
		var ok bool
		a.Workspace, ok = value.(dagql.ObjectResult[*Workspace])
		if !ok {
			return nil, fmt.Errorf("artifact workspace has unexpected type %T", value)
		}
		owned = append(owned, value)
	}
	if a.ContextWorkspace.Self() != nil {
		value, err := attach(a.ContextWorkspace)
		if err != nil {
			return nil, err
		}
		var ok bool
		a.ContextWorkspace, ok = value.(dagql.ObjectResult[*Workspace])
		if !ok {
			return nil, fmt.Errorf("artifact context workspace has unexpected type %T", value)
		}
		owned = append(owned, value)
	}
	if a.dimensionDisplaySource.Self() != nil {
		value, err := attach(a.dimensionDisplaySource)
		if err != nil {
			return nil, err
		}
		var ok bool
		a.dimensionDisplaySource, ok = value.(dagql.ObjectResult[*Artifacts])
		if !ok {
			return nil, fmt.Errorf("artifact dimension display source has unexpected type %T", value)
		}
		owned = append(owned, value)
	}
	view, deps, err := a.View.attach(attach)
	if err != nil {
		return nil, err
	}
	a.View = view
	return append(owned, deps...), nil
}
func (a *Artifacts) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	for _, entry := range slices.Concat(a.Entries, a.CollectionRoots) {
		deps, err := entry.AttachDependencyResults(ctx, nil, attach)
		if err != nil {
			return nil, err
		}
		owned = append(owned, deps...)
	}
	return owned, nil
}

func (a *Artifacts) WithoutURI(address *dagaddress.Address) (*Artifacts, error) {
	if a.hasCollections() {
		for _, filter := range address.DimensionFilters() {
			if filter.Keys == nil {
				continue
			}
			dimension, err := a.ResolveDimension(filter.Dimension)
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(dimension, "type:") {
				selected := a.filter(func(*Artifact) bool { return true })
				selected.Selector.ExcludedURIs = append(selected.Selector.ExcludedURIs, address.String())
				return selected, nil
			}
		}
	}
	excluded, err := a.filterURI(address, true)
	if err != nil {
		return nil, err
	}
	excluded, err = excluded.SchemaSelection()
	if err != nil {
		return nil, err
	}
	remaining, err := a.WithoutArtifacts(excluded)
	if err == nil && address.Matrix != "" {
		excludedPaths := excluded.exactPaths()
		if slices.ContainsFunc(remaining.Entries, func(e *Artifact) bool { return slices.Contains(excludedPaths, strings.Join(e.Path, "/")) }) {
			remaining.Selector.ExcludedURIs = append(remaining.Selector.ExcludedURIs, address.String())
		}
	}
	return remaining, err
}
