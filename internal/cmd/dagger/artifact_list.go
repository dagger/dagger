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
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
)

func listArtifactSelection(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, cmd *cobra.Command) (rerr error) {
	// Some callers (e.g. agent listings) do not use withArtifactEngine.
	if _, ok := ctx.Value(artifactPreparationKey{}).(*artifactPreparation); !ok {
		ctx, _ = startArtifactPreparation(ctx)
	}
	ctx = artifactPreparationContext(ctx)
	defer func() { finishArtifactPreparation(ctx, rerr) }()
	absolute, _ := cmd.Flags().GetBool("absolute")
	all, _ := cmd.Flags().GetBool("all")
	definitions, err := artifactDimensions(ctx, dag, selection)
	if err != nil {
		return err
	}
	filtered, err := artifactListHasKeyFilters(cmd, definitions)
	if err != nil {
		return err
	}
	format, _ := cmd.Flags().GetString("format")
	opts := artifactListOptions{absolute: absolute, linksOnly: format == "link"}
	var items []listedArtifact
	if collectionType := cmd.Annotations[artifactListCollection]; collectionType != "" {
		for _, dimension := range definitions {
			if dimension.CollectionType != collectionType {
				continue
			}
			opts.dimension = dimension
			projected, err := readListedArtifacts(ctx, dag, selection, opts)
			if err != nil {
				return err
			}
			items = append(items, projected...)
		}
	} else {
		opts.group = !all && !filtered
		items, err = readListedArtifacts(ctx, dag, selection, opts)
	}
	if err != nil {
		return err
	}
	output := groupListedArtifacts(items)
	names, err := prepareArtifactOutput(ctx, dag, cmd, output)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	collapsed := len(output) < len(items) || slices.ContainsFunc(output, func(item listedArtifact) bool { return len(item.Presence) > 0 })
	return reportArtifactList(ctx, cmd, output, names, collapsed)
}

// Group links come from Artifact.uri(dimensionKeys: false). A singleton always
// keeps its item URI, even when the client requests a grouped listing.
func groupListedArtifacts(items []listedArtifact) []listedArtifact {
	groups := map[string][]listedArtifact{}
	var rows []listedArtifact
	for _, item := range items {
		if item.GroupURI == "" {
			rows = append(rows, item)
			continue
		}
		groups[item.GroupURI] = append(groups[item.GroupURI], item)
	}
	for uri, group := range groups {
		row := group[0]
		if len(group) > 1 {
			row.URI = uri
			row.CollectionRoutes = map[string][]string{}
			row.Presence = nil
			row.DimensionKeys = nil
			row.Coordinates = nil
			for _, key := range group[0].DimensionKeys {
				if artifact.IsStaticDimension(key.Dimension) {
					row.DimensionKeys = append(row.DimensionKeys, key)
				} else {
					row.Presence = append(row.Presence, key.Dimension)
					row.CollectionRoutes[key.Dimension] = sharedKeyPrefix(group, key.Dimension)
				}
			}
			for _, key := range group[0].Coordinates {
				if artifact.IsStaticDimension(key.Dimension) {
					row.Coordinates = append(row.Coordinates, key)
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// Keep the common dotted prefix of observed keys, for example before.*.
func sharedKeyPrefix(group []listedArtifact, dimension string) []string {
	var prefix []string
	for i, item := range group {
		index := slices.IndexFunc(item.DimensionKeys, func(key struct{ Dimension, Key string }) bool {
			return key.Dimension == dimension
		})
		if index < 0 {
			return nil
		}
		parts := strings.Split(item.DimensionKeys[index].Key, ".")
		parts = parts[:len(parts)-1]
		if i == 0 {
			prefix = parts
		} else {
			n := 0
			for n < len(prefix) && n < len(parts) && prefix[n] == parts[n] {
				n++
			}
			prefix = prefix[:n]
		}
		if len(prefix) == 0 {
			break
		}
	}
	return prefix
}

// Report only prepared rows. Listing spans do not perform engine queries or
// carry check execution attributes.
func reportArtifactList(ctx context.Context, cmd *cobra.Command, output []listedArtifact, names map[string]string, collapsed bool) (rerr error) {
	finishArtifactPreparation(ctx, nil)
	ctx, listing := Tracer().Start(artifactExecutionContext(ctx), "list artifacts", telemetry.Reveal())
	defer func() { telemetry.EndWithCause(listing, &rerr) }()
	output = uniqueArtifactList(output)
	if err := writeArtifactList(cmd, output, names); err != nil {
		return err
	}
	traceArtifactList(ctx, output)
	if collapsed {
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), "# Use --all to expand collections and list each item.")
		return err
	}
	return nil
}

// Keep explicit input filters even if they include every current key.
func artifactListHasKeyFilters(cmd *cobra.Command, definitions artifact.Dimensions) (bool, error) {
	if cmd.Flags().Changed("skip") {
		return true, nil
	}
	keys := artifactKeyFlags(cmd)
	addresses, err := parseArtifactAddresses(cmd.Flags().Args())
	if err != nil {
		return false, err
	}
	for _, address := range addresses {
		for _, pair := range address.Query {
			dimension := pair.Dimension
			dimension, err = definitions.Resolve(dimension)
			if err != nil {
				return false, err
			}
			if pair.HasKey && !artifact.IsStaticDimension(dimension) {
				return true, nil
			}
		}
	}
	return slices.ContainsFunc(keys, func(p dagaddress.Pair) bool { return p.HasKey && !artifact.IsStaticDimension(p.Dimension) }), nil
}
