package daggercmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCloudTokenSourceProvisioning(t *testing.T) {
	const repo = "github.com/example/project"
	const sources = `{"org":{"id":"org","name":"acme","mappedSources":[{"provider":"GITHUB","name":"example","id":"42","configUrl":"https://github.com/settings/installations/42"}]}}`
	claimed := false
	writes := 0
	fake := startFakeCloudChecks(t, func(operation string, vars map[string]any) string {
		switch operation {
		case "GetOrgFeatures":
			return featuresActive
		case "GetOrgGitHubSources":
			if vars["org"] == "acme" {
				return sources
			}
		case "GetOrgCheckRepository":
			if vars["org"] != "acme" || vars["repo"] != repo {
				return ""
			}
			if !claimed {
				return `{"org":{"id":"org","name":"acme","checkSource":null,"repoSettings":[]}}`
			}
			return `{"org":{"id":"org","name":"acme","checkSource":{"provider":"GITHUB","installationId":"42"},"repoSettings":[{"repo":"github.com/example/project","effectiveRunChecksOnPullRequest":true,"effectiveRunChecksOnDefaultBranch":true}]}}`
		case "UpdateOrgRepoSettings":
			writes++
			claimed = !claimed
			return `{"updateOrgRepoSettings":true}`
		}
		return ""
	})
	run := func(args ...string) string {
		t.Helper()
		var output string
		daggerCloudWithEnv(t, []string{"DAGGER_CLOUD_TOKEN=dag_acme_token", "DAGGER_CLOUD_URL=" + os.Getenv("DAGGER_CLOUD_URL")}, append([]string{"cloud"}, args...), func(t *testing.T, err error, out, stderr *bytes.Buffer) {
			require.NoError(t, err, stderr.String())
			output = strings.TrimSpace(out.String())
		})
		return output
	}
	require.Contains(t, run("integration", "list", "--json"), "example")
	require.Contains(t, run("checks", "on", repo), "enabled")
	requireRepoSetting(t, fake, "org", map[string]any{"repo": repo, "sourceId": "42", "runChecksOnDefaultBranch": true, "runChecksOnPullRequest": true})
	require.Contains(t, run("checks", "on", repo), "enabled")
	fake.mu.Lock()
	writesAfterEnable := writes
	fake.mu.Unlock()
	require.Equal(t, 1, writesAfterEnable)
	require.Equal(t, "on", run("checks", "status", "-W", repo+"@main"))
	require.Contains(t, run("checks", "off", repo), "disabled")
	requireRepoSetting(t, fake, "org", map[string]any{"repo": repo, "runChecksOnDefaultBranch": false, "runChecksOnPullRequest": false, "runChecksOnBranchPush": false})
	require.Equal(t, "unconfigured", run("checks", "status", "-W", repo+"@main"))
}

func TestCloudTokenOffSurfacesAccessFailure(t *testing.T) {
	startFakeCloudChecks(t, func(operation string, vars map[string]any) string {
		if operation == "GetOrgCheckRepository" && vars["org"] == "override" {
			return `{"errors":[{"message":"unauthorized"}]}`
		}
		return ""
	})
	daggerCloudWithEnv(t, []string{"DAGGER_CLOUD_TOKEN=dag_acme_token", "DAGGER_CLOUD_URL=" + os.Getenv("DAGGER_CLOUD_URL")}, []string{"cloud", "checks", "off", "github.com/example/project", "--org", "override"}, func(t *testing.T, err error, out, stderr *bytes.Buffer) {
		require.Error(t, err)
		require.Contains(t, stderr.String(), "unauthorized")
		require.Empty(t, out.String())
	})
}
