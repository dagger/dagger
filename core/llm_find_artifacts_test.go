package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// findArtifactsFixture is a scope with a workspace check, a module that
// failed to load, and a bound roster whose members are a collection.
func findArtifactsFixture() (*Artifacts, func(*Artifact) string) {
	member := &ArtifactDimension{
		Kind: "COLLECTION", CollectionType: "RosterMembers", Identifier: "RosterMembers",
		Name: "roster-member", QualifiedName: "RosterMembers", ItemType: "RosterMember",
		KeyName: "name", KeyDescription: "The member's name.\n\nUnique on the roster.", OwnItem: true,
	}
	root := &ModTreeNode{Name: "roster"}
	members := &ModTreeNode{Parent: root, Name: "members", Description: "The roster's members."}
	get := &ModTreeNode{Parent: members, Name: "get", Description: "The member with this name.", CollectionDimension: member}
	// Hard-wrapped, as doc strings often are: only the first paragraph is
	// shown, on one line.
	head := &ModTreeNode{Parent: get, Name: "head", Description: "The member's committed\nhistory.\n\nIts HEAD."}
	lint := &ModTreeNode{Parent: &ModTreeNode{Name: "go"}, Name: "lint", Description: "Lint the Go code."}
	scope := &Artifacts{Entries: []*Artifact{
		{ModuleName: "broken", Path: []string{"broken", "load"}, TypeName: "Check", Directives: []string{"check"},
			LoadFailure: &ModuleLoadFailure{Name: "broken", Message: "loading module \"broken\": boom\nsyntax error"}},
		{ModuleName: "go", Path: []string{"go", "lint"}, TypeName: "Check", Directives: []string{"check"}, Node: lint},
		{ModuleName: "roster", Path: []string{"roster", "members"}, TypeName: "RosterMembers", Node: members},
		{ModuleName: "roster", Path: []string{"roster", "members"}, TypeName: "RosterMember", Node: get},
		{ModuleName: "roster", Path: []string{"roster", "members", "head"}, TypeName: "GitRef", Node: head},
	}}
	scope.AllDimensions = scope.DimensionDefinitions()
	tag := func(entry *Artifact) string {
		if entry.ModuleName == "roster" {
			return "tool Roster, live"
		}
		return ""
	}
	return scope, tag
}

func TestFindArtifactsOverview(t *testing.T) {
	scope, tag := findArtifactsFixture()
	require.Equal(t, `Artifact types in scope (schema paths: modules):
  Check (1): go
  GitRef (1): roster [tool]
  RosterMember (1): roster [tool]
  RosterMembers (1): roster [tool]

Collections (dimensions whose keys address items):
  roster-member: RosterMember items of RosterMembers, keyed by name (The member's name)

Modules that failed to load (they may hide artifacts of any type):
  dag://broken/load?type:Check=/broken/load — LOAD ERROR: loading module "broken": boom
    syntax error

Narrow with type (e.g. type: "Check"), address (e.g. address: "<module>/**") or keys. view: "items" lists every fully keyed address; dimension: "<collection>" lists its keys.`,
		renderArtifactOverview(artifactOverviewOf(scope, tag)))

	require.Equal(t,
		"No artifacts in scope: neither the workspace's modules nor your bound tool modules have any.",
		renderArtifactOverview(artifactOverviewOf(&Artifacts{}, tag)))
}

func TestFindArtifactsCanonicalRows(t *testing.T) {
	scope, tag := findArtifactsFixture()
	scope.Entries = scope.Entries[4:]
	require.NoError(t, scope.NameEntries())

	key := "worker one"
	entry := scope.Entries[0].Clone()
	entry.Node.Parent.CollectionKey = &key
	rows, err := artifactItemRows([]*Artifact{entry}, tag)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "dag://#RosterMember.head&roster-member=worker%20one", rows[0].Address)

	templates, err := renderMatrixTemplates([]artifactRow{
		{Address: "dag://#File&module=alpha&!roster-member"},
		{Address: "dag://#File&module=beta&!roster-member"},
		{Address: "dag://#File&roster-member=chief"},
	}, scope.AllDimensions)
	require.NoError(t, err)
	require.Contains(t, templates, "dag://#File&module=<name>&!roster-member\ndag://#File&roster-member=<name>")
	require.Contains(t, templates, "module=<name> — keys: alpha, beta")
}

func TestFindArtifactsKeys(t *testing.T) {
	scope, _ := findArtifactsFixture()
	dims := scope.DimensionDefinitions()
	member := dims[0]
	require.Equal(t, "RosterMembers", member.Identifier)
	require.Equal(t, `Keys of member (RosterMember, by name: The member's name.):
chief
worker
Select one with keys: {"member": ["<key>"]}.`,
		renderArtifactKeys("member", member, []string{"chief", "worker"}))
	require.Equal(t, `Keys of member (RosterMember, by name: The member's name.): none in this selection.`,
		renderArtifactKeys("member", member, nil))
}

func TestParseFindArtifactsArgs(t *testing.T) {
	args, err := parseFindArtifactsArgs(map[string]any{})
	require.NoError(t, err)
	require.False(t, args.filtered())
	require.Empty(t, args.View)

	args, err = parseFindArtifactsArgs(map[string]any{
		"address": " dag+git-ref://roster/** ", "type": "GitRef",
		"keys": map[string]any{"member": []any{"chief"}, "module": "roster"},
	})
	require.NoError(t, err)
	require.Equal(t, findArtifactsArgs{
		Address: "dag+git-ref://roster/**", Type: "GitRef",
		Keys: map[string][]string{"member": {"chief"}, "module": {"roster"}},
	}, args)
	require.True(t, args.filtered())

	// A dimension implies the keys view.
	args, err = parseFindArtifactsArgs(map[string]any{"dimension": "member"})
	require.NoError(t, err)
	require.Equal(t, findArtifactsViewKeys, args.View)

	_, err = parseFindArtifactsArgs(map[string]any{"dimension": "member", "view": "items"})
	require.ErrorContains(t, err, `dimension is only used by view "keys"`)
	_, err = parseFindArtifactsArgs(map[string]any{"view": "all"})
	require.ErrorContains(t, err, `unknown view "all"`)
	_, err = parseFindArtifactsArgs(map[string]any{"keys": []any{"chief"}})
	require.ErrorContains(t, err, "keys: expected an object")
	_, err = parseFindArtifactsArgs(map[string]any{"limit": 3})
	require.ErrorContains(t, err, `unknown argument "limit"`)
}
