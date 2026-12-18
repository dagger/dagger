package daggercmd

import (
	"testing"

	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestCollectionCommandDimensionUsesItemTypeName(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		collectionModule, itemModule string
		want                         string
	}{
		{"one module defines both types", "prettier", "prettier", "prettier-project"},
		{"another module defines the item type", "prettier", "other", "prettier-projects"},
		{"a type has no module", "prettier", "", "prettier-projects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collectionType := &modTypeDef{
				Kind:     core.TypeDefKindObjectKind,
				AsObject: &modObject{Name: "PrettierProjects", SourceModuleName: tc.collectionModule},
			}
			collection := &modCollection{
				KeyType: &modTypeDef{Kind: core.TypeDefKindStringKind},
				ValueType: &modTypeDef{
					Kind:     core.TypeDefKindObjectKind,
					AsObject: &modObject{Name: "PrettierProject", SourceModuleName: tc.itemModule},
				},
			}

			dimension, err := collectionCommandDimension(
				collectionType,
				collection,
			)
			require.NoError(t, err)
			require.Equal(t, "PrettierProjects", dimension.Identifier)
			require.Equal(t, tc.want, dimension.Name)
			require.Equal(t, "PrettierProjects", dimension.QualifiedName)
			require.Equal(t, tc.want, artifactDimensionFlagNames(
				&cobra.Command{Use: "write"},
				artifact.Dimensions{dimension},
			)[dimension.Identifier].Key)
		})
	}
}
