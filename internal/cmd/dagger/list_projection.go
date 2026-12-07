package daggercmd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
)

// This is schema metadata. Reading it must not construct collections.
type artifactListPath struct {
	URI        string
	ModuleName string
	Name       string
	LoadError  string
	Dimensions []string
}

func readArtifactListPaths(ctx context.Context, dag *dagger.Client, selection *core.Artifacts) ([]artifactListPath, error) {
	id, err := selection.ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct {
			PathDefinitions []artifactListPath
			Types           []struct{ Name string }
		}
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query($id: ID!) { node(id: $id) { ... on Artifacts {
  types { name }
  pathDefinitions(typeAssertion: true) { uri dimensions loadError moduleName }
} } }`, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	for i := range response.Node.PathDefinitions {
		path := &response.Node.PathDefinitions[i]
		addr, err := dagaddress.Parse(path.URI)
		if err != nil {
			return nil, err
		}
		for _, typ := range response.Node.Types {
			id := "type:" + typ.Name
			if slices.Contains(addr.Types, cliName(typ.Name)) && !slices.Contains(path.Dimensions, id) {
				path.Dimensions = append(path.Dimensions, id)
			}
		}
	}
	return response.Node.PathDefinitions, nil
}

// Collection keys can select the item and its descendants. Omit the item's
// type key only when no other schema path matches those collection dimensions.
// Empty collections count too. Cache the proof per path and dimension set.
func omitCollectionTypeKeys(items []listedArtifact, paths []artifactListPath) error {
	addresses := make([]*dagaddress.Address, len(paths))
	for i, path := range paths {
		addr, err := dagaddress.Parse(path.URI)
		if err != nil {
			return err
		}
		addresses[i] = addr
	}
	cache := map[string]bool{}
	for i, item := range items {
		if !item.CollectionItem {
			continue
		}
		var dimensions []string
		for _, key := range itemDimensionFilters(item) {
			if !strings.HasPrefix(key.Dimension, "type:") {
				dimensions = append(dimensions, key.Dimension)
			}
		}
		if len(dimensions) == 0 {
			continue
		}
		slices.Sort(dimensions)
		dimensions = slices.Compact(dimensions)
		itemPath := item.fullPath()
		cacheKey := itemPath + "\x00" + strings.Join(dimensions, "\x00")
		if omit, ok := cache[cacheKey]; ok {
			items[i].OmitTypeKey = omit
			continue
		}
		matched, safe := false, true
		for j, path := range paths {
			if slices.ContainsFunc(dimensions, func(d string) bool { return !slices.Contains(path.Dimensions, d) }) {
				continue
			}
			candidate := addresses[j].ArtifactPath(addresses[j].Types...)
			if candidate != itemPath && !strings.HasPrefix(candidate, itemPath+"/") {
				safe = false
				break
			}
			matched = true
		}
		cache[cacheKey] = matched && safe
		items[i].OmitTypeKey = matched && safe
	}
	return nil
}

// Runtime key values do not affect this schema proof. Share it across expanded
// rows, while preserving module values and the exact target type and path.
func omitArtifactCLITypeKeys(items []listedArtifact, index artifactNameIndex, types []string) {
	cache := map[string]bool{}
	for i, item := range items {
		if item.CollectionItem {
			continue
		}
		filters := itemDimensionFilters(item)
		for j := range filters {
			if !artifact.IsStaticDimension(filters[j].Dimension) {
				filters[j].Key, filters[j].HasKey = "", false
			}
		}
		slices.SortFunc(filters, func(a, b dagaddress.Pair) int {
			if order := strings.Compare(a.Dimension, b.Dimension); order != 0 {
				return order
			}
			return strings.Compare(a.Key, b.Key)
		})
		encoded, _ := json.Marshal(slices.Compact(filters))
		key := string(encoded)
		omit, ok := cache[key]
		if !ok {
			omit = canOmitArtifactCLITypeKey(item, index, types)
			cache[key] = omit
		}
		items[i].OmitCLITypeKey = omit
	}
}

// Prove redundancy against the full workspace schema and the command's fixed
// type scope. Keep module and collection selectors, including every key value.
// Input filters and runtime collection sizes cannot narrow this proof.
func canOmitArtifactCLITypeKey(item listedArtifact, index artifactNameIndex, types []string) bool {
	if item.CollectionItem {
		return false // Collection projection uses omitCollectionTypeKeys instead.
	}
	var target dagaddress.Pair
	var filters []dagaddress.Pair
	for _, filter := range itemDimensionFilters(item) {
		if strings.HasPrefix(filter.Dimension, "type:") {
			if target.Dimension != "" && target != filter || !filter.HasKey {
				return false
			}
			target = filter
		} else {
			filters = append(filters, filter)
		}
	}
	if target.Dimension == "" || len(filters) == 0 {
		return false
	}
	matched := false
	for dimension := range index {
		if len(types) > 0 && !slices.Contains(types, strings.TrimPrefix(dimension, "type:")) {
			continue
		}
		for _, key := range index.candidates(dimension, filters) {
			if dimension != target.Dimension || key != target.Key {
				return false
			}
			matched = true
		}
	}
	return matched
}

func prepareCanonicalArtifactCLIPaths(items []listedArtifact, paths []artifactListPath, types []string) error {
	addresses := make([]*dagaddress.Address, len(paths))
	for i, path := range paths {
		address, err := dagaddress.Parse(path.URI)
		if err != nil {
			return err
		}
		addresses[i] = address
	}
	cache := map[string]bool{}
	for i := range items {
		item := &items[i]
		item.CLIPath = ""
		if item.Coordinates == nil || item.OmitCLITypeKey || item.CollectionItem && item.OmitTypeKey {
			continue
		}
		var module, name, typ string
		var dimensions []string
		for _, coordinate := range item.Coordinates {
			switch coordinate.Dimension {
			case artifact.ModuleDimension:
				module = coordinate.Key
			case artifact.NameDimension:
				name = coordinate.Key
			default:
				dimensions = append(dimensions, coordinate.Dimension)
			}
		}
		dimensions = append(dimensions, item.Presence...)
		slices.Sort(dimensions)
		dimensions = slices.Compact(dimensions)
		for _, coordinate := range item.DimensionKeys {
			if strings.HasPrefix(coordinate.Dimension, "type:") {
				typ = strings.TrimPrefix(coordinate.Dimension, "type:")
			}
		}
		fullPath := item.fullPath()
		selector := canonicalArtifactCLISelector{module: module, name: name, typ: typ, fullPath: fullPath, dimensions: dimensions}
		encoded, _ := json.Marshal([]any{module, name, typ, fullPath, dimensions})
		key := string(encoded)
		needPath, cached := cache[key]
		if !cached {
			needPath = selector.needsPath(paths, addresses, types)
			cache[key] = needPath
		}
		if needPath {
			if typ == "" {
				return fmt.Errorf("artifact %q has no type for an exact CLI selector", item.URI)
			}
			item.CLIPath = (&dagaddress.Address{Types: []string{cliName(typ)}, Path: fullPath, Query: []dagaddress.Pair{{Dimension: "type:" + typ, Key: "/" + fullPath, HasKey: true}}}).String()
		}
	}
	return nil
}

type canonicalArtifactCLISelector struct {
	module, name, typ, fullPath string
	dimensions                  []string
}

func (selector canonicalArtifactCLISelector) needsPath(paths []artifactListPath, addresses []*dagaddress.Address, types []string) bool {
	matched := false
	for j, path := range paths {
		if selector.module != "" && path.ModuleName != "" && path.ModuleName != selector.module {
			continue
		}
		if slices.ContainsFunc(selector.dimensions, func(id string) bool { return !slices.Contains(path.Dimensions, id) }) {
			continue
		}
		var candidateType string
		for _, id := range path.Dimensions {
			if strings.HasPrefix(id, "type:") {
				candidateType = strings.TrimPrefix(id, "type:")
			}
		}
		if len(types) > 0 && candidateType != "" && !slices.Contains(types, candidateType) {
			continue
		}
		if path.Name != "" && path.Name != selector.name {
			continue
		}
		candidate := addresses[j].ArtifactPath(addresses[j].Types...)
		if path.Name == "" && selector.name != "." {
			fields := strings.Split(selector.name, ".")
			parts := strings.Split(candidate, "/")
			if len(parts) < len(fields) {
				continue
			}
			tail := parts[len(parts)-len(fields):]
			if !slices.EqualFunc(tail, fields, func(part, field string) bool {
				return part == cliName(field) || part == legacyCLIName(field)
			}) {
				continue
			}
		}
		if path.ModuleName != selector.module || candidateType != selector.typ || candidate != selector.fullPath {
			return true
		}
		matched = true
	}
	return !matched
}
