package daggercmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine"
)

// TestSessionCmdWorkspaceFlag verifies that phase 1 exposes workspace selection
// directly on the hidden session command.
func TestSessionCmdWorkspaceFlag(t *testing.T) {
	cmd := sessionCmd()

	flag := cmd.Flags().Lookup("workspace")
	require.NotNil(t, flag)
	require.Equal(t, "W", flag.Shorthand)
}

func TestSilentFromEnv(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "unset", value: "", want: false},
		{name: "true", value: "true", want: true},
		{name: "one", value: "1", want: true},
		{name: "false", value: "false", want: false},
		{name: "zero", value: "0", want: false},
		{name: "invalid", value: "not-a-bool", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DAGGER_SILENT", test.value)
			require.Equal(t, test.want, silentFromEnv())
		})
	}
}

// TestSessionClientParamsWorkspace verifies that the session command forwards
// its explicit workspace selection into engine client params.
func TestSessionClientParamsWorkspace(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldVersion := sessionVersion
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionVersion = oldVersion
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = "github.com/acme/ws"
	workspaceRef = ""
	sessionVersion = "v1.2.3"
	sessionLoadWorkspaceModules = true

	params, err := sessionClientParams("secret")
	require.NoError(t, err)

	require.Equal(t, "secret", params.SecretToken)
	require.Equal(t, "v1.2.3", params.Version)
	require.True(t, params.LoadWorkspaceModules)
	require.NotNil(t, params.Workspace)
	require.Equal(t, "github.com/acme/ws", *params.Workspace)
}

func TestSessionClientParamsGlobalWorkspace(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldVersion := sessionVersion
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionVersion = oldVersion
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = ""
	workspaceRef = "github.com/acme/global"
	sessionVersion = ""
	sessionLoadWorkspaceModules = false
	sessionSkipWorkspaceModules = false

	params, err := sessionClientParams("secret")
	require.NoError(t, err)

	require.NotNil(t, params.Workspace)
	require.Equal(t, "github.com/acme/global", *params.Workspace)
}

func TestSessionClientParamsRejectConflictingWorkspaceModuleFlags(t *testing.T) {
	oldWorkspace := sessionWorkspace
	oldGlobalWorkspace := workspaceRef
	oldLoad := sessionLoadWorkspaceModules
	oldSkip := sessionSkipWorkspaceModules
	t.Cleanup(func() {
		sessionWorkspace = oldWorkspace
		workspaceRef = oldGlobalWorkspace
		sessionLoadWorkspaceModules = oldLoad
		sessionSkipWorkspaceModules = oldSkip
	})

	sessionWorkspace = ""
	workspaceRef = ""
	sessionLoadWorkspaceModules = true
	sessionSkipWorkspaceModules = true

	_, err := sessionClientParams("secret")
	require.ErrorContains(t, err, "mutually exclusive")
}

func TestSessionExtraModules(t *testing.T) {
	old := sessionExtraModules
	t.Cleanup(func() { sessionExtraModules = old })
	cmd := sessionCmd()
	require.NoError(t, cmd.ParseFlags([]string{
		"--extra-module", `{"ref":"./foo,bar","name":"foo"}`,
		"--extra-module", `{"ref":"./baz","main":true}`,
	}))
	params, err := sessionClientParams("secret")
	require.NoError(t, err)
	require.Equal(t, []engine.ExtraModule{
		{Ref: "./foo,bar", Name: "foo"},
		{Ref: "./baz", Main: true},
	}, params.ExtraModules)
	require.False(t, params.LoadWorkspaceModules)
}

func TestSessionRejectsInvalidExtraModules(t *testing.T) {
	old := sessionExtraModules
	t.Cleanup(func() { sessionExtraModules = old })
	for _, raw := range []string{`{`, `{}`, `{"name":"foo"}`, `{"ref":"foo","main":true,"entrypoint":false}`} {
		sessionExtraModules = []string{raw}
		_, err := sessionClientParams("secret")
		require.ErrorContains(t, err, "--extra-module")
	}
}
