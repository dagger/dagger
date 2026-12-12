package core

// These tests cover what an exec returns for a writable mount: the mount's
// input snapshot when the process left the mount as it was, and a new
// snapshot when it wrote to it.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"regexp"
	"strconv"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/dagql/call"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// An exec that leaves a mounted file and a mounted directory untouched, and
// writes to a third mount, returns the input snapshots of the first two and a
// new snapshot for the third. A later exec on the result that leaves the
// third mount untouched returns that mount's snapshot too: the snapshots a
// chain of execs holds for a mount are one per write, not one per exec. The
// engine's counters of exec outputs say the same.
func (CachePersistenceSuite) TestExecKeepsTheInputOfAnUnchangedMount(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	engineCtr := devEngineContainerWithStateKey(c, "exec-output-"+rand.Text(),
		engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
			cfg.GRPC.DebugAddress = "0.0.0.0:6060"
			return cfg
		}),
		func(ctr *core.Container) *core.Container {
			return ctr.
				WithEnvVariable("_DAGGER_TEST_CONTAINER_PART_DIAGNOSTICS", "1").
				WithEnvVariable("_EXPERIMENTAL_DAGGER_METRICS_ADDR", "0.0.0.0:9090")
		},
	)
	upstream := devEngineContainerAsService(engineCtr)
	tunnel, err := core.NewQuery(c).Host().Tunnel(upstream).Start(ctx)
	require.NoError(t, err)
	endpoint, err := tunnel.Endpoint(ctx, core.ServiceEndpointOpts{Scheme: "tcp"})
	require.NoError(t, err)
	engineClient, err := dagger.Connect(ctx,
		dagger.WithRunnerHost(endpoint),
		dagger.WithLogOutput(testutil.ClientLogOutput(t)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engineClient.Close()) })

	q := core.NewQuery(engineClient)
	input := q.Container().From(alpineImage).
		WithMountedDirectory("/dir", q.Directory().WithNewFile("dir.txt", "dir")).
		WithMountedFile("/file", q.Directory().WithNewFile("file.txt", "file").File("file.txt")).
		WithMountedDirectory("/out", q.Directory().WithNewFile("out.txt", "out"))
	first := input.WithExec([]string{"sh", "-ec", "cat /dir/dir.txt /file >/dev/null; printf written >/out/new.txt"})
	second := first.WithExec([]string{"sh", "-ec", "cat /dir/dir.txt /file /out/new.txt >/dev/null"})
	for _, ctr := range []*core.Container{input, first, second} {
		_, err := ctr.Sync(ctx)
		require.NoError(t, err)
	}

	type partState struct {
		OpenSnapshotID   string `json:"openSnapshotID"`
		StoredSnapshotID string `json:"storedSnapshotID"`
	}
	type rowState struct {
		ID    uint64 `json:"shared_result_id"`
		Value *struct {
			Parts map[string]partState `json:"parts"`
		} `json:"value_state"`
	}
	raw := readCacheDebugSnapshot(ctx, t, c, upstream)
	var snapshot struct {
		Results []rowState `json:"results"`
	}
	require.NoError(t, json.Unmarshal(raw, &snapshot))
	rows := make(map[uint64]rowState, len(snapshot.Results))
	for _, row := range snapshot.Results {
		rows[row.ID] = row
	}
	// snapshotOf is the snapshot a container's mount holds.
	snapshotOf := func(ctr *core.Container, mount string) string {
		t.Helper()
		id, err := ctr.ID(ctx)
		require.NoError(t, err)
		var decoded call.ID
		require.NoError(t, decoded.Decode(string(id)))
		require.True(t, decoded.IsHandle(), "observe the actual retained row")
		row, ok := rows[decoded.EngineResultID()]
		require.True(t, ok, "the engine retains the container's row")
		require.NotNil(t, row.Value)
		part := row.Value.Parts["mount:"+mount]
		snapshotID := part.OpenSnapshotID
		if snapshotID == "" {
			snapshotID = part.StoredSnapshotID
		}
		require.NotEmpty(t, snapshotID, "the container holds a snapshot for %s", mount)
		return snapshotID
	}

	// The engine counted each output: of the six mount outputs of the two
	// execs, five were kept and one, /out of the first exec, was written.
	metrics, err := core.NewQuery(c).Container().From(alpineImage).
		WithServiceBinding("debug-engine", upstream).
		WithEnvVariable("READ_NUMBER", rand.Text()).
		WithExec([]string{"wget", "-qO-", "http://debug-engine:9090/metrics"}).
		Stdout(ctx)
	require.NoError(t, err)
	counted := map[string]int{}
	for _, m := range regexp.MustCompile(`(?m)^dagger_exec_outputs_total\{mount="(\w+)",outcome="(\w+)"\} (\d+)$`).FindAllStringSubmatch(metrics, -1) {
		n, err := strconv.Atoi(m[3])
		require.NoError(t, err)
		counted[m[2]+" "+m[1]] = n
	}
	t.Logf("exec output counts: %v", counted)
	require.Equal(t, 3, counted["kept directory"], "/dir twice, and /out of the second exec")
	require.Equal(t, 2, counted["kept file"], "/file twice")
	require.Equal(t, 1, counted["written directory"], "/out of the first exec")
	require.Zero(t, counted["written file"])
	require.Zero(t, counted["unknown directory"])
	require.Zero(t, counted["unknown file"])
	// Here the roots the execs prepared are their inputs' own, so no output
	// was left to a root that differs.
	require.Zero(t, counted["root_differs directory"])
	require.Zero(t, counted["root_differs file"])

	for _, mount := range []string{"/dir", "/file"} {
		require.Equal(t, snapshotOf(input, mount), snapshotOf(first, mount), "%s was left untouched by the first exec", mount)
		require.Equal(t, snapshotOf(first, mount), snapshotOf(second, mount), "%s was left untouched by the second exec", mount)
	}
	require.NotEqual(t, snapshotOf(input, "/out"), snapshotOf(first, "/out"), "/out was written by the first exec")
	require.Equal(t, snapshotOf(first, "/out"), snapshotOf(second, "/out"), "/out was left untouched by the second exec")

	// A mode the process sets on a mount's root is not lost. The upper
	// directory an exec prepares starts with the mode 0755, whatever its
	// input's is, so the exec that gives the root back the mode 0755 changes
	// nothing in it, but its output is not the input, which has the mode
	// 0700.
	modeOf := func(ctr *core.Container) int {
		t.Helper()
		stat, err := ctr.Directory("/dir").Stat(ctx, ".")
		require.NoError(t, err)
		mode, err := stat.Permissions(ctx)
		require.NoError(t, err)
		return mode
	}
	modes := q.Container().From(alpineImage).WithMountedDirectory("/dir", q.Directory().WithNewFile("f.txt", "f"))
	locked := modes.WithExec([]string{"chmod", "0700", "/dir"})
	require.Equal(t, 0o700, modeOf(locked), "the first exec set the mode")
	unlocked := locked.WithExec([]string{"chmod", "0755", "/dir"})
	require.Equal(t, 0o755, modeOf(unlocked), "the second exec set the mode back")
}
