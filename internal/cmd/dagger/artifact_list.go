package daggercmd

import (
	"context"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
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
	var groups []listedMatrix
	if !all && format == "table" && !artifactTypeHeadings(cmd) {
		var err error
		groups, err = readMatrixSummaries(ctx, dag, selection)
		if err != nil {
			return err
		}
	} else {
		opts := artifactListOptions{absolute: absolute, linksOnly: format == "link", descriptions: format == "cli" || format == "table" && !all}
		items, err := readListedArtifacts(ctx, dag, selection, opts)
		if err != nil {
			return err
		}
		groups = listMatrices(items, artifactTypeHeadings(cmd) && !(all && format == "table"))
	}
	if !all && (format == "link" || format == "cli") {
		if err := readMatrixLinks(ctx, dag, selection, groups, absolute); err != nil {
			return err
		}
	}
	return reportArtifactMatrices(ctx, cmd, groups)
}
