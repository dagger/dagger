package daggercmd

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"dagger.io/dagger/core"

	"github.com/dagger/dagger/core/artifact"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const artifactPresenceFlag = "dagger.io/artifact-presence"

type artifactFlagNames struct{ Key, Presence string }

// Allocate all names together. A flag has the same meaning in every peer command.
func artifactDimensionFlagNames(cmd *cobra.Command, dimensions artifact.Dimensions) map[string]artifactFlagNames {
	dimensions = artifactSelectorDimensions(dimensions)
	reserved := artifactReservedFlags(cmd)
	reserved[artifact.ModuleDimension] = true
	reserved[artifact.NameDimension] = true
	names := map[string]artifactFlagNames{}

	type request struct {
		id         string
		kind       string
		depth      int
		candidates []string
	}
	var requests []request
	dims := slices.Clone(dimensions)
	slices.SortFunc(dims, func(a, b *artifact.Dimension) int {
		if depth := cmp.Compare(strings.Count(a.Identifier, "/"), strings.Count(b.Identifier, "/")); depth != 0 {
			return depth
		}
		return strings.Compare(a.Identifier, b.Identifier)
	})
	// Collection keys have priority over type names.
	for _, kind := range []string{"collection-key", "collection-presence", "type"} {
		for _, d := range dims {
			if d.Kind == "MODULE" || d.Kind == "NAME" {
				names[d.Identifier] = artifactFlagNames{Key: d.Identifier}
				continue
			}
			if (kind == "type") != (d.Kind == "TYPE") {
				continue
			}
			presence := kind == "collection-presence"
			candidates := dims.Names(d, presence)
			if d.CollectionType != "" && d.Identifier == d.CollectionType {
				for i, candidate := range candidates {
					candidates[i] = cliName(candidate)
				}
			}
			if kind == "type" {
				candidates = []string{d.Name, "artifact-" + d.Name}
			}
			requests = append(requests, request{d.Identifier, kind, strings.Count(d.Identifier, "/"), candidates})
		}
	}
	for i, req := range requests {
		chosen := ""
		for level, candidate := range req.candidates {
			if candidate == "" || reserved[candidate] || strings.HasPrefix(candidate, "by-") {
				continue
			}
			conflict := false
			for j, other := range requests {
				if i == j || other.kind != req.kind || other.depth > req.depth || level >= len(other.candidates) {
					continue
				}
				if other.candidates[level] == candidate {
					conflict = true
					break
				}
			}
			if !conflict {
				chosen = candidate
				break
			}
		}
		if chosen == "" {
			chosen = "dimension-" + cliName(strings.ReplaceAll(strings.TrimPrefix(req.id, "/"), "/", "-"))
			if req.kind == "collection-presence" {
				chosen += "-all"
			}
			base := chosen
			for n := 2; reserved[chosen]; n++ {
				chosen = fmt.Sprintf("%s-%d", base, n)
			}
		}
		reserved[chosen] = true
		n := names[req.id]
		if req.kind == "collection-presence" {
			n.Presence = chosen
		} else {
			n.Key = chosen
		}
		names[req.id] = n
	}
	return names
}

func artifactReservedFlags(cmd *cobra.Command) map[string]bool {
	reserved := map[string]bool{}
	peers := append([]*cobra.Command{cmd}, cmd.Root().Commands()...)
	for _, peer := range peers {
		if peer != cmd && !slices.Contains([]string{"list", "check", "generate", "start", "shell", "agent"}, peer.Name()) {
			continue
		}
		flags := copyCommandFlags(peer, "reserved artifact flags")
		flags.VisitAll(func(f *pflag.Flag) {
			if len(f.Annotations[artifactDimensionFlag]) == 0 {
				reserved[f.Name] = true
			}
		})
	}
	return reserved
}

func artifactModuleFlagNames(cmd *cobra.Command, dimensions artifact.Dimensions, paths []artifactListPath) map[string]string {
	reserved := artifactReservedFlags(cmd)
	reserved[artifact.ModuleDimension] = true
	reserved[artifact.NameDimension] = true
	for _, names := range artifactDimensionFlagNames(cmd, dimensions) {
		reserved[names.Key], reserved[names.Presence] = true, true
	}
	modules := map[string]bool{}
	counts := map[string]int{}
	for _, path := range paths {
		if path.ModuleName != "" && !modules[path.ModuleName] {
			modules[path.ModuleName] = true
			counts[cliName(path.ModuleName)]++
		}
	}
	names := map[string]string{}
	for module := range modules {
		alias := cliName(module)
		names[module] = "by-" + module
		if alias != "" && !reserved[alias] && !strings.HasPrefix(alias, "by-") && counts[alias] == 1 {
			names[module] = alias
		}
	}
	return names
}

