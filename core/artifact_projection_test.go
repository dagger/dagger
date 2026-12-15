package core

import (
	"context"
	"fmt"
	"testing"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/stretchr/testify/require"
)

// composeProjectionFixture mirrors the docker compose module: up on each
// service item, keyed by project and service, and up on the services collection helper,
// keyed by project only.
func composeProjectionFixture(t *testing.T) (*Artifacts, artifactCollectionKeyFunc) {
	project := &ArtifactDimension{Identifier: "DockerProjects", CollectionType: "DockerProjects", ItemType: "DockerProject", Name: "docker-compose-project", QualifiedName: "docker-compose-projects-project"}
	service := &ArtifactDimension{Identifier: "DockerServices", CollectionType: "DockerServices", ItemType: "DockerService", Name: "docker-compose-service", QualifiedName: "docker-compose-projects-services-service"}
	projects := &ModTreeNode{Name: "projects"}
	projectItem := &ModTreeNode{Name: "get", Parent: projects, CollectionDimension: project}
	services := &ModTreeNode{Name: "services", Parent: projectItem}
	serviceItem := &ModTreeNode{Name: "get", Parent: services, CollectionDimension: service}
	all := &Artifacts{Entries: []*Artifact{
		{
			ModuleName: "docker", TypeName: "Service", DimensionKeys: []*ArtifactDimensionKey{},
			Path: []string{"docker", "compose", "projects", "services", "up"},
			Node: &ModTreeNode{Name: "up", Parent: serviceItem},
		},
		{
			ModuleName: "docker", TypeName: "Service", DimensionKeys: []*ArtifactDimensionKey{},
			Path: []string{"docker", "compose", "projects", "services", "all", "up"},
			Node: &ModTreeNode{Name: "up", Parent: &ModTreeNode{Name: "all", Parent: services}},
		},
	}}
	all.AllDimensions = all.DimensionDefinitions()
	all.AllPaths = all.PathIndex()
	require.NoError(t, all.NameEntries())
	return all, func(_ context.Context, receiver *Artifact) ([]collectionKey, error) {
		switch receiver.Node.Name {
		case "projects":
			return []collectionKey{{text: "e2e"}}, nil
		case "services":
			return []collectionKey{{text: "web"}}, nil
		}
		return nil, fmt.Errorf("unexpected collection receiver %q", receiver.Node.Name)
	}
}

func TestArtifactProjection(t *testing.T) {
	all, keys := composeProjectionFixture(t)
	expanded, err := all.expand(t.Context(), keys)
	require.NoError(t, err)
	for i, entry := range expanded.Entries {
		uri, err := entry.URI(false)
		require.NoError(t, err)
		want := []string{"dag://#DockerService.up&docker-compose-project=e2e&docker-compose-service=web", "dag://#DockerProject.services.all.up&docker-compose-project=e2e"}
		require.Equal(t, want[i], uri)
		legacy := []string{"dag://?service=up&docker-compose-project=e2e&docker-compose-service=web", "dag://?service=all/up&docker-compose-project=e2e"}
		for _, printed := range []string{uri, legacy[i]} {
			addr, err := dagaddress.Parse(printed)
			require.NoError(t, err)
			selected, err := all.FilterURI(addr)
			require.NoError(t, err)
			selected, err = selected.expand(t.Context(), keys)
			require.NoError(t, err, printed)
			require.Len(t, selected.Entries, 1, printed)
			require.Equal(t, entry.Path, selected.Entries[0].Path, printed)
			require.Equal(t, entry.DimensionKeys, selected.Entries[0].DimensionKeys, printed)
		}
	}
}

// A suffix selects every matching path. More specific keys retain exact
// selection, and a service dimension excludes the collection-level helper.
func TestArtifactTypeKeySuffixUnion(t *testing.T) {
	all, keys := composeProjectionFixture(t)
	addr, err := dagaddress.Parse("dag://?service=up&docker-compose-project=e2e")
	require.NoError(t, err)
	selected, err := all.FilterURI(addr)
	require.NoError(t, err)
	expanded, err := selected.expand(t.Context(), keys)
	require.NoError(t, err)
	require.Len(t, expanded.Entries, 2)
	require.Equal(t, []string{"docker", "compose", "projects", "services", "up"}, expanded.Entries[0].Path)
	require.Equal(t, []string{"docker", "compose", "projects", "services", "all", "up"}, expanded.Entries[1].Path)

	for address, want := range map[string]string{
		"dag://?service=services/up&docker-compose-project=e2e":                         "docker/compose/projects/services/up",
		"dag://?service=all/up&docker-compose-project=e2e":                              "docker/compose/projects/services/all/up",
		"dag://?service=docker/compose/projects/services/up&docker-compose-project=e2e": "docker/compose/projects/services/up",
	} {
		addr, err := dagaddress.Parse(address)
		require.NoError(t, err)
		selected, err := all.FilterURI(addr)
		require.NoError(t, err)
		selected, err = selected.expand(t.Context(), keys)
		require.NoError(t, err, address)
		require.Len(t, selected.Entries, 1, address)
		require.Equal(t, want, selected.Entries[0].DimensionKeys[len(selected.Entries[0].DimensionKeys)-1].Key, address)
	}
}
