package daggercmd

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/core/dagaddress"
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
)

type listedMatrix struct {
	name, resultType string
	link, selection  string
	items            []listedArtifact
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
				section = item.ResultType
			}
			groups = append(groups, listedMatrix{name: name, resultType: section, link: link})
		}
		groups[i].items = append(groups[i].items, item)
	}
	slices.SortFunc(groups, func(a, b listedMatrix) int {
		return cmp.Or(strings.Compare(a.resultType, b.resultType), strings.Compare(a.link, b.link))
	})
	sections := map[string][]string{}
	for i := range groups {
		if groups[i].items[0].Matrix == nil {
			continue
		}
		section := groups[i].resultType
		sections[section] = append(sections[section], groups[i].name)
	}
	short := map[string]map[string]string{}
	for section, names := range sections {
		short[section] = flattening.ShortenMatrixNames(names)
	}
	for i := range groups {
		section := groups[i].resultType
		if name := short[section][groups[i].name]; name != "" {
			groups[i].name = name
		}
	}
	return groups
}

func reportArtifactMatrices(ctx context.Context, cmd *cobra.Command, items []listedArtifact, definitions artifact.Dimensions) (rerr error) {
	finishArtifactPreparation(ctx, nil)
	ctx, span := Tracer().Start(artifactExecutionContext(ctx), "list artifacts", telemetry.Reveal())
	defer func() { telemetry.EndWithCause(span, &rerr) }()
	format, _ := cmd.Flags().GetString("format")
	all, _ := cmd.Flags().GetBool("all")
	byType := artifactTypeHeadings(cmd)
	groups := listMatrices(items, byType)
	if err := selectMatrixLinks(cmd, groups, definitions); err != nil {
		return err
	}
	out := &lineChunks{w: cmd.OutOrStdout(), size: 32 << 10}
	defer func() {
		if err := out.Flush(); rerr == nil {
			rerr = err
		}
	}()
	switch format {
	case "link", "cli":
		links := matrixLinks(groups, all)
		if format == "cli" {
			if err := writeArtifactCLI(out, links, nil, artifactListReplayArgs(cmd), artifactCLICommand(cmd)); err != nil {
				return err
			}
		} else {
			for _, link := range links {
				if _, err := fmt.Fprintln(out, link.URI); err != nil {
					return err
				}
			}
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

// A field path or an exclusion can select part of a matrix without a single
// matrix selector for that subset. Keep those rows individually replayable.
func selectMatrixLinks(cmd *cobra.Command, groups []listedMatrix, defs artifact.Dimensions) error {
	collection := cmd.Annotations[artifactListCollection] != ""
	exactRows := cmd.Flags().Changed("skip") || collection && cmd.Flags().Changed("type")
	addresses, err := parseArtifactAddresses(cmd.Flags().Args())
	if err != nil {
		return err
	}
	selected := artifactKeyFlags(cmd)
	for _, addr := range addresses {
		exactRows = exactRows || addr.Path != ""
		selected = append(selected, addr.Query...)
	}
	var filters []dagaddress.Pair
	for _, pair := range selected {
		id, err := defs.Resolve(pair.Dimension)
		if err != nil {
			return err
		}
		if id == artifact.NameDimension {
			exactRows = exactRows || collection
			continue
		}
		if strings.HasPrefix(id, "type:") {
			exactRows = true
			continue
		}
		for _, dim := range defs {
			if dim.Identifier == id {
				pair.Dimension = defs.DisplayName(dim)
				break
			}
		}
		if !slices.Contains(filters, pair) {
			filters = append(filters, pair)
		}
	}
	for i := range groups {
		group := &groups[i]
		row := group.items[0]
		if len(group.items) == 1 {
			group.selection = row.URI
		}
		if exactRows || row.Matrix == nil {
			continue
		}
		if collection && slices.ContainsFunc(addresses, func(a *dagaddress.Address) bool {
			return len(a.Types) > 0 || a.Matrix != "" && a.Matrix != row.Matrix.Matrix
		}) {
			continue
		}
		addr := *row.Matrix
		addr.Query = nil
		for _, p := range filters {
			onRow := slices.ContainsFunc(group.items, func(item listedArtifact) bool {
				return slices.ContainsFunc(item.Matrix.Query, func(key dagaddress.Pair) bool {
					return key.Dimension == p.Dimension && (!p.HasKey || key.Key == p.Key)
				})
			})
			if !onRow {
				break // A projected row can use different axes from its selection.
			}
			addr.Query = append(addr.Query, p)
		}
		if len(addr.Query) == len(filters) {
			group.selection = addr.String()
		}
	}
	return nil
}

func matrixLinks(groups []listedMatrix, expanded bool) []listedArtifact {
	var links []listedArtifact
	for _, group := range groups {
		if expanded || group.selection == "" {
			links = append(links, group.items...)
		} else {
			row := group.items[0]
			row.URI = group.selection
			links = append(links, row)
		}
	}
	return links
}

func writeMatrixTables(out io.Writer, groups []listedMatrix, byType, expanded bool) error {
	var previousType string
	for i, group := range groups {
		newType := byType && (i == 0 || previousType != group.resultType)
		if i > 0 {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		indent := ""
		if byType {
			indent = "  "
			if newType {
				if _, err := fmt.Fprintln(out, group.resultType); err != nil {
					return err
				}
			}
		}
		previousType = group.resultType
		if first := group.items[0]; first.LoadError != "" {
			if _, err := fmt.Fprintf(out, "%s%s  load  %s\n", indent, first.ModuleName, firstDescriptionLine(first.Description)); err != nil {
				return err
			}
			continue
		}
		unit := "items"
		if len(group.items) == 1 {
			unit = "item"
		}
		if _, err := fmt.Fprintf(out, "%s%s (%d %s)\n", indent, group.name, len(group.items), unit); err != nil {
			return err
		}
		if err := writeMatrixRows(out, group.items, indent+"  ", expanded); err != nil {
			return err
		}
	}
	return nil
}

var matrixCountLabel = regexp.MustCompile(`^x[0-9]+$`)

func writeMatrixRows(out io.Writer, items []listedArtifact, indent string, expanded bool) error {
	var columns []string
	for _, item := range items {
		if item.Matrix == nil {
			continue
		}
		for _, pair := range item.Matrix.Query {
			if pair.HasKey && !slices.Contains(columns, pair.Dimension) {
				columns = append(columns, pair.Dimension)
			}
		}
	}
	if len(columns) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, indent+strings.ToUpper(strings.Join(columns, "\t"))); err != nil {
		return err
	}
	var counts []map[string]int
	if !expanded {
		counts = make([]map[string]int, len(columns))
		for i := range counts {
			counts[i] = make(map[string]int)
		}
	}
	row := make([]string, len(columns))
	for _, item := range items {
		clear(row)
		for _, pair := range item.Matrix.Query {
			if !pair.HasKey {
				continue
			}
			value := pair.Key
			quoteSummaryKey := !expanded && (matrixCountLabel.MatchString(value) || strings.IndexFunc(value, unicode.IsSpace) >= 0)
			if quoteSummaryKey || value == "" || value == "*" || strings.HasPrefix(value, "\"") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				value = strconv.Quote(value)
			}
			row[slices.Index(columns, pair.Dimension)] = value
		}
		if expanded {
			if _, err := fmt.Fprintln(w, indent+strings.Join(row, "\t")); err != nil {
				return err
			}
		} else {
			for i, value := range row {
				if value != "" {
					counts[i][value]++
				}
			}
		}
	}
	if !expanded {
		for i, values := range counts {
			if values[row[i]] != len(items) {
				row[i] = "x" + strconv.Itoa(len(values))
			}
		}
		if _, err := fmt.Fprintln(w, indent+strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return w.Flush()
}
