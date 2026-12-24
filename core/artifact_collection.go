package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"golang.org/x/sync/errgroup"
)

type ArtifactDimension = artifact.Dimension

func (a *Artifact) dimensionName(identifier string) string {
	if name := a.DimensionNames[identifier]; name != "" {
		return name
	}
	if typeName, ok := strings.CutPrefix(identifier, "type:"); ok {
		return ArtifactTypeName(typeName)
	}
	return identifier
}

// displayNames maps each dimension to its display name. A name has one
// meaning in AllDimensions, so entries share these names.
func (a *Artifacts) displayNames() map[string]string {
	dimensions := artifact.Union(a.AllDimensions, artifact.Dimensions{{
		Kind: "NAME", Identifier: artifact.NameDimension, Name: artifact.NameDimension,
		QualifiedName: artifact.NameDimension, KeyName: "name",
	}})
	names := make(map[string]string, len(dimensions))
	for _, dim := range dimensions {
		names[dim.Identifier] = dimensions.DisplayName(dim)
	}
	return names
}

// dimensionNames selects the names of the artifact's own dimensions.
func dimensionNames(names map[string]string, a *Artifact) map[string]string {
	own := map[string]string{}
	for _, dim := range a.DimensionDefinitions() {
		own[dim.Identifier] = names[dim.Identifier]
	}
	if a.Node != nil {
		for _, id := range a.Node.MatrixShape.Absent {
			own[id] = names[id]
		}
	}
	return own
}

// NameEntries sets the dimension labels used in row addresses.
func (a *Artifacts) NameEntries() error {
	metadata := a.AllDimensions
	if metadata == nil {
		metadata = a.DimensionDefinitions()
	}
	input := make(flattening.Dimensions, len(metadata))
	for i, dimension := range metadata {
		input[i] = (*flattening.Dimension)(dimension)
	}
	named, err := flattening.NameDimensions(input)
	if err != nil {
		return err
	}
	a.AllDimensions = make(artifact.Dimensions, len(named))
	for i, dimension := range named {
		a.AllDimensions[i] = (*ArtifactDimension)(dimension)
	}
	a.nameEntries()
	return nil
}

func (a *Artifacts) SetSchema(ctx context.Context, entries []*Artifact) error {
	a.AllPaths = (&Artifacts{Entries: entries}).PathIndex()
	a.AllDimensions = (&Artifacts{Entries: entries}).DimensionDefinitions()
	fields := make([]flattening.Field, len(entries))
	for i, entry := range entries {
		fields[i] = entry.ProjectionField()
	}
	schema, err := flattening.NewSchema(fields)
	if err != nil {
		return fmt.Errorf("flatten artifact schema: %w", err)
	}
	for i, entry := range entries {
		routes := schema.Routes(fields[i])
		for node := entry.Node; node != nil; node = node.Parent {
			if node.CollectionDimension != nil {
				node.CollectionRoute = routes[len(routes)-1]
				routes = routes[:len(routes)-1]
			}
		}
	}
	setMatrixShapes(a.AllPaths, entries)
	a.SetCollectionRoots(a.ownModules(entries))
	legacy := slices.DeleteFunc(a.AllDimensions, func(dimension *ArtifactDimension) bool {
		return !strings.HasPrefix(dimension.Identifier, "type:")
	})
	a.AllDimensions = nil
	for _, dimension := range schema.Dimensions() {
		a.AllDimensions = append(a.AllDimensions, (*ArtifactDimension)(dimension))
	}
	a.AllDimensions = artifact.Union(a.AllDimensions, legacy)
	a.nameEntries()
	return nil
}

// ownModules is the entries of the modules the selection holds artifacts
// of. The columns are named from every module's schema, but another
// module's collections hold nothing the selection can reach: keeping them
// as roots would make the selection hold that module's results.
func (a *Artifacts) ownModules(entries []*Artifact) []*Artifact {
	modules := map[string]bool{}
	for _, entry := range a.Entries {
		modules[entry.ModuleName] = true
	}
	return slices.DeleteFunc(slices.Clone(entries), func(entry *Artifact) bool {
		return !modules[entry.ModuleName]
	})
}

func (a *Artifacts) nameEntries() {
	names := a.displayNames()
	for _, entry := range a.Entries {
		entry.DimensionNames = dimensionNames(names, entry)
	}
}

// PathIndex lists the entries' schema paths for AllPaths.
func (a *Artifacts) PathIndex() artifact.Paths {
	var paths artifact.Paths
	for _, entry := range a.Entries {
		if entry.TypeName == "" {
			continue
		}
		path := artifact.Path{Matrix: entry.MatrixName(), Type: "type:" + entry.TypeName, Key: strings.Join(entry.Path, "/"), Module: entry.ModuleName}
		for _, dim := range entry.DimensionDefinitions() {
			if !artifact.IsStaticDimension(dim.Identifier) {
				path.Dimensions = append(path.Dimensions, dim.Identifier)
				if dim.CollectionType != "" && dim.CollectionType != dim.Identifier {
					path.Dimensions = append(path.Dimensions, dim.CollectionType)
				}
			}
		}
		paths = append(paths, path)
	}
	return artifact.UnionPaths(paths)
}

