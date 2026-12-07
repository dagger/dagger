package daggercmd

import (
	"context"
	"fmt"
	"slices"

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
	format, _ := cmd.Flags().GetString("format")
	if !all && format == "table" && !artifactTypeHeadings(cmd) && cmd.Annotations[artifactListCollection] == "" {
		groups, err := readMatrixSummaries(ctx, dag, selection, cmd)
		if err == nil {
			return reportArtifactMatrices(ctx, cmd, groups)
		}
		if !artifactSchemaError(err, `Cannot query field "matrices" on type "Artifacts".`) {
			return err
		}
	}
	definitions, err := artifactDimensions(ctx, dag, selection)
	if err != nil {
		return err
	}
	filtered, err := artifactListHasKeyFilters(cmd, definitions)
	if err != nil {
		return err
	}
	opts := artifactListOptions{absolute: absolute, linksOnly: format == "link", descriptions: format == "cli" || format == "table" && !all, typeHeadings: artifactTypeHeadings(cmd) && format == "table"}
	var items []listedArtifact
	if collectionType := cmd.Annotations[artifactListCollection]; collectionType != "" {
		for _, dimension := range definitions {
			if dimension.CollectionType != collectionType {
				continue
			}
			opts.dimension = dimension
			target := selection
			opts.project, err = projectArtifactCollection(cmd, definitions, dimension)
			if err != nil {
				return err
			}
			if !opts.project {
				target = selection.FilterTypes([]string{dimension.ItemType})
			}
			projected, err := readListedArtifacts(ctx, dag, target, opts)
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
	if slices.ContainsFunc(items, func(item listedArtifact) bool { return item.Matrix != nil }) {
		groups := listMatrices(items, artifactTypeHeadings(cmd))
		if err := selectMatrixLinks(cmd, groups, definitions); err != nil {
			return err
		}
		return reportArtifactMatrices(ctx, cmd, groups)
	}
	return reportListedArtifacts(ctx, dag, core.NewQuery(dag).CurrentWorkspace(), cmd, items)
}

// reportListedArtifacts prints the listed artifacts of a workspace in the
// format asked for. Items that share a group link are printed as one row.
func reportListedArtifacts(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, items []listedArtifact) error {
	format, _ := cmd.Flags().GetString("format")
	output := groupListedArtifacts(items)
	var names map[string]string
	if format == "table" {
		definitions, err := artifactDimensions(ctx, dag, ws.Artifacts())
		if err != nil {
			return err
		}
		names = artifactTableNames(cmd, definitions)
	} else if format == "cli" {
		for i := range output {
			output[i].CLIPath = output[i].URI
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	collapsed := len(output) < len(items) || slices.ContainsFunc(output, func(item listedArtifact) bool { return len(item.Presence) > 0 })
	return reportArtifactList(ctx, cmd, output, names, collapsed)
}

// A selection on descendants needs their parent items. Direct item selections
// can use items() with the collection's item type.
func projectArtifactCollection(cmd *cobra.Command, defs artifact.Dimensions, dimension *artifact.Dimension) (bool, error) {
	addresses, err := parseArtifactAddresses(cmd.Flags().Args())
	if err != nil {
		return false, err
	}
	if cmd.Flags().Changed("type") {
		return true, nil
	}
	selectors := artifactKeyFlags(cmd)
	for _, addr := range addresses {
		if addr.Path != "" || len(addr.Types) != 0 || addr.Matrix != "" && addr.Matrix != dimension.ItemType {
			return true, nil
		}
		selectors = append(selectors, addr.Query...)
	}
	for _, pair := range selectors {
		id, err := defs.Resolve(pair.Dimension)
		if err != nil {
			return false, err
		}
		if id != dimension.Identifier && id != artifact.ModuleDimension {
			return true, nil
		}
	}
	return false, nil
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
		// Legacy group links encode only the type path. It can name both
		// a collection field and a field on its items.
		address, err := dagaddress.Parse(uri)
		if err != nil || address.Path == "" {
			rows = append(rows, group...)
			continue
		}
		row := group[0]
		if len(group) > 1 {
			row.URI = uri
			row.Presence = nil
			row.DimensionKeys = nil
			row.Coordinates = nil
			for _, key := range group[0].DimensionKeys {
				if artifact.IsStaticDimension(key.Dimension) {
					row.DimensionKeys = append(row.DimensionKeys, key)
				} else {
					row.Presence = append(row.Presence, key.Dimension)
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
	keys := artifactKeyFlags(cmd)
	inputs := cmd.Flags().Args()
	if cmd.Flags().Changed("skip") {
		skips, err := cmd.Flags().GetStringArray("skip")
		if err != nil {
			return false, err
		}
		inputs = slices.Concat(inputs, skips)
	}
	addresses, err := parseArtifactAddresses(inputs)
	if err != nil {
		return false, err
	}
	for _, address := range addresses {
		if address.Matrix != "" {
			continue
		}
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
