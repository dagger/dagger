package daggercmd

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/querybuilder"
	"github.com/spf13/cobra"
)

// Reserve type-shaped arguments for matrices. Paths, explicit links and
// lowercase module names keep their existing meaning.
var matrixType = regexp.MustCompile(`^[A-Z][a-zA-Z0-9_]*$`)

func isMatrixSelector(arg string) bool {
	if arg == "" || strings.ContainsAny(arg, "/:@#&=") {
		return false
	}
	root, _, qualified := strings.Cut(arg, ".")
	if matrixType.MatchString(root) {
		return true
	}
	// Keep plain path wildcards and relative queries such as ?module.
	if arg == "*" || arg == "**" || arg[0] == '?' && !qualified {
		return false
	}
	return strings.ContainsAny(arg, "*?[") && (arg[0] >= 'A' && arg[0] <= 'Z' || strings.ContainsAny(arg[:1], "*?["))
}

func parseArtifactSelector(arg string) (*dagaddress.Address, error) {
	if !isMatrixSelector(arg) {
		return dagaddress.Parse(arg)
	}
	if strings.ContainsAny(arg, "*?[") {
		if _, err := path.Match(arg, ""); err != nil {
			return nil, fmt.Errorf("invalid matrix pattern %q: %w", arg, err)
		}
		return &dagaddress.Address{Path: arg}, nil
	}
	if matrixType.MatchString(arg) {
		return &dagaddress.Address{Path: arg}, nil
	}
	return dagaddress.Parse("#" + arg)
}

func isMatrixPattern(addr *dagaddress.Address) bool {
	return !addr.HasScheme && !addr.Absolute && len(addr.Query) == 0 && isMatrixSelector(addr.Path)
}

// Validate every bare argument against the schema before running any of
// them. Exact names use the same scoped include as explicit matrix links.
// A type or glob needs the catalog, but never the rows of a collection.
func resolveMatrixSelectors(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, addresses []*dagaddress.Address, keys []dagaddress.Pair) ([]*dagaddress.Address, error) {
	if !slices.ContainsFunc(args, isMatrixSelector) {
		return addresses, nil
	}
	scope := ws.Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(addresses, keys...)})
	if types := commandArtifactTypes(cmd); len(types) > 0 {
		scope = scope.FilterTypes(types)
	} else {
		scope = listArtifactTargets(scope, cmd)
	}
	checkLoads := func() error {
		return requireArtifactModules(ctx, dag, scope, (&dagaddress.Address{Query: keys}).DimensionFilters())
	}
	// Good and Good.* resolve to specific matrices. A glob over types, such
	// as *.test, can also match a module whose schema failed to load.
	if slices.ContainsFunc(addresses, func(addr *dagaddress.Address) bool {
		root, _, _ := strings.Cut(addr.Path, ".")
		return isMatrixPattern(addr) && !matrixType.MatchString(root)
	}) && (cmd.Name() != "generate" || generateRequireLoad) {
		if err := checkLoads(); err != nil {
			return nil, err
		}
	}
	matrices, err := matrixNames(ctx, dag, scope)
	if err != nil {
		return nil, err
	}
	var expanded []*dagaddress.Address
	for i, addr := range addresses {
		if !isMatrixSelector(args[i]) {
			expanded = append(expanded, addr)
			continue
		}
		start := len(expanded)
		for _, matrix := range matrices {
			if matchesMatrix(args[i], matrix.Name) {
				expanded = append(expanded, &dagaddress.Address{Matrix: matrix.Name})
			}
		}
		if len(expanded) == start {
			if err := checkLoads(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("no matrix matches %q", args[i])
		}
	}
	return expanded, nil
}

func matchesMatrix(pattern, name string) bool {
	if matrixType.MatchString(pattern) {
		root, _, _ := strings.Cut(name, ".")
		return root == pattern
	}
	match, _ := path.Match(pattern, name)
	return match
}

func matrixCompletions(ctx context.Context, dag *dagger.Client) cobra.CompletionFunc {
	return func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
		if cmd == shellCmd && len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		ws := core.NewQuery(dag).CurrentWorkspace()
		all, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, nil, false)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		if isArtifactCommand(cmd) {
			all, err = commandArtifactTargets(ctx, dag, ws, cmd, all)
			if err != nil {
				return nil, cobra.ShellCompDirectiveError
			}
		} else {
			all = applyArtifactFilters(cmd, &dagaddress.Address{}, listArtifactTargets(all, cmd))
		}
		matrices, err := matrixNames(ctx, dag, all)
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		var names []string
		for _, matrix := range matrices {
			if strings.HasPrefix(matrix.Name, prefix) && !slices.Contains(args, matrix.Name) {
				names = append(names, matrix.Name)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
}

func matrixNames(ctx context.Context, dag *dagger.Client, scope *core.Artifacts) ([]struct{ Name string }, error) {
	id, err := scope.ID(ctx)
	if err != nil {
		return nil, err
	}
	var matrices []struct{ Name string }
	err = querybuilder.Query().Client(dag.GraphQLClient()).
		Select("node").Arg("id", id).InlineFragment("Artifacts").
		Select("matrices").SelectFields("name").Bind(&matrices).Execute(ctx)
	return matrices, err
}
