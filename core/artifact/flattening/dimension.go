package flattening

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

const ModuleDimension = "module"

// IsStaticDimension identifies keys available without loading collections.
func IsStaticDimension(identifier string) bool {
	return identifier == ModuleDimension || identifier == NameDimension || strings.HasPrefix(identifier, "type:")
}

// Dimension describes a schema axis, independent of its runtime keys.
type Dimension struct {
	Kind           string
	CollectionType string
	Identifier     string
	Name           string
	QualifiedName  string
	ItemType       string
	KeyName        string
	KeyDescription string
	// OwnItem reports that a collection dimension's item type is its collection
	// type's own: the module that defines the collection type also defines the
	// item type, and no other collection type of that module has the same item
	// type. NameDimensions labels such a dimension by its item type and every
	// other collection dimension by its collection type, so a label depends only
	// on the modules that define the two types, not on what else is loaded.
	OwnItem bool
}

// Dimensions is the set of dimensions in a selected schema scope.
type Dimensions []*Dimension

// Union combines dimension sets, sorted by identifier.
func Union(sets ...Dimensions) Dimensions {
	byID := map[string]*Dimension{}
	for _, set := range sets {
		for _, dim := range set {
			byID[dim.Identifier] = dim
		}
	}
	result := make(Dimensions, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		result = append(result, byID[id])
	}
	return result
}

// NameDimensions labels each collection dimension: by its item type when it has
// its own item type (Dimension.OwnItem), otherwise by its collection type. A
// label that another label or a reserved name already holds falls back to the
// collection type, and a conflict that remains is an error.
func NameDimensions(dimensions Dimensions) (Dimensions, error) {
	result := make(Dimensions, len(dimensions))
	canonical := make([]bool, len(dimensions))
	fallback := make([]bool, len(dimensions))
	for i, dimension := range dimensions {
		copy := *dimension
		result[i] = &copy
		canonical[i] = copy.Kind == "COLLECTION" && copy.CollectionType != "" && copy.Identifier == copy.CollectionType
		if canonical[i] {
			copy.Name = latestName(copy.ItemType)
			if !copy.OwnItem {
				copy.Name = latestName(copy.CollectionType)
				fallback[i] = true
			}
			copy.QualifiedName = copy.Identifier
		}
	}
	for {
		groups := map[string][]int{ModuleDimension: {-1}, NameDimension: {-1}}
		for i, dimension := range result {
			if canonical[i] {
				groups[dimension.Name] = append(groups[dimension.Name], i)
			}
		}
		conflicts := []string{}
		changed := false
		for _, name := range slices.Sorted(maps.Keys(groups)) {
			group := groups[name]
			if len(group) < 2 {
				continue
			}
			conflicts = append(conflicts, name)
			for _, i := range group {
				if i >= 0 && !fallback[i] {
					result[i].Name = latestName(result[i].CollectionType)
					fallback[i] = true
					changed = true
				}
			}
		}
		if len(conflicts) == 0 {
			for i, dimension := range result {
				if !canonical[i] {
					continue
				}
				for j, other := range result {
					if canonical[j] && dimension.Identifier != other.Identifier && dimension.Name == other.Identifier {
						return nil, fmt.Errorf("dimension name %q conflicts with collection identifier %s", dimension.Name, other.Identifier)
					}
				}
			}
			slices.SortFunc(result, func(a, b *Dimension) int { return strings.Compare(a.Identifier, b.Identifier) })
			return result, nil
		}
		if !changed {
			return nil, fmt.Errorf("conflicting dimension names after collection type fallback: %s", strings.Join(conflicts, ", "))
		}
	}
}

