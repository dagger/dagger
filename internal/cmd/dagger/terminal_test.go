package daggercmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"dagger.io/dagger"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestOpenMacArtifactTerminal(t *testing.T) {
	for _, typ := range []string{"Mac", "MacTenant"} {
		t.Run(typ, func(t *testing.T) {
			calls := 0
			dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
				var query dagger.Request
				require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
				calls++
				var body string
				switch calls {
				case 1:
					require.Contains(t, query.Query, `node(id:"artifact-id")`)
					require.Contains(t, query.Query, "... on Artifact")
					require.Contains(t, query.Query, "value")
					body = `{"data":{"node":{"value":{"id":"mac-id"}}}}`
				case 2:
					require.Contains(t, query.Query, "... on "+typ+" { terminal { id } }")
					require.Equal(t, map[string]any{"id": "mac-id"}, query.Variables)
					body = `{"data":{"node":{"terminal":{"id":"mac-id"}}}}`
				default:
					t.Fatalf("unexpected GraphQL request %s", query.Query)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}}))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, dag.Close()) })
			require.NoError(t, openMacArtifactTerminal(t.Context(), dag, shellArtifact{ID: "artifact-id", Type: typ}))
			require.Equal(t, 2, calls)
		})
	}
}

func TestShellCommandFlagValidation(t *testing.T) {
	parent := shellCmd.Parent()
	oldListMode := terminalListMode
	oldCommand := terminalCommand
	oldCopies := terminalCopies
	oldInits := terminalInits
	flags := []string{"command", "list", "copy", "init"}
	resetFlags := func() {
		for _, name := range flags {
			shellCmd.Flags().Lookup(name).Changed = false
		}
	}
	t.Cleanup(func() {
		parent.AddCommand(shellCmd)
		terminalListMode = oldListMode
		terminalCommand = oldCommand
		terminalCopies = oldCopies
		terminalInits = oldInits
		resetFlags()
	})

	setupCalled := false
	root := &cobra.Command{
		Use:           "dagger",
		SilenceErrors: true,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			setupCalled = true
			return fmt.Errorf("setup must not run")
		},
	}
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.AddGroup(&cobra.Group{ID: shellCmd.GroupID})
	parent.RemoveCommand(shellCmd)
	root.AddCommand(shellCmd)

	for _, tc := range []struct {
		args []string
		err  string
	}{
		{[]string{"-l", "-c", "ls"}, "--list and --command cannot be used together"},
		{[]string{"-l", "--copy", "src"}, "--list and --copy cannot be used together"},
		{[]string{"-l", "--init", "echo hello"}, "--list and --init cannot be used together"},
		{[]string{"go:dev", "ls"}, "accepts at most 1 arg(s), received 2"},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) {
			resetFlags()
			terminalListMode = false
			setupCalled = false
			root.SetArgs(append([]string{"shell"}, tc.args...))

			err := root.Execute()
			require.EqualError(t, err, tc.err)
			require.False(t, setupCalled)
		})
	}

	help := renderHelp(t, shellCmd)
	require.Contains(t, help, "--command")
	require.Contains(t, help, "--list")
}

func TestParseTerminalCopy(t *testing.T) {
	for _, tc := range []struct {
		arg, path, source, err string
	}{
		{arg: "./src", path: ".", source: "./src"},
		{arg: "/app=./src", path: "/app", source: "./src"},
		{arg: "app=https://github.com/dagger/dagger#main", path: "app", source: "https://github.com/dagger/dagger#main"},
		{arg: "https://example.com/repo?ref=main", path: ".", source: "https://example.com/repo?ref=main"},
		{arg: "=./src", err: `invalid --copy "=./src": expected [PATH=]SOURCE`},
		{arg: "/app=", err: `invalid --copy "/app=": expected [PATH=]SOURCE`},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			path, source, err := parseTerminalCopy(tc.arg)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.path, path)
			require.Equal(t, tc.source, source)
		})
	}
}