func artifactSelectorDimensions(dimensions artifact.Dimensions) artifact.Dimensions {
	dimensions = slices.Clone(dimensions)
	for _, typ := range []string{"Check", "Generator", "Service", "Container", "Directory", "Expertise", "Mac", "MacTenant"} {
		id := "type:" + typ
		if !slices.ContainsFunc(dimensions, func(d *artifact.Dimension) bool { return d.Identifier == id }) {
			dimensions = append(dimensions, &artifact.Dimension{Identifier: id, Kind: "TYPE", Name: cliName(typ), ItemType: typ})
		}
	}
	return dimensions
}

func registerArtifactModuleFlags(cmd *cobra.Command, dimensions, selected artifact.Dimensions, paths []artifactListPath) {
	names := artifactModuleFlagNames(cmd, dimensions, paths)
	for _, path := range paths {
		if path.ModuleName == "" || !slices.ContainsFunc(selected, func(d *artifact.Dimension) bool {
			return d.Kind == "TYPE" && slices.Contains(path.Dimensions, d.Identifier)
		}) {
			continue
		}
		qualified := "by-" + path.ModuleName
		if cmd.Flag(qualified) != nil {
			continue
		}
		name := names[path.ModuleName]
		usage := "Select artifacts from module " + path.ModuleName
		if name != qualified {
			usage += " (alias: --" + qualified + ")"
		}
		cmd.Flags().Bool(qualified, false, usage)
		flag := cmd.Flags().Lookup(qualified)
		flag.Hidden = name != qualified
		flag.Annotations = map[string][]string{artifactDimensionFlag: {artifact.ModuleDimension}, artifactSelectorKeyFlag: {path.ModuleName}}
		if name != qualified {
			alias := *flag
			alias.Name, alias.Hidden = name, false
			cmd.Flags().AddFlag(&alias)
		}
	}
}

// artifactFlagModules returns the workspace modules that args select with
// module flags (--module=NAME, --by-NAME or the --NAME alias), before
// discovery has registered those flags. It returns nil when args select no
// module, or name one that modules doesn't have.
func artifactFlagModules(cmd *cobra.Command, args, modules []string) []string {
	flags := copyCommandFlags(cmd, "module selectors")
	reserved := artifactReservedFlags(cmd)
	counts := map[string]int{}
	for _, module := range modules {
		counts[cliName(module)]++
	}
	selectors := map[string]string{}
	for _, module := range modules {
		names := []string{"by-" + module}
		if alias := cliName(module); alias != "" && !reserved[alias] && !strings.HasPrefix(alias, "by-") && counts[alias] == 1 {
			names = append(names, alias)
		}
		for _, name := range names {
			if flags.Lookup(name) == nil {
				flags.Bool(name, false, "")
				selectors[name] = module
			}
		}
	}
	var selected []string
	known := true
	err := flags.ParseAll(args, func(flag *pflag.Flag, value string) error {
		if module, ok := selectors[flag.Name]; ok && value == "true" {
			selected = append(selected, module)
		} else if flag.Name == "module" {
			known = known && slices.Contains(modules, value)
			selected = append(selected, value)
		}
		return nil
	})
	if err != nil || !known {
		return nil
	}
	slices.Sort(selected)
	return slices.Compact(selected)
}

// artifactNamingModules adds to modules every workspace module whose
// artifacts can change the flag names of theirs. Names are allocated across
// every dimension at once, and each module's dimension flags start with its
// own name, so two modules' flags can meet only when one name extends the
// other at a hyphen: a module go-sdk can take a name from go. It returns nil
// when that is every module.
func artifactNamingModules(modules, all []string) []string {
	related := func(a, b string) bool {
		a, b = cliName(a), cliName(b)
		return a == b || strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-")
	}
	scope := slices.Clone(modules)
	for i := 0; i < len(scope); i++ {
		for _, module := range all {
			if !slices.Contains(scope, module) && related(scope[i], module) {
				scope = append(scope, module)
			}
		}
	}
	if !slices.ContainsFunc(all, func(module string) bool { return !slices.Contains(scope, module) }) {
		return nil
	}
	slices.Sort(scope)
	return scope
}

// workspaceModuleNames lists the modules of the workspace's effective config.
func workspaceModuleNames(ctx context.Context, ws *core.Workspace) ([]string, error) {
	cfg, err := artifactWorkspaceConfig(ctx, ws)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(cfg.Modules)), nil
}
