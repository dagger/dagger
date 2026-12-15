package daggercmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListedArtifactPrunedLinkKeepsCoordinates(t *testing.T) {
	var item listedArtifact
	require.NoError(t, json.Unmarshal([]byte(`{
		"uri":"dag+check://?go-test=TestOne",
		"moduleName":"go",
		"path":["go","packages","tests","test"],
		"dimensionKeys":[
			{"dimension":"module","key":"go"},
			{"dimension":"/go/packages","key":"api/v2"},
			{"dimension":"/go/packages/tests","key":"TestOne"},
			{"dimension":"type:Check","key":"go/packages/tests/test"}
		]
	}`), &item))
	require.Equal(t, "go/packages/tests/test", item.fullPath())
	args, err := artifactCLIArguments(item, map[string]string{
		"/go/packages": "go-package", "/go/packages/tests": "go-test", "type:Check": "check",
	}, nil)
	require.NoError(t, err)
	require.Equal(t, "--module=go --go-package=api/v2 --go-test=TestOne --check=go/packages/tests/test", args)
}
