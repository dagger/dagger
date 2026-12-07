package daggercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"dagger.io/dagger"
	"github.com/stretchr/testify/require"
)

func TestMachineCommandAliases(t *testing.T) {
	root := testRootCommand()
	for _, group := range []string{"machine", "mac"} {
		for _, alias := range []string{"ps", "status", "ls", "list"} {
			args := []string{group, alias, "--watch", "--engine=container://engine"}
			cmd, _, err := root.Find(args)
			require.NoError(t, err)
			require.Equal(t, group+" ps", strings.TrimPrefix(cmd.CommandPath(), "dagger "))
			require.True(t, commandHasCapability(cmd, mayCallEngine))
			require.False(t, commandHasCapability(cmd, maySelectWorkspace))
			require.NoError(t, validateFlagCapabilities(root, args))
			require.Equal(t, "plain", commandProgressDefault(args))
		}
	}
}

func TestMachinePSQueriesHostInventory(t *testing.T) {
	const traceID = "aa77bb22cc33dd44aa77bb22cc33dd44"
	const response = `{"data":{"host":{"machineInventory":{"allocations":[
		{"host":"studio","provider":"cua","name":"builder","state":"active","mode":"shared","activeOperations":1,"traceIDs":["` + traceID + `"]},
		{"host":"studio","provider":"lume","name":"vm","state":"unknown","mode":""}
	],"warnings":["partial inventory"]}}}}`
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query dagger.Request
		require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
		require.Contains(t, query.Query, "host { machineInventory { allocations: machines")
		require.Contains(t, query.Query, "traceIDs")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(response)),
		}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })

	var out, stderr bytes.Buffer
	require.NoError(t, runMachinePS(t.Context(), dag, &out, &stderr, false, false))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, "VM", strings.Fields(lines[0])[1])
	require.Equal(t, []string{"cua", "builder", "active", "shared", "1", "-", traceID, "studio"}, strings.Fields(lines[1]))
	require.Equal(t, []string{"lume", "vm", "unknown", "-", "-", "-", "-", "studio"}, strings.Fields(lines[2]))
	require.Equal(t, "partial inventory\n", stderr.String())

	out.Reset()
	stderr.Reset()
	require.NoError(t, runMachinePS(t.Context(), dag, &out, &stderr, true, false))
	require.JSONEq(t, `{"allocations":[
		{"host":"studio","provider":"cua","name":"builder","state":"active","mode":"shared","activeOperations":1,"traceIDs":["`+traceID+`"]},
		{"host":"studio","provider":"lume","name":"vm","state":"unknown","mode":""}
	],"warnings":["partial inventory"]}`, out.String())
	require.Empty(t, stderr.String())
}

func TestMachinePSWatchStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dag, err := dagger.Connect(ctx, dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":{"host":{"machineInventory":{"allocations":[],"warnings":[]}}}}`)),
		}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })

	out := &cancelOnWrite{cancel: cancel}
	require.NoError(t, runMachinePS(ctx, dag, out, io.Discard, true, true))
	require.Equal(t, "{\"allocations\":[],\"warnings\":[]}\n", out.String())
}

type cancelOnWrite struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(p []byte) (int, error) {
	defer w.cancel()
	return w.Buffer.Write(p)
}

func TestMachineStopQueriesHost(t *testing.T) {
	requests := 0
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query dagger.Request
		require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
		require.Contains(t, query.Query, "host { stopMachine(name: $name, force: $force) }")
		require.Equal(t, map[string]any{"name": "managed-vm", "force": requests == 1}, query.Variables)
		requests++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":{"host":{"stopMachine":null}}}`)),
		}, nil
	}}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dag.Close()) })

	require.NoError(t, stopMachine(t.Context(), dag, "managed-vm", false))
	require.NoError(t, stopMachine(t.Context(), dag, "managed-vm", true))
	require.Equal(t, 2, requests)
}
