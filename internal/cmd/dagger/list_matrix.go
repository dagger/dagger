package daggercmd

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/Khan/genqlient/graphql"
	"github.com/charmbracelet/x/ansi"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

type listedMatrix struct {
	artifact.Matrix
	failedModule    string
	resultType      string
	link, selection string
	items           []listedArtifact
}

func artifactTypeHeadings(cmd *cobra.Command) bool {
	return cmd.Name() == "list" && !cmd.Flags().Changed("type") && len(cmd.Flags().Args()) == 0
}

func listMatrices(items []listedArtifact, byType bool) []listedMatrix {
	var groups []listedMatrix
	index := map[string]int{}
	for _, item := range uniqueArtifactList(items) {
		link, name := item.URI, item.URI
		if item.Matrix != nil {
			addr := *item.Matrix
			addr.Query = nil
			link, name = addr.String(), addr.Matrix
		}
		i, exists := index[link]
		if !exists {
			i = len(groups)
			index[link] = i
			section := ""
			if byType {
				section = item.TypeName
			}
			group := listedMatrix{Matrix: artifact.Matrix{Name: name, Description: item.Description}, resultType: section, link: link}
			if item.LoadError != "" {
				group.failedModule = item.ModuleName
			}
			groups = append(groups, group)
		}
		groups[i].items = append(groups[i].items, item)
		if groups[i].Description != item.Description {
			groups[i].Description = ""
		}
	}
	for i := range groups {
		if len(groups[i].items) == 1 {
			groups[i].selection = groups[i].items[0].URI
		}
	}
	slices.SortFunc(groups, func(a, b listedMatrix) int {
		return cmp.Or(strings.Compare(a.resultType, b.resultType), strings.Compare(a.link, b.link))
	})
	return groups
}

func readMatrixSummaries(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, byType bool, collectionLink string) ([]listedMatrix, error) {
	id, err := selection.ID(ctx)
	if err != nil {
		return nil, err
	}
	const fields = "matrices { name dimensions description }"
	type section struct{ Matrices []listedMatrix }
	read := func(fields string, response any) error {
		return dag.Do(ctx, &dagger.Request{Query: "query($id: ID!) { node(id:$id) { ... on Artifacts { " + fields + " } } }", Variables: map[string]any{"id": id}}, &dagger.Response{Data: response})
	}
	var groups []listedMatrix
	if byType {
		types, err := readArtifactTypes(ctx, dag, selection)
		if err != nil {
			return nil, err
		}
		var query strings.Builder
		for i, typ := range types {
			fmt.Fprintf(&query, "t%d: filterTypes(types:[%q]) { %s }\n", i, typ.Name, fields)
		}
		if len(types) > 0 {
			var response struct{ Node map[string]section }
			if err := read(query.String(), &response); err != nil {
				return nil, err
			}
			for i, typ := range types {
				for _, group := range response.Node[fmt.Sprintf("t%d", i)].Matrices {
					group.resultType = typ.Name
					groups = append(groups, group)
				}
			}
		}
	} else {
		var response struct{ Node section }
		if err := read(fields, &response); err != nil {
			return nil, err
		}
		groups = response.Node.Matrices
	}
	for i := range groups {
		groups[i].selection = cmp.Or(collectionLink, (&dagaddress.Address{Matrix: groups[i].Name}).String())
	}
	failures, err := artifactLoadFailures(ctx, dag, selection)
	if err != nil {
		return nil, err
	}
	for _, failure := range failures {
		groups = append(groups, listedMatrix{Matrix: artifact.Matrix{Name: failure.ModuleName, Description: failure.Description}, failedModule: failure.ModuleName, selection: failure.URI, resultType: "Check"})
	}
	if byType {
		slices.SortStableFunc(groups, func(a, b listedMatrix) int { return strings.Compare(a.resultType, b.resultType) })
	}
	return groups, nil
}

func reportArtifactMatrices(ctx context.Context, cmd *cobra.Command, groups []listedMatrix) (rerr error) {
	finishArtifactPreparation(ctx, nil)
	ctx, span := Tracer().Start(artifactExecutionContext(ctx), "list artifacts", telemetry.Reveal())
	defer func() { telemetry.EndWithCause(span, &rerr) }()
	format, _ := cmd.Flags().GetString("format")
	all, _ := cmd.Flags().GetBool("all")
	byType := artifactTypeHeadings(cmd)
	out := &lineChunks{w: cmd.OutOrStdout(), size: 32 << 10}
	defer func() {
		if err := out.Flush(); rerr == nil {
			rerr = err
		}
	}()
	switch format {
	case "link":
		for _, group := range groups {
			if !all {
				if _, err := fmt.Fprintln(out, group.selection); err != nil {
					return err
				}
				continue
			}
			for _, row := range group.items {
				if _, err := fmt.Fprintln(out, row.URI); err != nil {
					return err
				}
			}
		}
	case "cli":
		if err := writeArtifactCLI(out, matrixLinks(groups, all), nil, artifactListReplayArgs(cmd), artifactCLICommand(cmd)); err != nil {
			return err
		}
	case "table":
		if err := writeMatrixTables(out, groups, byType, all); err != nil {
			return err
		}
	default:
		return validateArtifactListFormat(format)
	}
	traceArtifactMatrices(ctx, groups, all)
	return nil
}

