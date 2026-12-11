package daggercmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupListedArtifacts(t *testing.T) {
	group := "dag+check://rows/check?module=app&!Cell"
	first := listedArtifact{URI: "dag+check://?row=top", GroupURI: group}
	second := listedArtifact{URI: "dag+check://?row=bottom", GroupURI: group}
	require.Equal(t, []listedArtifact{first}, groupListedArtifacts([]listedArtifact{first}))
	rows := groupListedArtifacts([]listedArtifact{first, second})
	require.Len(t, rows, 1)
	require.Equal(t, group, rows[0].URI)
}
