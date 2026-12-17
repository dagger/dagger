package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// orderTestArtifact builds an artifact of a module whose module tree follows
// path: "name" is a field, "[key]" a collection item.
func orderTestArtifact(module string, path ...string) *Artifact {
	node := &ModTreeNode{Name: module}
	var fields []string
	for _, segment := range path {
		if key, ok := strings.CutPrefix(segment, "["); ok {
			key = strings.TrimSuffix(key, "]")
			node = &ModTreeNode{Name: "get", Parent: node, CollectionKey: &key,
				CollectionDimension: &ArtifactDimension{Identifier: "Items", CollectionType: "Items", ItemType: "Item"}}
			continue
		}
		node = &ModTreeNode{Name: segment, Parent: node}
		fields = append(fields, segment)
	}
	return &Artifact{ModuleName: module, TypeName: "Check", Node: node, Path: fields}
}

// orderLabels returns the artifacts' labels in tree order.
func orderLabels(t *testing.T, labeled [][2]any) []string {
	t.Helper()
	artifacts := make([]*Artifact, len(labeled))
	for i, entry := range labeled {
		artifacts[i] = entry[1].(*Artifact)
	}
	order := ArtifactTreeOrder(artifacts)
	require.Len(t, order, len(artifacts))
	labels := make([]string, len(order))
	for i, index := range order {
		labels[i] = labeled[index][0].(string)
	}
	return labels
}

func TestArtifactTreeOrderNestedCollections(t *testing.T) {
	// A workspace's shape: one module's Go modules, each with packages, each
	// with several test checks, listed module by module and package by
	// package. Every Go module starts in the first round, then each module's
	// packages take turns.
	goTest := func(mod, pkg, test string) *Artifact {
		return orderTestArtifact("go", "modules", "["+mod+"]", "tests", "["+pkg+"]", "["+test+"]", "check")
	}
	got := orderLabels(t, [][2]any{
		{"api/a/1", goTest("api", "a", "1")},
		{"api/a/2", goTest("api", "a", "2")},
		{"api/a/3", goTest("api", "a", "3")},
		{"api/b/1", goTest("api", "b", "1")},
		{"api/b/2", goTest("api", "b", "2")},
		{"cli/c/1", goTest("cli", "c", "1")},
		{"cli/d/1", goTest("cli", "d", "1")},
		{"cache/e/1", goTest("cache", "e", "1")},
	})
	require.Equal(t, []string{
		"api/a/1", "cli/c/1", "cache/e/1",
		"api/b/1", "cli/d/1",
		"api/a/2",
		"api/b/2",
		"api/a/3",
	}, got)
}

func TestArtifactTreeOrderModules(t *testing.T) {
	// A module with more packages than a small limit still lets every other
	// module start in the first round.
	var labeled [][2]any
	for _, pkg := range []string{"p1", "p2", "p3", "p4", "p5", "p6"} {
		labeled = append(labeled, [2]any{"big/" + pkg, orderTestArtifact("big", "tests", "["+pkg+"]", "check")})
	}
	labeled = append(labeled,
		[2]any{"small/q1", orderTestArtifact("small", "tests", "[q1]", "check")},
		[2]any{"lint", orderTestArtifact("lint", "lint")},
	)
	got := orderLabels(t, labeled)
	require.Equal(t, []string{"big/p1", "small/q1", "lint", "big/p2", "big/p3", "big/p4", "big/p5", "big/p6"}, got)
}

func TestArtifactTreeOrderPlainAndSiblingChecks(t *testing.T) {
	// Plain checks are leaves at their own level; two check fields on one
	// collection item are two children of that item; a one-level collection,
	// such as a lint check per project, takes its turn at the top beside
	// the module's other fields.
	got := orderLabels(t, [][2]any{
		{"lint/x", orderTestArtifact("m", "lint", "[x]")},
		{"lint/y", orderTestArtifact("m", "lint", "[y]")},
		{"lint/z", orderTestArtifact("m", "lint", "[z]")},
		{"pkgs/a/unit", orderTestArtifact("m", "pkgs", "[a]", "unit")},
		{"pkgs/a/race", orderTestArtifact("m", "pkgs", "[a]", "race")},
		{"pkgs/b/unit", orderTestArtifact("m", "pkgs", "[b]", "unit")},
		{"fmt", orderTestArtifact("m", "fmt")},
		{"vet", orderTestArtifact("m", "vet")},
	})
	require.Equal(t, []string{
		"lint/x", "pkgs/a/unit", "fmt", "vet",
		"lint/y", "pkgs/b/unit",
		"lint/z", "pkgs/a/race",
	}, got)
}

func TestArtifactTreeOrderKeysAndFieldsDiffer(t *testing.T) {
	// A collection key never matches a field of the same name, and an
	// address that is itself a check and has checks below it takes its turn
	// where it first appeared.
	got := orderLabels(t, [][2]any{
		{"key", orderTestArtifact("m", "c", "[x]")},
		{"field", orderTestArtifact("m", "c", "x")},
		{"self", orderTestArtifact("m", "c")},
		{"field/below", orderTestArtifact("m", "c", "x", "below")},
	})
	require.Equal(t, []string{"key", "field", "self", "field/below"}, got)
}

func TestArtifactTreeOrderWithoutModuleTree(t *testing.T) {
	// A module that failed to load has no module tree: its address is its
	// module and path. Two artifacts of one address keep list order.
	failed := &Artifact{ModuleName: "broken", TypeName: "Check", Path: []string{"check"}}
	failedAgain := &Artifact{ModuleName: "broken", TypeName: "Check", Path: []string{"check"}}
	got := orderLabels(t, [][2]any{
		{"a/1", orderTestArtifact("a", "tests", "[1]")},
		{"a/2", orderTestArtifact("a", "tests", "[2]")},
		{"broken", failed},
		{"broken again", failedAgain},
	})
	require.Equal(t, []string{"a/1", "broken", "a/2", "broken again"}, got)
}

func TestArtifactTreeOrderIsAPermutation(t *testing.T) {
	require.Empty(t, ArtifactTreeOrder(nil))
	var artifacts []*Artifact
	for _, mod := range []string{"a", "b", "c"} {
		for _, pkg := range []string{"1", "2", "3", "4"} {
			for _, test := range []string{"x", "y"} {
				artifacts = append(artifacts, orderTestArtifact(mod, "t", "["+pkg+"]", "["+test+"]"))
			}
		}
	}
	order := ArtifactTreeOrder(artifacts)
	seen := map[int]bool{}
	for _, i := range order {
		require.False(t, seen[i])
		seen[i] = true
	}
	require.Len(t, seen, len(artifacts))
}