func collectionInputFromText(typ *TypeDef, text string) (dagql.Input, error) {
	var raw any = text
	switch typ.Kind {
	case TypeDefKindInteger, TypeDefKindFloat, TypeDefKindBoolean:
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("invalid %s collection key %q: %w", typ.ToType(), text, err)
		}
	}
	return typ.ToInput().Decoder().DecodeInput(raw)
}

func (a *Artifact) DimensionDefinitions() []*ArtifactDimension {
	var collections flattening.Dimensions
	for node := a.Node; node != nil; node = node.Parent {
		if node.CollectionDimension != nil {
			collections = append(collections, (*flattening.Dimension)(node.CollectionDimension))
		}
	}
	slices.Reverse(collections)
	dims := flattening.ArtifactDimensions(a.ModuleName, a.TypeName, collections)
	result := make([]*ArtifactDimension, len(dims))
	for i, d := range dims {
		result[i] = (*ArtifactDimension)(d)
	}
	return result
}

func (a *Artifacts) DimensionDefinitions() artifact.Dimensions {
	sets := make([]artifact.Dimensions, 0, len(a.Entries))
	for _, entry := range a.Entries {
		sets = append(sets, entry.DimensionDefinitions())
	}
	return artifact.Union(sets...)
}

func dimensionMatches(dimension *ArtifactDimension, identifier string) bool {
	return dimension != nil && (dimension.Identifier == identifier || dimension.CollectionType != "" && dimension.CollectionType == identifier)
}

