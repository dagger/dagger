package core

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/dagger/dagger/dagql"
)

// summarizeOutsideChange tells the model what a workspace swap changed outside
// the project: the mounts it added, removed or edited, and the files, by name.
// Best-effort, like summarizeMountEdits.
func summarizeOutsideChange(ctx context.Context, srv *dagql.Server, prev, next *Workspace) string {
	after, ok := next.Outside()
	if !ok {
		return ""
	}
	before, err := OutsideWorkspace(ctx, srv, prev)
	if err != nil {
		slog.Warn("failed to summarize edits outside the project", "error", err)
		return ""
	}
	files, err := summarizeOutsideFiles(ctx, srv, before.Self(), after.Self())
	if err != nil {
		slog.Warn("failed to summarize edits outside the project", "error", err)
	}
	parts := []string{
		summarizeMountChanges(before.Self(), after.Self(), "/"),
		summarizeMountEdits(ctx, srv, before.Self(), after.Self(), "/"),
		files,
	}
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n")
}

func summarizeOutsideFiles(ctx context.Context, srv *dagql.Server, prev, next *Workspace) (string, error) {
	// The files alone, without what is mounted over them.
	before, ok := prev.SourceDirectory()
	if !ok {
		return "", nil
	}
	after, ok := next.SourceDirectory()
	if !ok {
		return "", nil
	}
	beforeID, err := before.ID()
	if err != nil {
		return "", err
	}
	afterID, err := after.ID()
	if err != nil {
		return "", err
	}
	if stableIDDigest(beforeID) == stableIDDigest(afterID) {
		return "", nil
	}
	var changes dagql.ObjectResult[*Changeset]
	if err := srv.Select(ctx, after, &changes, dagql.Selector{
		View: srv.View, Field: "changes",
		Args: []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*Directory](beforeID)}},
	}); err != nil {
		return "", err
	}
	tooLarge, err := toolPatchLimits.tooLarge(ctx, changes)
	if err != nil {
		return "", err
	}
	if tooLarge {
		return fmt.Sprintf("Changed more than %d files outside the project.", toolPatchLimits.MaxPaths), nil
	}
	paths, err := changes.Self().ComputePaths(ctx)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, change := range []struct {
		verb  string
		paths []string
	}{{"Added", paths.Added}, {"Changed", paths.Modified}, {"Removed", paths.AllRemoved}} {
		for _, p := range change.paths {
			if !strings.HasSuffix(p, "/") {
				lines = append(lines, fmt.Sprintf("%s outside the project: /%s", change.verb, p))
			}
		}
	}
	const maxLines = 20
	if n := len(lines); n > maxLines {
		lines = append(lines[:maxLines], fmt.Sprintf("… and %d more files outside the project", n-maxLines))
	}
	return strings.Join(lines, "\n"), nil
}