func pinMatrixLinks(ctx context.Context, dag *dagger.Client, groups []listedMatrix) error {
	if len(groups) == 0 {
		return nil
	}
	ws := core.NewQuery(dag).CurrentWorkspace()
	address, err := ws.Address(ctx)
	if err != nil {
		return err
	}
	if strings.HasPrefix(address, "file://") {
		return fmt.Errorf("workspace %s has no Git address", address)
	}
	sha, err := ws.Git().Head().CommitSHA(ctx)
	if err != nil {
		return err
	}
	path, commit, err := workspace.PinnedGitAddress(address, sha)
	if err != nil {
		return err
	}
	for i := range groups {
		addr, err := dagaddress.Parse(groups[i].selection)
		if err != nil {
			return err
		}
		addr.Absolute, addr.Workspace, addr.Version = true, path, commit
		groups[i].selection = addr.String()
	}
	return nil
}

// Ask the engine to encode each selected matrix. A policy or path selection
// can require several row links, in which case matrixLinks keeps those rows.
func readMatrixReplayLinks(ctx context.Context, dag *dagger.Client, selection *core.Artifacts, groups []listedMatrix, absolute bool) error {
	var fields strings.Builder
	for i := range groups {
		group := &groups[i]
		if group.selection == group.link {
			continue
		}
		matrix := (&dagaddress.Address{Matrix: group.Name}).String()
		fmt.Fprintf(&fields, "m%d: filterUri(uri: %q) { uri }\n", i, matrix)
	}
	if fields.Len() == 0 {
		return nil
	}
	id, err := selection.ID(ctx)
	if err != nil {
		return err
	}
	var response struct {
		Node map[string]struct{ URI string }
	}
	err = dag.Do(ctx, &dagger.Request{Query: `query($id: ID!) {
		node(id: $id) { ... on Artifacts { ` + fields.String() + ` } }
	}`, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	if err != nil && !matrixLinksNeedRows(err) {
		return err
	}
	for i := range groups {
		group := &groups[i]
		if group.selection == group.link {
			continue
		}
		uri := response.Node[fmt.Sprintf("m%d", i)].URI
		if err != nil {
			// DagQL discards the whole response when one matrix needs row links.
			matrix := (&dagaddress.Address{Matrix: group.Name}).String()
			r := core.Ref[*core.Artifacts](core.NewQuery(dag), id)
			var groupErr error
			uri, groupErr = r.FilterURI(matrix).URI(ctx)
			if matrixLinksNeedRows(groupErr) {
				continue
			}
			if groupErr != nil {
				return groupErr
			}
		}
		if uri == "" {
			continue
		}
		if absolute {
			addr, err := dagaddress.Parse(uri)
			if err != nil {
				return err
			}
			origin := groups[i].items[0].Matrix
			addr.Absolute, addr.Workspace, addr.Version = origin.Absolute, origin.Workspace, origin.Version
			uri = addr.String()
		}
		groups[i].selection = uri
	}
	return nil
}

func matrixLinksNeedRows(err error) bool {
	var failures gqlerror.List
	var httpErr *graphql.HTTPError
	if errors.As(err, &httpErr) {
		failures = httpErr.Response.Errors
	} else if !errors.As(err, &failures) {
		return false
	}
	for _, failure := range failures {
		if failure == nil || !strings.HasPrefix(failure.Message, "one DAG address cannot ") {
			return false
		}
	}
	return len(failures) > 0
}

func matrixLinks(groups []listedMatrix, expanded bool) []listedArtifact {
	var links []listedArtifact
	for _, group := range groups {
		if expanded || group.selection == "" {
			links = append(links, group.items...)
		} else {
			row := group.items[0]
			row.URI = group.selection
			row.Description = group.Description
			links = append(links, row)
		}
	}
	return links
}

func writeMatrixTables(out io.Writer, groups []listedMatrix, byType, expanded bool) error {
	if expanded {
		return writeExpandedMatrices(out, groups)
	}
	for len(groups) > 0 {
		section := groups
		indent := ""
		if byType {
			typ := groups[0].resultType
			if i := slices.IndexFunc(groups, func(g listedMatrix) bool { return g.resultType != typ }); i >= 0 {
				section = groups[:i]
			}
			if _, err := fmt.Fprintln(out, typ); err != nil {
				return err
			}
			indent = "  "
		}
		if err := writeMatrixSummary(out, section, indent); err != nil {
			return err
		}
		groups = groups[len(section):]
		if len(groups) > 0 {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeMatrixSummary(out io.Writer, groups []listedMatrix, indent string) error {
	rows := [][3]string{{"MATRIX", "ITEMS", "DESCRIPTION"}}
	nameWidth, countWidth := len("MATRIX"), len("ITEMS")
	for _, group := range groups {
		items := "1"
		if len(group.Dimensions) > 0 {
			items = "*"
		}
		row := [3]string{group.Name, items, firstDescriptionLine(group.Description)}
		if group.failedModule != "" {
			row = [3]string{group.failedModule, "", "load: " + row[2]}
		}
		nameWidth = max(nameWidth, utf8.RuneCountInString(row[0]))
		countWidth = max(countWidth, len(row[1]))
		rows = append(rows, row)
	}
	for _, row := range rows {
		line := fmt.Sprintf("%s%-*s  %-*s  %s", indent, nameWidth, row[0], countWidth, row[1], row[2])
		if _, err := fmt.Fprintln(out, strings.TrimRight(line, " ")); err != nil {
			return err
		}
	}
	return nil
}

func writeExpandedMatrices(out io.Writer, groups []listedMatrix) error {
	w := bufio.NewWriter(out)
	hasOutput := false
	var failures []string
	for _, group := range groups {
		switch {
		case group.failedModule != "":
			failures = append(failures, group.failedModule+"  load  "+firstDescriptionLine(group.Description))
		case len(group.items) == 1:
			fmt.Fprintln(w, group.Name)
			hasOutput = true
		}
	}
	for _, group := range groups {
		if len(group.items) < 2 || group.failedModule != "" {
			continue
		}
		if hasOutput {
			fmt.Fprintln(w)
		}
		writeMatrixRows(w, group)
		hasOutput = true
	}
	if len(failures) > 0 {
		if hasOutput {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, strings.Join(failures, "\n"))
	}
	return w.Flush()
}

func writeMatrixRows(out io.Writer, group listedMatrix) {
	queries := make([][]dagaddress.Pair, len(group.items))
	uniform := true
	var columns []string
	for i, item := range group.items {
		queries[i] = item.Matrix.Query
		uniform = uniform && slices.EqualFunc(queries[0], queries[i], func(a, b dagaddress.Pair) bool {
			return a.Dimension == b.Dimension && a.HasKey == b.HasKey
		})
		for _, pair := range item.Matrix.Query {
			if pair.HasKey && !slices.Contains(columns, pair.Dimension) {
				columns = append(columns, pair.Dimension)
			}
		}
	}

	if uniform && len(columns) > 1 {
		slices.SortFunc(queries, func(a, b []dagaddress.Pair) int {
			return slices.CompareFunc(a, b, func(x, y dagaddress.Pair) int {
				return strings.Compare(x.Key, y.Key)
			})
		})
	}

	rows := make([][]string, 1, len(queries)+1)
	rows[0] = make([]string, len(columns))
	widths := make([]int, len(columns))
	for i, column := range columns {
		rows[0][i] = strings.ToUpper(column)
		widths[i] = ansi.StringWidth(rows[0][i])
	}
	for _, query := range queries {
		row := make([]string, len(columns))
		for _, pair := range query {
			if !pair.HasKey {
				continue
			}
			value := pair.Key
			if value == "" || strings.TrimSpace(value) != value || value == "*" || value == "—" || strings.HasPrefix(value, "\"") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				value = strconv.Quote(value)
			}
			i := slices.Index(columns, pair.Dimension)
			row[i] = value
			widths[i] = max(widths[i], ansi.StringWidth(value))
		}
		rows = append(rows, row)
	}

	width := 2 * (len(columns) - 1)
	for _, w := range widths {
		width += w
	}
	count := strconv.Itoa(len(group.items))
	padding := max(2, width-ansi.StringWidth(group.Name)-len(count))
	caption := group.Name + strings.Repeat(" ", padding) + count
	rule := strings.Repeat("-", ansi.StringWidth(caption))
	fmt.Fprintln(out, caption)
	for i, row := range rows {
		var line strings.Builder
		sameParent := uniform && i > 1
		for j, cell := range row {
			sameParent = sameParent && cell == rows[i-1][j]
			if cell == "" {
				cell = "—"
			} else if sameParent && j+1 < len(row) {
				cell = ""
			}
			line.WriteString(cell)
			if j+1 < len(row) {
				line.WriteString(strings.Repeat(" ", widths[j]-ansi.StringWidth(cell)+2))
			}
		}
		fmt.Fprintln(out, strings.TrimRight(line.String(), " "))
		if i == 0 {
			fmt.Fprintln(out, rule)
		}
	}
	fmt.Fprintln(out, rule)
	fmt.Fprintln(out, caption)
}
