package daggercmd

import (
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/spf13/cobra"
)

func artifactTableNames(cmd *cobra.Command, definitions artifact.Dimensions) map[string]string {
	names := map[string]string{}
	for id, allocated := range artifactDimensionFlagNames(cmd, definitions) {
		names[id] = allocated.Key
	}
	for _, dimension := range definitions {
		if dimension.Kind == "COLLECTION" && dimension.Identifier == dimension.CollectionType {
			names[dimension.Identifier] = dimension.Name
		}
	}
	return names
}

func prepareArtifactOutputWithSchema(cmd *cobra.Command, items []listedArtifact, definitions artifact.Dimensions, paths []artifactListPath) (map[string]string, error) {
	format, _ := cmd.Flags().GetString("format")
	if len(items) == 0 || format == "link" {
		return nil, nil
	}
	if format != "cli" {
		return artifactTableNames(cmd, definitions), nil
	}
	names := map[string]string{}
	presence := map[string]string{}
	for id, allocated := range artifactDimensionFlagNames(cmd, definitions) {
		names[id], presence[id] = allocated.Key, allocated.Presence
	}
	index, err := newArtifactNameIndex(paths)
	if err != nil {
		return nil, err
	}
	if err := omitCollectionTypeKeys(items, paths); err != nil {
		return nil, err
	}
	types := artifactCLIOutputTypes(cmd, definitions)
	omitArtifactCLITypeKeys(items, index, types)
	if err := prepareCanonicalArtifactCLIPaths(items, paths, types); err != nil {
		return nil, err
	}

	moduleFlags := artifactModuleFlagNames(cmd, definitions, artifactPathModules(paths))
	shortNames := map[string]string{}
	for i := range items {
		item := &items[i]
		filters := itemDimensionFilters(*item)
		item.DisplayKeys, item.PresenceNames = map[string]string{}, presence
		for _, key := range item.DimensionKeys {
			if key.Dimension == artifact.ModuleDimension {
				item.ModuleFlag = moduleFlags[key.Key]
			}
			if item.Coordinates == nil && strings.HasPrefix(key.Dimension, "type:") {
				var ids []string
				for _, filter := range filters {
					ids = append(ids, filter.Dimension)
				}
				slices.Sort(ids)
				cacheKey := key.Dimension + "\x00" + key.Key + "\x00" + strings.Join(slices.Compact(ids), "\x00")
				name, ok := shortNames[cacheKey]
				if !ok {
					name = index.short(key.Dimension, key.Key, filters)
					shortNames[cacheKey] = name
				}
				item.DisplayKeys[key.Dimension] = name
			}
		}
	}
	return names, nil
}

func itemDimensionFilters(item listedArtifact) []dagaddress.Pair {
	var filters []dagaddress.Pair
	for _, key := range item.DimensionKeys {
		filters = append(filters, dagaddress.Pair{Dimension: key.Dimension, Key: key.Key, HasKey: true})
	}
	for _, id := range item.Presence {
		filters = append(filters, dagaddress.Pair{Dimension: id})
	}
	if address, err := dagaddress.Parse(item.URI); err == nil {
		for _, pair := range address.Query {
			if pair.Absent {
				filters = append(filters, pair)
			}
		}
	}
	return filters
}

func artifactCLIOutputTypes(cmd *cobra.Command, definitions artifact.Dimensions) []string {
	if typ := cmd.Annotations[artifactListType]; typ != "" {
		return []string{typ}
	}
	if collection := cmd.Annotations[artifactPreviewCollection]; collection != "" {
		var types []string
		for _, definition := range definitions {
			if definition.CollectionType == collection && definition.ItemType != "" && !slices.Contains(types, definition.ItemType) {
				types = append(types, definition.ItemType)
			}
		}
		return types
	}
	return commandArtifactTypes(cmd)
}