// BindDimensions resolves names against AllDimensions. This is delayed until a
// result is requested, so filter order cannot bind an alias to a dimension
// that happened to have matching runtime keys.
func (a *Artifacts) BindDimensions() (*Artifacts, error) {
	bound := a.filter(func(*Artifact) bool { return true })
	bound.Selector.Dimensions = nil
	bound.Selector.DimensionAlternatives = nil
	selected := a.DimensionDefinitions()
	for _, filter := range a.Selector.Dimensions {
		id, err := a.ResolveDimension(filter.Dimension)
		if err != nil {
			return nil, err
		}
		bound.Selector.addDimension(ArtifactDimensionFilter{Dimension: id, Keys: filter.Keys, Absent: filter.Absent, MatrixKeys: filter.MatrixKeys})
	}
	for _, group := range a.Selector.DimensionAlternatives {
		ids := []string{}
		for _, name := range group {
			id, err := a.ResolveDimension(name)
			if err != nil {
				return nil, err
			}
			// Keep a name the selection has, or one a module that failed to
			// load could have: SchemaSelection decides for each failure, as
			// it does for a single name.
			present := id == artifact.NameDimension && slices.ContainsFunc(a.Entries, func(entry *Artifact) bool { return entry.TypeName != "" }) ||
				slices.ContainsFunc(selected, func(d *ArtifactDimension) bool { return dimensionMatches(d, id) }) ||
				!a.exact && slices.ContainsFunc(a.Entries, func(entry *Artifact) bool { return entry.mayHaveDimension(id, nil) })
			if present && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 1 {
			bound.Selector.addDimension(ArtifactDimensionFilter{Dimension: ids[0]})
		} else {
			bound.Selector.DimensionAlternatives = append(bound.Selector.DimensionAlternatives, ids)
		}
	}
	bound.resolveTypeKeys()
	return bound, nil
}

// resolveTypeKeys replaces each short type key filter with the full paths it
// names among the loaded paths that have every filtered collection dimension
// (see artifact.ResolveTypeKey). A full path names only itself, and a key
// that names nothing stays, matching nothing.
func (a *Artifacts) resolveTypeKeys() {
	if len(a.AllPaths) == 0 {
		return
	}
	paths := a.AllPaths
	var dimensions []string
	for _, filter := range a.Selector.Dimensions {
		if filter.Absent {
			continue
		}
		switch {
		case filter.Dimension == artifact.ModuleDimension && filter.Keys != nil:
			paths = slices.DeleteFunc(slices.Clone(paths), func(path artifact.Path) bool { return !moduleKeysMatch(filter.Keys, path.Module) })
		case !artifact.IsStaticDimension(filter.Dimension):
			dimensions = append(dimensions, filter.Dimension)
		}
	}
	for i, filter := range a.Selector.Dimensions {
		if filter.Absent || !strings.HasPrefix(filter.Dimension, "type:") || filter.Keys == nil {
			continue
		}
		candidates := paths.CandidatePaths(filter.Dimension, dimensions, nil)
		keys := make([]string, 0, len(filter.Keys))
		for _, key := range filter.Keys {
			full := []string{key}
			// A full path names itself, so a stored address stays exact.
			if !slices.ContainsFunc(candidates, func(path artifact.Path) bool { return path.Key == key }) {
				matches := artifact.ResolveTypeKey(candidates, key)
				if len(matches) > 0 {
					full = matches
				}
			}
			for _, key := range full {
				if !slices.Contains(keys, key) {
					keys = append(keys, key)
				}
			}
		}
		a.Selector.Dimensions[i].Keys = keys
	}
}

func (a *Artifacts) ResolveDimension(name string) (string, error) {
	if name == artifact.NameDimension {
		return artifact.NameDimension, nil
	}
	return a.AllDimensions.Resolve(name)
}

func (a *Artifacts) hasCollections() bool {
	return slices.ContainsFunc(a.DimensionDefinitions(), func(d *ArtifactDimension) bool { return !artifact.IsStaticDimension(d.Identifier) })
}

func (a *Artifacts) matchesAbsenceFilters(dims []*ArtifactDimension) bool {
	return !slices.ContainsFunc(a.Selector.Dimensions, func(filter ArtifactDimensionFilter) bool {
		return filter.Absent && slices.ContainsFunc(dims, func(d *ArtifactDimension) bool { return dimensionMatches(d, filter.Dimension) })
	})
}

func (a *Artifacts) matchesDimensionFilters(dims []*ArtifactDimension) bool {
	for _, filter := range a.Selector.Dimensions {
		if filter.Absent {
			if slices.ContainsFunc(dims, func(d *ArtifactDimension) bool { return dimensionMatches(d, filter.Dimension) }) {
				return false
			}
			continue
		}
		if filter.Keys != nil && len(filter.Keys) == 0 {
			return false
		}
		if !slices.ContainsFunc(dims, func(d *ArtifactDimension) bool { return dimensionMatches(d, filter.Dimension) }) {
			return false
		}
	}
	for _, group := range a.Selector.DimensionAlternatives {
		if !slices.ContainsFunc(dims, func(d *ArtifactDimension) bool {
			return slices.Contains(group, d.Identifier) || d.CollectionType != "" && slices.Contains(group, d.CollectionType)
		}) {
			return false
		}
	}
	return true
}

// ForDimensionKeys avoids expanding descendants when an ancestor artifact
// already supplies every key they could contribute. Keep descendants when
// their dimensions are needed to satisfy a filter.
func (a *Artifacts) ForDimensionKeys(dimension string) *Artifacts {
	if !a.hasCollections() || len(a.Selector.ExcludedURIs) > 0 {
		return a
	}
	return a.filter(func(candidate *Artifact) bool {
		childDims := collectionDimensions(candidate)
		for _, ancestor := range a.Entries {
			parentDims := collectionDimensions(ancestor)
			if len(ancestor.Path) > len(candidate.Path) || len(parentDims) > len(childDims) ||
				len(ancestor.Path) == len(candidate.Path) && len(parentDims) == len(childDims) {
				continue
			}
			if !slices.Equal(ancestor.Path, candidate.Path[:len(ancestor.Path)]) || !a.matchesDimensionFilters(parentDims) ||
				!slices.ContainsFunc(parentDims, func(d *ArtifactDimension) bool { return dimensionMatches(d, dimension) }) {
				continue
			}
			if slices.EqualFunc(parentDims, childDims[:len(parentDims)], func(a, b *ArtifactDimension) bool { return a.Identifier == b.Identifier }) {
				return false
			}
		}
		return true
	})
}

// ExpandDimensionKeys lists the keys represented in the selection for a
// dimension (by identifier or name), sorted with no duplicates. A static
// dimension's keys are read from the schema; a collection's are enumerated
// from its receivers, never from leaf values.
func (a *Artifacts) ExpandDimensionKeys(ctx context.Context, name string) ([]string, error) {
	dimension, err := a.ResolveDimension(name)
	if err != nil {
		return nil, err
	}
	if artifact.IsStaticDimension(dimension) {
		selected, err := a.FilterDimensions([]string{dimension}).SchemaSelection()
		if err != nil {
			return nil, err
		}
		var keys []string
		for _, entry := range selected.Entries {
			// A load failure the filter kept has no key of its own.
			if dimension == artifact.ModuleDimension && entry.Node != nil && entry.Node.MatrixShape.Module {
				keys = append(keys, entry.ModuleName)
			}
		}
		slices.Sort(keys)
		return slices.Compact(keys), nil
	}
	filtered, err := a.FilterDimensions([]string{dimension}).BindDimensions()
	if err != nil {
		return nil, err
	}
	expanded, err := filtered.ForDimensionKeys(dimension).Expand(ctx)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, item := range expanded.Entries {
		for _, key := range item.MatrixDimensionKeys() {
			if key.Dimension == dimension {
				keys = append(keys, key.Key)
			}
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

func (a *Artifacts) Items(ctx context.Context) ([]*Artifact, error) {
	expanded, err := a.Expand(ctx)
	if err != nil {
		return nil, err
	}
	return expanded.Entries, nil
}

// Expand evaluates only the collection receivers needed to enumerate selected
// keys. A leaf artifact's value remains deferred.
func (a *Artifacts) Expand(ctx context.Context) (*Artifacts, error) {
	bound, err := a.SchemaSelection()
	if err != nil {
		return nil, err
	}
	a = bound
	discovery, err := a.viewDiscovery()
	if err != nil {
		return nil, err
	}
	// Items that were listed under these key filters have the view that the
	// listing built. It could not be built again from them, as expanding an item
	// evaluates no collection.
	if len(discovery.rules) == 0 || a.listedUnder(discovery.rules) {
		return a.expand(ctx, artifactCollectionKeys)
	}
	ctx = dagql.WithResultScope(ctx, nil)
	discoveryCtx := context.WithValue(ctx, artifactViewDiscoveryKey{}, discovery)
	roots := a.CollectionRoots
	if roots == nil {
		catalog := &Artifacts{}
		catalog.SetCollectionRoots(a.Entries)
		roots = catalog.CollectionRoots
	}
	var filters []ArtifactDimensionFilter
	for _, rule := range discovery.rules {
		filters = append(filters, ArtifactDimensionFilter{Dimension: rule.Dimension, Keys: rule.Keys, MatrixKeys: rule.MatrixKeys})
	}
	rootsCtx := withArtifactReceivers(discoveryCtx)
	// Items being picked from by further keys evaluate no collection either, so
	// all of theirs are found from the roots.
	fromItems := slices.ContainsFunc(a.Entries, (*Artifact).IsCollectionItem)
	for _, root := range roots {
		if !a.matchesAbsenceFilters(root.DimensionDefinitions()) {
			continue
		}
		if !slices.ContainsFunc(filters, func(filter ArtifactDimensionFilter) bool {
			dimension := root.Node.CollectionDimension
			if fromItems {
				return dimensionMatches(dimension, filter.Dimension)
			}
			return filter.Dimension == dimension.Identifier && filter.Dimension != dimension.CollectionType
		}) {
			continue
		}
		if _, err := expandArtifactNode(rootsCtx, root.Node, root, filters, artifactCollectionKeys); err != nil {
			return nil, err
		}
	}
	expanded, err := a.expand(discoveryCtx, artifactCollectionKeys)
	if err != nil {
		return nil, err
	}
	view, err := discovery.buildView(ctx, roots)
	if err != nil {
		return nil, err
	}
	// Expanding the selection again under the view would list the same items
	// by evaluating every module's collections once more, under new call IDs.
	// The entries of the expansion that discovered them take the view; it
	// applies when their values are evaluated.
	for _, entry := range expanded.Entries {
		entry.View = view
	}
	return expanded, nil
}

// listedUnder reports whether every entry is an item that was listed under
// rules, and so has the view of that listing.
func (a *Artifacts) listedUnder(rules []artifactViewRule) bool {
	return len(a.Entries) > 0 && !slices.ContainsFunc(a.Entries, func(entry *Artifact) bool {
		return entry.View == nil || !slices.EqualFunc(entry.View.state.Rules, rules, artifactViewRule.equal)
	})
}

// artifactCollectionKeyFunc evaluates a collection receiver, never the item or leaf.
type artifactCollectionKeyFunc func(context.Context, *Artifact) ([]collectionKey, error)

func artifactCollectionKeys(ctx context.Context, artifact *Artifact) ([]collectionKey, error) {
	_, keys, err := artifactCollection(ctx, artifact)
	return keys, err
}

func artifactCollection(ctx context.Context, artifact *Artifact) (dagql.AnyObjectResult, []collectionKey, error) {
	ctx, err := artifact.WorkspaceContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	var value dagql.AnyObjectResult
	if err := artifact.Evaluate(ctx, &value); err != nil {
		return nil, nil, err
	}
	obj, ok := dagql.UnwrapAs[*ModuleObject](value)
	if !ok {
		return nil, nil, fmt.Errorf("returned %T instead of a collection", value.Unwrap())
	}
	artifactReceiversFrom(ctx).store(artifact, value)
	keys, err := obj.collectionKeys(ctx)
	return value, keys, err
}

// artifactReceivers holds the collection receivers that one expansion, or one
// asChecks, has already evaluated, so a deeper receiver or item evaluates from
// them instead of selecting every ancestor again from the root. All of them
// evaluate in the same context, and a receiver's value also depends on the
// workspace and view it evaluates in, so values are kept per receiver and per
// those. A receiver is known by what selecting it evaluates, not by its node:
// each artifact has its own copy of its node chain (see Artifact.Clone).
type artifactReceivers struct {
	mu     sync.Mutex
	paths  map[artifactReceiverStep]int
	values map[artifactReceiverKey]dagql.AnyObjectResult
	// fills is set when an evaluation first evaluates the collections it
	// selects through, once for all who share them.
	fills map[artifactReceiverKey]*artifactReceiverFill
}

// artifactReceiverFill is the one evaluation of a shared collection.
type artifactReceiverFill struct {
	once sync.Once
	err  error
}

// artifactReceiverStep is one node on the way to a receiver, below the path
// numbered parent: what dagqlValue selects the node by.
type artifactReceiverStep struct {
	parent int
	module *Module
	// root is the result ID of the live value a bound tree is rooted at.
	root uint64
	name string
	item bool
	key  string
}

type artifactReceiverKey struct {
	path             int
	workspace        *Workspace
	contextWorkspace *Workspace
	view             string
}

type artifactReceiversKey struct{}

func newArtifactReceivers() *artifactReceivers {
	return &artifactReceivers{
		paths:  map[artifactReceiverStep]int{},
		values: map[artifactReceiverKey]dagql.AnyObjectResult{},
	}
}

func withArtifactReceivers(ctx context.Context) context.Context {
	return context.WithValue(ctx, artifactReceiversKey{}, newArtifactReceivers())
}

// WithSharedArtifactCollections returns ctx under which evaluating artifacts
// evaluates each collection on their way once, and selects the rest of their
// paths, and their collection arguments, from it.
func WithSharedArtifactCollections(ctx context.Context) context.Context {
	receivers := newArtifactReceivers()
	receivers.fills = map[artifactReceiverKey]*artifactReceiverFill{}
	return context.WithValue(ctx, artifactReceiversKey{}, receivers)
}

func artifactReceiversFrom(ctx context.Context) *artifactReceivers {
	receivers, _ := ctx.Value(artifactReceiversKey{}).(*artifactReceivers)
	return receivers
}

// withoutArtifactReceivers keeps the calls made under ctx, module code among
// them, from reading or filling the receivers of the caller's evaluation.
func withoutArtifactReceivers(ctx context.Context) context.Context {
	return context.WithValue(ctx, artifactReceiversKey{}, (*artifactReceivers)(nil))
}

// key identifies node's value in a's workspace and view. It is false for a
// node that can't be identified, whose value is not kept. r.mu is held.
func (r *artifactReceivers) key(a *Artifact, node *ModTreeNode) (artifactReceiverKey, bool) {
	path, ok := r.path(node)
	key := artifactReceiverKey{path: path, workspace: a.Workspace.Self(), contextWorkspace: a.ContextWorkspace.Self()}
	if a.View != nil {
		key.view = a.View.encoded
	}
	return key, ok
}

// path numbers the way from the root to node. r.mu is held.
func (r *artifactReceivers) path(node *ModTreeNode) (int, bool) {
	if node == nil {
		return 0, true
	}
	parent, ok := r.path(node.Parent)
	if !ok {
		return 0, false
	}
	step := artifactReceiverStep{parent: parent, module: node.Module.Self(), name: node.Name}
	if node.RootValue != nil {
		id, err := node.RootValue.ID()
		if err != nil {
			return 0, false
		}
		step.root = id.EngineResultID()
	}
	if node.CollectionKey != nil {
		step.item, step.key = true, *node.CollectionKey
	}
	path, ok := r.paths[step]
	if !ok {
		path = len(r.paths) + 1
		r.paths[step] = path
	}
	return path, true
}

func (r *artifactReceivers) store(a *Artifact, value dagql.AnyObjectResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if key, ok := r.key(a, a.Node); ok {
		r.values[key] = value
	}
}

func (r *artifactReceivers) load(a *Artifact, node *ModTreeNode) (dagql.AnyObjectResult, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key, ok := r.key(a, node)
	if !ok {
		return nil, false
	}
	value, ok := r.values[key]
	return value, ok
}

// fill evaluates and keeps the collections that a selects through, outermost
// first so that each starts from the one above it. A collection that fails to
// evaluate is not evaluated again: its error is that of everything under it.
func (r *artifactReceivers) fill(ctx context.Context, a *Artifact) error {
	if r.fills == nil {
		return nil
	}
	var collections []*ModTreeNode
	for node := a.Node; node != nil && node.Parent != nil; node = node.Parent {
		if node.CollectionKey != nil {
			collections = append(collections, node.Parent)
		}
	}
	for _, node := range slices.Backward(collections) {
		r.mu.Lock()
		key, ok := r.key(a, node)
		fill := r.fills[key]
		if ok && fill == nil {
			fill = &artifactReceiverFill{}
			r.fills[key] = fill
		}
		r.mu.Unlock()
		if !ok {
			continue
		}
		fill.once.Do(func() {
			receiver := &Artifact{Node: node, Workspace: a.Workspace, ContextWorkspace: a.ContextWorkspace, View: a.View}
			var value dagql.AnyObjectResult
			if fill.err = receiver.Evaluate(ctx, &value); fill.err == nil {
				r.store(receiver, value)
			}
		})
		if fill.err != nil {
			return fill.err
		}
	}
	return nil
}

func (a *Artifacts) expand(ctx context.Context, collectionKeys artifactCollectionKeyFunc) (*Artifacts, error) {
	if len(a.Selector.ExcludedURIs) > 0 {
		included := a.filter(func(*Artifact) bool { return true })
		included.Selector.ExcludedURIs = nil
		result, err := included.expand(ctx, collectionKeys)
		if err != nil {
			return nil, err
		}
		for _, uri := range a.Selector.ExcludedURIs {
			address, err := dagaddress.Parse(uri)
			if err != nil {
				return nil, err
			}
			// Match the exclusion with its own selector. The entries already
			// satisfy the inclusion filters.
			excluded, err := (&Artifacts{Entries: result.Entries, AllDimensions: a.AllDimensions, AllPaths: a.AllPaths}).filterURI(address, true)
			if err != nil {
				return nil, err
			}
			excluded, err = excluded.expand(ctx, collectionKeys)
			if err != nil {
				return nil, err
			}
			identities := map[string]bool{}
			for _, artifact := range excluded.Entries {
				id, err := artifact.identity()
				if err != nil {
					return nil, err
				}
				identities[id] = true
			}
			var identityErr error
			result = result.filter(func(artifact *Artifact) bool {
				id, err := artifact.identity()
				if err != nil {
					identityErr = err
				}
				return !identities[id]
			})
			if identityErr != nil {
				return nil, identityErr
			}
		}
		result.Selector.ExcludedURIs = slices.Clone(a.Selector.ExcludedURIs)
		return result, nil
	}
	bound, err := a.ItemSchema()
	if err != nil {
		return nil, err
	}
	if !bound.hasCollections() {
		for _, item := range bound.Entries {
			item.setStaticDimensions()
		}
		return bound, nil
	}
	result := &Artifacts{Entries: []*Artifact{}, Selector: bound.Selector, AllDimensions: bound.AllDimensions, AllPaths: bound.AllPaths, CompleteSchema: bound.CompleteSchema, CollectionRoots: bound.CollectionRoots}
	names := bound.displayNames()
	ctx = withArtifactReceivers(ctx)
	// Each worker owns one slot; flatten only after all workers finish so
	// discovery order is independent of evaluation completion order.
	entries := make([][]*Artifact, len(bound.Entries))
	group, ctx := errgroup.WithContext(ctx)
	for i, template := range bound.Entries {
		group.Go(func() error {
			nodes, err := expandArtifactNode(ctx, template.Node, template, bound.Selector.Dimensions, collectionKeys)
			if err != nil {
				return err
			}
			templateNames := dimensionNames(names, template)
			for _, node := range nodes {
				item := *template
				item.Node = node
				item.DimensionKeys = []*ArtifactDimensionKey{}
				for n := node; n != nil; n = n.Parent {
					if n.CollectionDimension != nil && n.CollectionKey != nil {
						item.DimensionKeys = append(item.DimensionKeys, &ArtifactDimensionKey{Dimension: n.CollectionDimension.Identifier, Key: n.coordinateKey(*n.CollectionKey)})
					}
				}
				slices.Reverse(item.DimensionKeys)
				item.setStaticDimensions()
				item.DimensionNames = templateNames
				entries[i] = append(entries[i], item.Clone())
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	for _, items := range entries {
		result.Entries = append(result.Entries, items...)
	}
	return result, nil
}

func artifactIdentity(artifact *Artifact) string {
	// Identity uses exact dimension identifiers, independent of display aliases.
	encoded, _ := json.Marshal(struct {
		Module, Type string
		Path         []string
		Keys         []*ArtifactDimensionKey
	}{artifact.ModuleName, artifact.TypeName, artifact.Path, artifact.DimensionKeys})
	return string(encoded)
}

func (a *Artifacts) hasExactPath(path []string) bool {
	joined := strings.Join(path, "/")
	return slices.Contains(a.Selector.CollectionPaths, joined)
}

func (a *Artifacts) selectsDimension(id string) bool {
	if slices.ContainsFunc(a.Selector.Dimensions, func(d ArtifactDimensionFilter) bool { return !d.Absent && d.Dimension == id }) {
		return true
	}
	return slices.ContainsFunc(a.Selector.DimensionAlternatives, func(group []string) bool { return slices.Contains(group, id) })
}

// expandArtifactNode enumerates the keys of node's collections. Each
// collection receiver evaluates like template: in its workspace or context
// workspace.
func expandArtifactNode(ctx context.Context, node *ModTreeNode, template *Artifact, filters []ArtifactDimensionFilter, collectionKeys artifactCollectionKeyFunc) ([]*ModTreeNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node == nil {
		return []*ModTreeNode{nil}, nil
	}
	if slices.ContainsFunc(filters, func(filter ArtifactDimensionFilter) bool {
		if !dimensionMatches(node.CollectionDimension, filter.Dimension) {
			return false
		}
		if filter.Absent {
			return true
		}
		prefix := node.filterKey("", filter.MatrixKeys)
		return prefix != "" && filter.Keys != nil && !slices.ContainsFunc(filter.Keys, func(key string) bool {
			return strings.HasPrefix(key, prefix)
		})
	}) {
		return nil, nil
	}
	parents, err := expandArtifactNode(ctx, node.Parent, template, filters, collectionKeys)
	if err != nil {
		return nil, err
	}
	var expanded []*ModTreeNode
	if node.CollectionDimension == nil || node.CollectionKey != nil {
		if node.CollectionDimension != nil && slices.ContainsFunc(filters, func(filter ArtifactDimensionFilter) bool {
			return dimensionMatches(node.CollectionDimension, filter.Dimension) && filter.Keys != nil && !slices.Contains(filter.Keys, node.filterKey(*node.CollectionKey, filter.MatrixKeys))
		}) {
			return nil, nil
		}
		for _, parent := range parents {
			copy := *node
			copy.Parent = parent
			expanded = append(expanded, &copy)
		}
		return expanded, nil
	}

	// Parent items are independent collection receivers. Preserve their order
	// and each receiver's key order, even when they finish out of order.
	children := make([][]*ModTreeNode, len(parents))
	group, ctx := errgroup.WithContext(ctx)
	for i, parent := range parents {
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			receiver := &Artifact{Node: parent, Workspace: template.Workspace, ContextWorkspace: template.ContextWorkspace, View: template.View}
			var keys []collectionKey
			var err error
			if discovery, ok := ctx.Value(artifactViewDiscoveryKey{}).(*artifactViewDiscovery); ok {
				var value dagql.AnyObjectResult
				value, keys, err = artifactCollection(ctx, receiver)
				if err == nil {
					err = discovery.record(ctx, value, node, keys)
				}
			} else {
				keys, err = collectionKeys(ctx, receiver)
			}
			if err != nil {
				return fmt.Errorf("dimension %q: %w", node.CollectionDimension.Identifier, err)
			}
			for _, key := range keys {
				keep := true
				for _, filter := range filters {
					if dimensionMatches(node.CollectionDimension, filter.Dimension) && filter.Keys != nil && !slices.Contains(filter.Keys, node.filterKey(key.text, filter.MatrixKeys)) {
						keep = false
					}
				}
				if keep {
					copy := *node
					copy.Parent = parent
					copy.CollectionKey = &key.text
					children[i] = append(children[i], &copy)
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	for _, nodes := range children {
		expanded = append(expanded, nodes...)
	}
	return expanded, nil
}

func walkArtifactNodes(ctx context.Context, node *ModTreeNode, visit func(*ModTreeNode), visiting map[string]bool) error {
	typ := node.Type.Self()
	if typ == nil || typ.Optional || typ.Kind != TypeDefKindObject {
		return nil
	}
	obj := node.ObjectType()
	if mod := node.OriginalModule.Self(); mod != nil {
		if full, ok := mod.objectTypeDefResultByName(obj.Name); ok {
			node.Type = full
		}
	}
	// An engine object root can have a synthetic parent for its artifact address.
	if node.Parent != nil && node.RootValue == nil && node.CollectionDimension == nil {
		parent := node.Parent.ObjectType()
		if (parent == nil || parent.SourceModuleName == "") && !slices.ContainsFunc(node.Directives, isArtifactDirective) {
			return nil
		}
	}
	node = projectArtifactNode(node)
	obj = node.ObjectType()
	visit(node)
	// A collection of core objects, such as Files, contributes its items and
	// nothing under them. A module's type definition can spell out functions of
	// a core object (the SDKs emit the name only), but they are not the core
	// object's, so that the matrices that start with a core type can come from
	// the engine's own trees (WorkspaceSDK.generate) and from a module's items
	// alike, whichever module that is.
	if node.CollectionDimension != nil && obj.SourceModuleName == "" {
		return nil
	}
	if visiting[obj.Name] {
		if node.CollectionDimension != nil {
			return validateArtifactCollectionRoute(node, obj.Name)
		}
		return nil
	}
	visiting[obj.Name] = true
	defer delete(visiting, obj.Name)
	members, err := obj.CollectionMembers()
	if err != nil {
		return err
	}
	if members != nil {
		dimension, err := artifactCollectionDimension(node, obj.Name, members.Get)
		if err != nil {
			return err
		}
		item := &ModTreeNode{Parent: node, Name: "get", Type: members.Get.ReturnType, Description: members.Get.Description,
			Module: node.Module, OriginalModule: node.OriginalModule, DagqlServer: node.DagqlServer, CollectionDimension: dimension, types: node.types}
		if err := walkArtifactNodes(ctx, item, visit, visiting); err != nil {
			return err
		}
		for _, fn := range obj.Functions {
			if fn.Self().Name == members.Get.Name {
				continue
			}
			child, err := node.Child(ctx, fn.Self().Name)
			if err != nil {
				return err
			}
			if child != nil {
				if err := walkArtifactNodes(ctx, child, visit, visiting); err != nil {
					return err
				}
			}
		}
		return nil
	}
	children, err := node.Children(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, child := range children {
		if seen[child.Name] {
			continue
		}
		seen[child.Name] = true
		if err := walkArtifactNodes(ctx, child, visit, visiting); err != nil {
			return err
		}
	}
	return nil
}

// artifactCollectionDimension builds a collection dimension with current CLI names.
func artifactCollectionDimension(node *ModTreeNode, typ string, get *Function) (*ArtifactDimension, error) {
	item := get.ReturnType.Self().AsObject.Value.Self()
	collection := flattening.Collection{
		Type:           typ,
		ItemType:       item.Name,
		KeyName:        get.Args[0].Self().Name,
		KeyDescription: get.Args[0].Self().Description,
		OwnItem:        node.ownsCollectionItem(node.ObjectType(), item),
	}
	if err := validateArtifactCollectionRoute(node, collection.Type); err != nil {
		return nil, err
	}
	return (*ArtifactDimension)(collection.CanonicalDimension()), nil
}

// ownsCollectionItem reports whether item is the own item type of the
// collection type: the module that defines the collection type also defines
// item, and defines no other collection type whose items are item. The
// collection's label then follows from its own module's types alone, whichever
// other modules a session loads. A collection of core items, such as Files, has
// no module's item type, so its label is its collection type's.
func (node *ModTreeNode) ownsCollectionItem(collection, item *ObjectTypeDef) bool {
	module := collection.SourceModuleName
	if item.SourceModuleName != module {
		return false
	}
	for _, def := range node.types {
		if !def.Self().AsObject.Valid {
			continue
		}
		other := def.Self().AsObject.Value.Self()
		if other.Name == collection.Name || other.SourceModuleName != module {
			continue
		}
		// A type that is no valid collection has no items to share.
		members, err := other.CollectionMembers()
		if err != nil || members == nil {
			continue
		}
		if members.Get.ReturnType.Self().AsObject.Value.Self().Name == item.Name {
			return false
		}
	}
	return true
}

// validateArtifactCollectionRoute rejects repeated item lookups for one collection type.
func validateArtifactCollectionRoute(node *ModTreeNode, typ string) error {
	for ancestor := node; ancestor != nil; ancestor = ancestor.Parent {
		if ancestor.CollectionDimension != nil && ancestor.CollectionDimension.CollectionType == typ {
			return fmt.Errorf("collection type %s repeats on one artifact route", typ)
		}
	}
	return nil
}

// Projection changes workspace metadata, not the module function's contract.
// Evaluating the source node still calls the original LLM field.
func projectArtifactNode(node *ModTreeNode) *ModTreeNode {
	if node == nil || node.ObjectType() == nil || node.ObjectType().Name != "LLM" || !slices.Contains(node.Directives, "agent") {
		return node
	}
	if typ, ok := node.types["Expertise"]; ok {
		node = node.Clone()
		node.Type = typ
	}
	return node
}

// ItemSchema selects the routes that items can expand without reading collection keys.
func (a *Artifacts) ItemSchema() (*Artifacts, error) {
	bound, err := a.SchemaSelection()
	if err != nil {
		return nil, err
	}
	if len(bound.Selector.CollectionPaths) > 0 {
		// An exact path selects the collection itself unless its item dimension was requested.
		bound.Entries = slices.DeleteFunc(bound.Entries, func(item *Artifact) bool {
			if item.Node == nil || item.Node.CollectionDimension == nil || !bound.hasExactPath(item.Path) {
				return false
			}
			d := item.Node.CollectionDimension
			return !bound.selectsDimension(d.Identifier) && !bound.selectsDimension(d.CollectionType)
		})
	}
	return bound, nil
}

// SchemaSelection applies module, type, and presence filters without loading collection keys.
func (a *Artifacts) SchemaSelection() (*Artifacts, error) {
	bound, err := a.BindDimensions()
	if err != nil {
		return nil, err
	}
	for _, filter := range bound.Selector.Dimensions {
		if filter.Absent && slices.ContainsFunc(bound.Selector.Dimensions, func(other ArtifactDimensionFilter) bool {
			return !other.Absent && other.Dimension == filter.Dimension
		}) {
			return bound.filter(func(*Artifact) bool { return false }), nil
		}
	}
	return bound.filter(func(item *Artifact) bool {
		has := func(id string) bool {
			return item.hasDimension(id)
		}
		for _, filter := range bound.Selector.Dimensions {
			if filter.Absent {
				if item.LoadFailure != nil && filter.Dimension != artifact.ModuleDimension && filter.Dimension != artifact.NameDimension {
					if bound.exact {
						return false
					}
					continue
				}
				if has(filter.Dimension) {
					return false
				}
				continue
			}
			if filter.Keys != nil && len(filter.Keys) == 0 {
				return false
			}
			matched := has(filter.Dimension) && (!artifact.IsStaticDimension(filter.Dimension) || filter.Keys == nil ||
				filter.Dimension == artifact.ModuleDimension && !filter.MatrixKeys && moduleKeysMatch(filter.Keys, item.ModuleName) ||
				slices.Contains(filter.Keys, item.StaticDimensionKey(filter.Dimension)))
			if !matched && (bound.exact || !item.mayHaveDimension(filter.Dimension, filter.Keys)) {
				return false
			}
		}
		for _, group := range bound.Selector.DimensionAlternatives {
			if !slices.ContainsFunc(group, func(id string) bool {
				return has(id) || !bound.exact && item.mayHaveDimension(id, nil)
			}) {
				return false
			}
		}
		return true
	}), nil
}

func (a *Artifact) setStaticDimensions() {
	keys := make([]flattening.Coordinate, 0, len(a.DimensionKeys))
	for _, key := range a.DimensionKeys {
		keys = append(keys, flattening.Coordinate{Dimension: key.Dimension, Key: key.Key})
	}
	coordinates := flattening.Coordinates(a.ModuleName, a.Path, a.TypeName, keys)
	a.DimensionKeys = make([]*ArtifactDimensionKey, 0, len(coordinates))
	for _, key := range coordinates {
		a.DimensionKeys = append(a.DimensionKeys, &ArtifactDimensionKey{Dimension: key.Dimension, Key: key.Key})
	}
}

func collectionDimensions(a *Artifact) []*ArtifactDimension {
	return slices.DeleteFunc(a.DimensionDefinitions(), func(d *ArtifactDimension) bool { return artifact.IsStaticDimension(d.Identifier) })
}

func (a *Artifact) StaticDimensionKey(dimension string) string {
	if dimension == artifact.ModuleDimension {
		return a.ModuleName
	}
	if dimension == artifact.NameDimension {
		coordinates := a.CanonicalCoordinates()
		return coordinates[len(coordinates)-1].Key
	}
	return strings.Join(a.Path, "/")
}