// Names lists selectors in order of increasing qualification.
func (dims Dimensions) Names(dim *Dimension, wholeCollection bool) []string {
	if IsStaticDimension(dim.Identifier) {
		return []string{dim.Name, dim.QualifiedName}
	}
	if dim.CollectionType != "" && dim.Identifier == dim.CollectionType {
		if wholeCollection {
			return []string{dim.QualifiedName}
		}
		return []string{dim.Name, dim.QualifiedName}
	}
	path := strings.Split(strings.TrimPrefix(dim.Identifier, "/"), "/")
	module := path[0]
	item := strings.TrimPrefix(dim.Name, module+"-")
	if wholeCollection {
		if len(path) == 1 {
			return []string{module}
		}
		item = path[len(path)-1]
	}
	var names []string
	add := func(qualifiers []string) {
		parts := append([]string{module}, qualifiers...)
		parts = append(parts, item)
		name := strings.Join(parts, "-")
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	add(nil)
	if len(path) == 1 {
		return names
	}
	var local []string
	for i := 1; i < len(path)-1; i++ {
		parent := strings.Join(path[:i+1], "/")
		if !slices.ContainsFunc(dims, func(d *Dimension) bool { return strings.TrimPrefix(d.Identifier, "/") == parent }) {
			local = append(local, path[i])
		}
	}
	for i := len(local) - 1; i >= 0; i-- {
		add(local[i:])
	}
	for _, context := range [][]string{path[1 : len(path)-1], path[1:]} {
		for i := len(context) - 1; i >= 0; i-- {
			add(context[i:])
		}
	}
	return names
}

// Resolve binds an identifier or alias. Collection aliases take priority over
// type aliases, and a collection's item type name is an alias of the collection
// when it is the only one that has it. Unknown names match no artifacts.
func (dims Dimensions) Resolve(name string) (string, error) {
	for _, dim := range dims {
		if dim.Identifier == name {
			return name, nil
		}
	}
	var canonical []string
	for _, dim := range dims {
		if dim.Kind == "COLLECTION" && dim.Identifier == dim.CollectionType && dim.Name == name {
			canonical = append(canonical, dim.Identifier)
		}
	}
	if len(canonical) == 1 {
		return canonical[0], nil
	}
	if len(canonical) > 1 {
		return "", fmt.Errorf("ambiguous dimension %q: use %s", name, strings.Join(canonical, " or "))
	}
	// A collection labelled by its collection type, because its item type is
	// not its own, answers to its item type's name too when no other collection
	// does. Before an item type was labelled by the modules that define it, a
	// collection took that name whenever it was the only one to have it, and
	// inputs such as ?file=one still say it. With two such collections the name
	// is the type's, as it was when both fell back to their collection types.
	var aliased []string
	for _, dim := range dims {
		if dim.Kind == "COLLECTION" && dim.Identifier == dim.CollectionType && !dim.OwnItem && latestName(dim.ItemType) == name {
			aliased = append(aliased, dim.Identifier)
		}
	}
	if len(aliased) == 1 {
		return aliased[0], nil
	}
	var matches, types []string
	qualified := slices.ContainsFunc(dims, func(d *Dimension) bool { return d.QualifiedName == name })
	for _, dim := range dims {
		if qualified && dim.QualifiedName != name {
			continue
		}
		matchesName := dim.Name == name || dim.QualifiedName == name || slices.Contains(dims.Names(dim, false), name)
		if !matchesName && !IsStaticDimension(dim.Identifier) {
			matchesName = slices.Contains(dims.Names(dim, true), name)
		}
		if matchesName {
			if dim.Kind == "TYPE" {
				types = append(types, dim.Identifier)
			} else {
				matches = append(matches, dim.Identifier)
			}
		}
	}
	if len(matches) == 0 {
		matches = types
	}
	switch len(matches) {
	case 0:
		return name, nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous dimension %q: use %s", name, strings.Join(matches, " or "))
	}
}

// DisplayName returns the shortest unambiguous name for a dimension.
func (dims Dimensions) DisplayName(dim *Dimension) string {
	for _, alias := range append([]string{dim.Name}, dims.Names(dim, false)...) {
		if id, err := dims.Resolve(alias); err == nil && id == dim.Identifier {
			return alias
		}
	}
	return dim.Identifier
}
