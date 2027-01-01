package core

// These tests cover engine state that must persist across restarts. They verify
// disk persistence for cached module calls and context inputs.
//
// See also:
// - engine_test.go: engine lifecycle behavior.
// - cross_session_test.go: behavior across Dagger sessions.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/distconsts"
	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql"
)

// readCacheDebugSnapshot reads the dagql cache snapshot of the engine svc
// runs, from its debug endpoint. The snapshot lists every entry the engine
// holds, several MB once the engine has merged its image's entries, so it is
// written to a file and exported, not printed: an exec's output and a string
// a call returns both go into the run's logs, which every client holds.
func readCacheDebugSnapshot(ctx context.Context, t *testctx.T, c *dagger.Client, svc *core.Service) []byte {
	t.Helper()
	const path = "/snapshot.json"
	exported, err := core.NewQuery(c).Container().From(alpineImage).
		WithServiceBinding("debug-engine", svc).
		WithEnvVariable("READ_NUMBER", rand.Text()).
		WithExec([]string{"wget", "-qO", path, "http://debug-engine:6060/debug/dagql/cache"}).
		File(path).
		Export(ctx, filepath.Join(t.TempDir(), "snapshot.json"))
	require.NoError(t, err)
	raw, err := os.ReadFile(exported)
	require.NoError(t, err)
	return raw
}

//nolint:gocyclo // Independent restart subtests share engine fixtures; the metric counts their bodies together.
func (CachePersistenceSuite) TestDiskPersistenceAcrossRestart(ctx context.Context, t *testctx.T) {
	const persistenceTestGCThresholdBytes = "1000000000000000"

	engineWithPersistenceTestGC := func(ctx context.Context, t *testctx.T) func(*core.Container) *core.Container {
		t.Helper()
		return engineWithConfig(
			ctx,
			t,
			engineConfigWithEnabled(true),
			engineConfigWithGC(
				persistenceTestGCThresholdBytes,
				"0",
				persistenceTestGCThresholdBytes,
				"0",
			),
		)
	}

	startEngineWithClientOpts := func(
		client *dagger.Client,
		ctx context.Context,
		t *testctx.T,
		stateKey string,
		clientOpts []dagger.ClientOpt,
		opts ...func(*core.Container) *core.Container,
	) (*core.Service, *core.HostTunnel, *dagger.Client) {
		t.Helper()

		engineCtr := devEngineContainerWithStateKey(client, stateKey, opts...)
		upstreamSvc := devEngineContainerAsService(engineCtr)
		engineSvc, endpoint, err := startTunnelURL(ctx, core.NewQuery(client), upstreamSvc, 0, "tcp")
		require.NoError(t, err)

		connectOpts := []dagger.ClientOpt{
			dagger.WithRunnerHost(endpoint),
			dagger.WithLogOutput(testutil.ClientLogOutput(t)),
		}
		connectOpts = append(connectOpts, clientOpts...)
		engineClient, err := dagger.Connect(ctx, connectOpts...)
		require.NoError(t, err)
		return upstreamSvc, engineSvc, engineClient
	}

	startEngine := func(
		client *dagger.Client,
		ctx context.Context,
		t *testctx.T,
		stateKey string,
		opts ...func(*core.Container) *core.Container,
	) (*core.Service, *core.HostTunnel, *dagger.Client) {
		t.Helper()
		return startEngineWithClientOpts(client, ctx, t, stateKey, nil, opts...)
	}

	stopEngine := func(
		ctx context.Context,
		t *testctx.T,
		upstreamSvc *core.Service,
		engineSvc *core.HostTunnel,
		engineClient *dagger.Client,
	) {
		t.Helper()
		if engineClient != nil {
			require.NoError(t, engineClient.Close(), "close nested engine client")
		}
		if upstreamSvc != nil {
			_, err := upstreamSvc.Stop(ctx)
			require.NoError(t, err, "stop nested engine before restart")
		}
		if engineSvc != nil {
			err := engineSvc.Stop(ctx)
			require.NoError(t, err, "stop nested engine tunnel")
		}
	}

	type savedSnapshotRow struct {
		ID      uint64                          `json:"shared_result_id"`
		Payload string                          `json:"payload_state"`
		Call    *dagql.ResultCall               `json:"result_call"`
		Links   []struct{ RefKey, Role string } `json:"snapshot_links"`
		Value   *struct {
			StoredSnapshotID string            `json:"storedSnapshotID"`
			OpenSnapshotID   string            `json:"openSnapshotID"`
			Counts           map[string]uint64 `json:"counts"`
		} `json:"value_state"`
	}
	snapshotTestOptions := func(ctx context.Context, t *testctx.T) []func(*core.Container) *core.Container {
		return []func(*core.Container) *core.Container{
			engineWithPersistenceTestGC(ctx, t),
			engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
				cfg.GRPC.DebugAddress = "0.0.0.0:6060"
				return cfg
			}),
			func(ctr *core.Container) *core.Container {
				return ctr.WithEnvVariable("_DAGGER_TEST_CONTAINER_PART_DIAGNOSTICS", "1")
			},
		}
	}
	readSnapshotRows := func(ctx context.Context, t *testctx.T, c *dagger.Client, svc *core.Service) map[uint64]savedSnapshotRow {
		t.Helper()
		raw := readCacheDebugSnapshot(ctx, t, c, svc)
		var snapshot struct {
			Results []savedSnapshotRow `json:"results"`
		}
		require.NoError(t, json.Unmarshal(raw, &snapshot))
		rows := make(map[uint64]savedSnapshotRow, len(snapshot.Results))
		for _, row := range snapshot.Results {
			rows[row.ID] = row
		}
		return rows
	}
	snapshotResultID := func(t *testctx.T, raw string) uint64 {
		t.Helper()
		var id call.ID
		require.NoError(t, id.Decode(raw))
		require.True(t, id.IsHandle())
		return id.EngineResultID()
	}
	checkSnapshotClosed := func(t *testctx.T, row savedSnapshotRow, snapshotID string) {
		t.Helper()
		require.NotNil(t, row.Value)
		require.Equal(t, snapshotID, row.Value.StoredSnapshotID)
		require.Empty(t, row.Value.OpenSnapshotID)
		require.Zero(t, row.Value.Counts["storedOpen"])
	}
	logSnapshotRow := func(t *testctx.T, checkpoint string, row savedSnapshotRow) {
		t.Helper()
		data, err := json.Marshal(row)
		require.NoError(t, err)
		t.Logf("%s: %s", checkpoint, data)
	}

	t.Run("lazy values survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		requests := atomic.Int64{}
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); fmt.Fprint(w, "saved HTTP body\n") }))
		defer origin.Close()
		port := origin.Listener.Addr().(*net.TCPAddr).Port
		const hostname = "saved-operation-origin"
		source := core.NewQuery(c).Host().Service([]core.PortForward{{Backend: port, Frontend: port}}).WithHostname(hostname)
		opts := snapshotTestOptions(ctx, t)
		opts = append(opts, func(ctr *core.Container) *core.Container { return ctr.WithServiceBinding(hostname, source) })
		stateKey := "lazy-operations-" + rand.Text()
		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		file := core.NewQuery(a).HTTP(fmt.Sprintf("http://%s:%d/data", hostname, port))
		body, err := file.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "saved HTTP body\n", body)
		fileID, err := file.ID(ctx)
		require.NoError(t, err)
		goSDK, err := devEngineContainer(c).EnvVariable(ctx, distconsts.GoSDKDigestEnvName)
		require.NoError(t, err)
		require.NotEmpty(t, goSDK)
		var sdk struct {
			Bundled struct {
				ID core.ID `json:"id"`
			} `json:"__bundledDirectory"`
			Schema struct {
				ID       core.ID `json:"id"`
				Contents string  `json:"contents"`
			} `json:"__schemaJSONFile"`
		}
		require.NoError(t, a.Do(ctx, &dagger.Request{Query: `query($digest: String!) { __bundledDirectory(digest: $digest) { id } __schemaJSONFile { id contents } }`, Variables: map[string]any{"digest": goSDK}}, &dagger.Response{Data: &sdk}))
		require.NotEmpty(t, sdk.Schema.Contents)
		rowsA := readSnapshotRows(ctx, t, c, upA)
		fileRowID := snapshotResultID(t, string(fileID))
		schemaRowID := snapshotResultID(t, string(sdk.Schema.ID))
		bundledRowID := snapshotResultID(t, string(sdk.Bundled.ID))
		require.Equal(t, "__httpFile", rowsA[fileRowID].Call.Field)
		require.Equal(t, "__schemaJSONFile", rowsA[schemaRowID].Call.Field)
		require.Empty(t, rowsA[bundledRowID].Links, "an unread bundled directory installs nothing before the first shutdown")
		requestsBefore := requests.Load()
		stopEngine(ctx, t, upA, tunnelA, a)
		upA = nil
		tunnelA = nil
		a = nil
		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		fileB := core.Ref[*core.File](core.NewQuery(b), fileID)
		body, err = fileB.Contents(ctx, core.FileContentsOpts{LimitLines: 1})
		require.NoError(t, err)
		require.Equal(t, "saved HTTP body\n", body)
		schemaB := core.Ref[*core.File](core.NewQuery(b), sdk.Schema.ID)
		body, err = schemaB.Contents(ctx, core.FileContentsOpts{LimitLines: 1})
		require.NoError(t, err)
		require.Equal(t, sdk.Schema.Contents, body)
		entries, err := core.Ref[*core.Directory](core.NewQuery(b), sdk.Bundled.ID).Entries(ctx, core.DirectoryEntriesOpts{Path: "sdk/runtime"})
		require.NoError(t, err)
		require.Contains(t, entries, "main.dang", "the bundled directory installs from the image after restart")
		require.Equal(t, requestsBefore, requests.Load(), "ready HTTP snapshot contacted its origin")
		rowsB := readSnapshotRows(ctx, t, c, upB)
		require.EqualValues(t, 1, rowsB[fileRowID].Value.Counts["storedOpen"])
		require.EqualValues(t, 1, rowsB[schemaRowID].Value.Counts["storedOpen"])
		require.NotEmpty(t, rowsB[bundledRowID].Links)
	})

	t.Run("changeset merge operation survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "changeset-operation-" + rand.Text()
		opts := snapshotTestOptions(ctx, t)
		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		base := core.NewQuery(a).Directory().WithNewFile("base.txt", "base")
		ours := base.WithNewFile("ours.txt", "ours").Changes(base)
		theirs := base.WithNewFile("theirs.txt", "theirs").Changes(base)
		third := base.WithNewFile("third.txt", "third").Changes(base)
		empty := base.Changes(base)
		oursID, err := ours.ID(ctx)
		require.NoError(t, err)
		theirsID, err := theirs.ID(ctx)
		require.NoError(t, err)
		thirdID, err := third.ID(ctx)
		require.NoError(t, err)
		cases := []struct {
			field  string
			value  *core.Changeset
			inputs []core.ID
		}{
			{"__mergeWithChangeset", ours.WithChangeset(theirs, core.ChangesetWithChangesetOpts{OnConflict: core.ChangesetMergeConflictFail}), []core.ID{theirsID}},
			{"__mergeWithChangesets", ours.WithChangesets([]*core.Changeset{empty, theirs, empty, third}, core.ChangesetWithChangesetsOpts{OnConflict: core.ChangesetsMergeConflictFail}), []core.ID{theirsID, thirdID}},
		}
		var savedIDs []core.ID
		var afterIDs []core.ID
		var beforeIDs []core.ID
		for _, tc := range cases {
			contents, err := tc.value.After().File("ours.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "ours", contents)
			contents, err = tc.value.After().File("theirs.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "theirs", contents)
			if len(tc.inputs) == 2 {
				contents, err = tc.value.After().File("third.txt").Contents(ctx)
				require.NoError(t, err)
				require.Equal(t, "third", contents)
			}
			id, err := tc.value.ID(ctx)
			require.NoError(t, err)
			savedIDs = append(savedIDs, id)
			afterID, err := tc.value.After().ID(ctx)
			require.NoError(t, err)
			afterIDs = append(afterIDs, afterID)
			beforeID, err := tc.value.Before().ID(ctx)
			require.NoError(t, err)
			beforeIDs = append(beforeIDs, beforeID)
			frame := readSnapshotRows(ctx, t, c, upA)[snapshotResultID(t, string(afterID))].Call
			require.NotNil(t, frame)
			require.Equal(t, dagql.ResultCallKindField, frame.Kind)
			require.Equal(t, tc.field, frame.Field)
			require.NotNil(t, frame.Receiver)
			require.Equal(t, snapshotResultID(t, string(oursID)), frame.Receiver.ResultID)
			args := map[string]*dagql.ResultCallLiteral{}
			for _, arg := range frame.Args {
				args[arg.Name] = arg.Value
			}
			require.NotNil(t, args["onConflict"])
			require.NotNil(t, args["changes"])
			require.Equal(t, "FAIL", args["onConflict"].EnumValue)
			inputs := args["changes"].ListItems
			if len(tc.inputs) == 1 {
				inputs = []*dagql.ResultCallLiteral{args["changes"]}
			}
			require.Len(t, inputs, len(tc.inputs))
			for i, input := range inputs {
				require.NotNil(t, input.ResultRef)
				require.Equal(t, snapshotResultID(t, string(tc.inputs[i])), input.ResultRef.ResultID)
			}
		}
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil
		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		for i, id := range savedIDs {
			restored := core.Ref[*core.Changeset](core.NewQuery(b), id)
			afterID, err := restored.After().ID(ctx)
			require.NoError(t, err)
			require.Equal(t, afterIDs[i], afterID)
			beforeID, err := restored.Before().ID(ctx)
			require.NoError(t, err)
			require.Equal(t, beforeIDs[i], beforeID)
			contents, err := restored.After().File("theirs.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "theirs", contents)
		}
	})

	t.Run("imported host directory projection keeps its digest after restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "imported-hash-restart-" + rand.Text()
		dir := t.TempDir()
		for _, name := range []string{"before", "warm", "after"} {
			require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, name, "source.txt"), []byte("unchanged source"), 0o644))
		}
		clientOpts := []dagger.ClientOpt{dagger.WithWorkdir(dir)}
		// The random output reveals whether the command executed again.
		action := func(client *dagger.Client, source *core.Directory) (string, error) {
			return core.NewQuery(client).Container().From(alpineImage).
				WithMountedDirectory("/source", source).
				WithExec([]string{"sh", "-ec", "cat /source/source.txt >/dev/null; cat /proc/sys/kernel/random/uuid"}).
				Stdout(ctx)
		}

		upA, tunnelA, a := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		hostA, err := core.NewQuery(a).Host().Directory(".").Sync(ctx)
		require.NoError(t, err)
		hostID, err := hostA.ID(ctx)
		require.NoError(t, err)
		beforeSource := hostA.Directory("before")
		beforeDigest, err := beforeSource.Digest(ctx)
		require.NoError(t, err)
		beforeToken, err := action(a, beforeSource)
		require.NoError(t, err)
		warmToken, err := action(a, hostA.Directory("warm"))
		require.NoError(t, err)
		// A mount keeps its source's root, which the container's directory at
		// the mount point reports, so identical files mounted from two roots
		// make two containers.
		require.NotEqual(t, beforeToken, warmToken, "identical files mounted from another root should execute the action again")
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		upB, tunnelB, b := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		// Read the restored result by its handle. A fresh host import would
		// recreate the XXH3 records and hide their loss across the restart.
		restored := core.Ref[*core.Directory](core.NewQuery(b), hostID)
		originalToken, err := action(b, restored.Directory("before"))
		require.NoError(t, err)
		require.Equal(t, beforeToken, originalToken, "the original action result must survive restart")

		// This projection was never requested before the restart. Its bytes
		// match the old source, so its digest should match; it is mounted from
		// another root, so its action executes again.
		afterSource := restored.Directory("after")
		afterDigest, err := afterSource.Digest(ctx)
		require.NoError(t, err)
		afterToken, err := action(b, afterSource)
		require.NoError(t, err)
		t.Logf("unchanged projection after restart: before digest=%s after digest=%s action reused=%t", beforeDigest, afterDigest, beforeToken == afterToken)
		require.Equal(t, beforeDigest, afterDigest, "unchanged content should keep its imported digest across restart")
		require.NotEqual(t, beforeToken, afterToken, "identical files mounted from another root should execute the action again")
	})

	t.Run("dockerBuild with cache mounts survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-docker-build-state-" + rand.Text()
		dir := t.TempDir()
		writeFile := func(name, contents string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644))
		}
		// Each RUN records a random token in the image and appends it to its
		// cache mount, so the image shows whether the RUN executed again and
		// the mount shows whether its contents outlived the restart. One cache
		// mount is seeded from an empty stage owned by a non-root user, the
		// other is owned through uid=; these are the two shapes in #14749.
		writeFile("Dockerfile", fmt.Sprintf(`FROM scratch AS cache-seed
USER 65532:65532
WORKDIR /seed

FROM %s
COPY deps.txt /app/deps.txt
RUN --mount=type=cache,id=seeded,target=/cache/seeded,from=cache-seed,source=/seed \
    sh -ec 'cat /proc/sys/kernel/random/uuid > /app/seeded; cat /app/seeded >> /cache/seeded/log; cp /cache/seeded/log /app/seeded-log'
RUN --mount=type=cache,id=uid,target=/cache/uid,uid=65532 \
    sh -ec 'cat /proc/sys/kernel/random/uuid > /app/uid; cat /app/uid >> /cache/uid/log; cp /cache/uid/log /app/uid-log'
COPY src /app/src
`, alpineImage))
		writeFile("deps.txt", "deps v1\n")
		writeFile("src/main.txt", "source v1\n")
		clientOpts := []dagger.ClientOpt{dagger.WithWorkdir(dir)}

		type buildOutput struct{ seeded, seededLog, uid, uidLog, src string }
		build := func(ctx context.Context, t *testctx.T, client *dagger.Client) buildOutput {
			t.Helper()
			ctr := core.NewQuery(client).Host().Directory(".").DockerBuild()
			read := func(path string) string {
				out, err := ctr.File(path).Contents(ctx)
				require.NoError(t, err)
				return strings.TrimSpace(out)
			}
			return buildOutput{
				seeded:    read("/app/seeded"),
				seededLog: read("/app/seeded-log"),
				uid:       read("/app/uid"),
				uidLog:    read("/app/uid-log"),
				src:       read("/app/src/main.txt"),
			}
		}

		upA, tunnelA, a := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		first := build(ctx, t, a)
		require.Equal(t, "source v1", first.src)
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		// A change to the build context that the RUNs don't read, as a new
		// commit brings.
		writeFile("src/main.txt", "source v2\n")

		upB, tunnelB, b := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		second := build(ctx, t, b)
		require.Equal(t, "source v2", second.src)
		require.Equal(t, first.seeded, second.seeded, "RUN with a seeded cache mount should be reused after restart")
		require.Equal(t, first.uid, second.uid, "RUN with a uid-owned cache mount should be reused after restart")

		stopEngine(ctx, t, upB, tunnelB, b)
		upB, tunnelB, b = nil, nil, nil

		// A dependency change reruns both RUNs; their cache mounts should
		// still hold what the first engine wrote.
		writeFile("deps.txt", "deps v2\n")

		upC, tunnelC, cc := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upC, tunnelC, cc) })
		third := build(ctx, t, cc)
		require.NotEqual(t, first.seeded, third.seeded)
		require.NotEqual(t, first.uid, third.uid)
		require.Equal(t, first.seeded+"\n"+third.seeded, third.seededLog, "seeded cache mount contents should survive restart")
		require.Equal(t, first.uid+"\n"+third.uid, third.uidLog, "uid-owned cache mount contents should survive restart")
	})

	t.Run("directory and file restore without opening", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "directory-file-" + rand.Text()
		opts := snapshotTestOptions(ctx, t)
		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		d := core.NewQuery(a).Directory().WithNewFile("a.txt", "hello")
		g := d.File("a.txt").WithName("b.txt")
		h := d.File("a.txt").WithName("c.txt")
		p1 := core.NewQuery(a).Directory().WithNewFile("sub/base", "one").Directory("sub").WithNewFile("probe", "p1")
		p2 := core.NewQuery(a).Directory().WithNewFile("sub/base", "two").Directory("sub").WithNewFile("probe", "p2")
		for _, dir := range []*core.Directory{d, p1, p2} {
			_, err := dir.Sync(ctx)
			require.NoError(t, err)
		}
		for _, file := range []*core.File{g, h} {
			_, err := file.Sync(ctx)
			require.NoError(t, err)
		}
		dID, err := d.ID(ctx)
		require.NoError(t, err)
		gID, err := g.ID(ctx)
		require.NoError(t, err)
		hID, err := h.ID(ctx)
		require.NoError(t, err)
		p1ID, err := p1.ID(ctx)
		require.NoError(t, err)
		p2ID, err := p2.ID(ctx)
		require.NoError(t, err)
		m, err := core.NewQuery(a).Container().From(alpineImage).Sync(ctx)
		require.NoError(t, err)
		mID, err := m.ID(ctx)
		require.NoError(t, err)
		qID, err := m.WithExec([]string{"sh", "-ec", "echo pending > /pending"}).ID(ctx)
		require.NoError(t, err)
		ids := map[string]uint64{
			"d": snapshotResultID(t, string(dID)), "g": snapshotResultID(t, string(gID)),
			"h": snapshotResultID(t, string(hID)), "p1": snapshotResultID(t, string(p1ID)), "p2": snapshotResultID(t, string(p2ID)),
		}
		rows := readSnapshotRows(ctx, t, c, upA)
		saved := map[string]string{}
		for name, id := range ids {
			require.NotNil(t, rows[id].Value)
			saved[name] = rows[id].Value.OpenSnapshotID
			require.NotEmpty(t, saved[name])
			logSnapshotRow(t, "before first shutdown "+name, rows[id])
		}
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		dB, gB := core.Ref[*core.Directory](core.NewQuery(b), dID), core.Ref[*core.File](core.NewQuery(b), gID)
		name, err := dB.Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "/", name)
		name, err = gB.Name(ctx)
		require.NoError(t, err)
		require.Equal(t, "b.txt", name)
		rows = readSnapshotRows(ctx, t, c, upB)
		for _, name := range []string{"d", "g"} {
			checkSnapshotClosed(t, rows[ids[name]], saved[name])
		}
		_, err = core.Ref[*core.Directory](core.NewQuery(b), p1ID).Diff(core.Ref[*core.Directory](core.NewQuery(b), p2ID)).ID(ctx)
		require.NoError(t, err)
		hB := core.Ref[*core.File](core.NewQuery(b), hID)
		fresh := core.NewQuery(b).Directory().WithNewFile("seed", "fresh").File("seed").WithName("fresh.txt")
		_, err = core.NewQuery(b).Directory().WithFiles("/copy", []*core.File{hB, fresh}).ID(ctx)
		require.NoError(t, err)
		freshID, err := fresh.ID(ctx)
		require.NoError(t, err)
		_, err = core.Ref[*core.Container](core.NewQuery(b), qID).WithFiles("/copy", []*core.File{hB}).ID(ctx)
		require.NoError(t, err)
		rows = readSnapshotRows(ctx, t, c, upB)
		for name, id := range ids {
			checkSnapshotClosed(t, rows[id], saved[name])
		}
		require.NotEmpty(t, rows[snapshotResultID(t, string(freshID))].Value.OpenSnapshotID, "fresh source still evaluates during name collection")
		mB, err := core.Ref[*core.Container](core.NewQuery(b), mID).Sync(ctx)
		require.NoError(t, err)
		_, err = mB.WithFiles("/copy", []*core.File{hB}).ID(ctx)
		require.NoError(t, err)
		rows = readSnapshotRows(ctx, t, c, upB)
		require.EqualValues(t, 1, rows[ids["h"]].Value.Counts["storedOpen"], "materialized container copies eagerly")
		for _, name := range []string{"d", "g", "p1", "p2"} {
			checkSnapshotClosed(t, rows[ids[name]], saved[name])
			logSnapshotRow(t, "middle engine "+name, rows[ids[name]])
		}
		stopEngine(ctx, t, upB, tunnelB, b)
		upB, tunnelB, b = nil, nil, nil

		upC, tunnelC, last := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upC, tunnelC, last) })
		dC, gC := core.Ref[*core.Directory](core.NewQuery(last), dID), core.Ref[*core.File](core.NewQuery(last), gID)
		_, err = dC.ID(ctx)
		require.NoError(t, err)
		_, err = gC.ID(ctx)
		require.NoError(t, err)
		rows = readSnapshotRows(ctx, t, c, upC)
		for _, name := range []string{"d", "g"} {
			checkSnapshotClosed(t, rows[ids[name]], saved[name])
		}
		contents, err := gC.Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "hello", contents)
		entries, err := dC.Entries(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"a.txt"}, entries)
		rows = readSnapshotRows(ctx, t, c, upC)
		for _, name := range []string{"d", "g"} {
			require.Equal(t, saved[name], rows[ids[name]].Value.OpenSnapshotID)
			require.EqualValues(t, 1, rows[ids[name]].Value.Counts["storedOpen"])
			logSnapshotRow(t, "last engine after demand "+name, rows[ids[name]])
		}
	})

	t.Run("module function directory list survives repeated restarts", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "directory-list-" + rand.Text()
		opts := snapshotTestOptions(ctx, t)
		request := func(client *dagger.Client, fields string) []string {
			t.Helper()
			raw, err := moduleFixture(t, client, "go/persisted-directory-list").
				WithEnvVariable("REQUEST_NUMBER", rand.Text()).
				With(daggerQueryAt(".", "{directories{"+fields+"}} ")).Stdout(ctx)
			require.NoError(t, err)
			var response struct {
				Directories []struct {
					ID      string   `json:"id"`
					Entries []string `json:"entries"`
				} `json:"directories"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &response))
			require.Len(t, response.Directories, 2)
			ids := make([]string, len(response.Directories))
			for i, dir := range response.Directories {
				ids[i] = dir.ID
				if fields != "id" {
					require.NotEmpty(t, dir.Entries, "every first-engine directory is evaluated")
				}
			}
			return ids
		}
		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		ids := request(a, "id entries")
		rows := readSnapshotRows(ctx, t, c, upA)
		var listID uint64
		for id, row := range rows {
			if row.Call != nil && row.Call.Field == "directories" && row.Call.Type != nil &&
				row.Call.Type.Elem != nil && row.Call.Type.Elem.NamedType == "Directory" {
				require.Zero(t, listID, "one module function list row")
				listID = id
			}
		}
		require.NotZero(t, listID)
		require.Equal(t, "materialized", rows[listID].Payload)
		logSnapshotRow(t, "list first engine parent", rows[listID])
		saved := make([]string, len(ids))
		for i, id := range ids {
			row := rows[snapshotResultID(t, id)]
			require.NotNil(t, row.Value)
			saved[i] = row.Value.OpenSnapshotID
			require.NotEmpty(t, saved[i])
			logSnapshotRow(t, "list first engine", row)
		}
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil
		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		rows = readSnapshotRows(ctx, t, c, upB)
		require.Equal(t, "imported_lazy_envelope", rows[listID].Payload)
		logSnapshotRow(t, "list middle engine before request", rows[listID])
		middleIDs := request(b, "id")
		for i, id := range middleIDs {
			require.Equal(t, snapshotResultID(t, ids[i]), snapshotResultID(t, id), "middle engine preserves each exact child row")
		}
		rows = readSnapshotRows(ctx, t, c, upB)
		require.Equal(t, "materialized", rows[listID].Payload)
		logSnapshotRow(t, "list middle engine after request", rows[listID])
		for i, id := range middleIDs {
			row := rows[snapshotResultID(t, id)]
			checkSnapshotClosed(t, row, saved[i])
			logSnapshotRow(t, "list middle engine IDs only", row)
		}
		stopEngine(ctx, t, upB, tunnelB, b)
		upB, tunnelB, b = nil, nil, nil
		upC, tunnelC, last := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upC, tunnelC, last) })
		lastIDs := request(last, "id")
		for i, id := range lastIDs {
			require.Equal(t, snapshotResultID(t, ids[i]), snapshotResultID(t, id))
		}
		contents, err := core.Ref[*core.Directory](core.NewQuery(last), core.ID(lastIDs[0])).File("one.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "first", contents)
		rows = readSnapshotRows(ctx, t, c, upC)
		first := rows[snapshotResultID(t, lastIDs[0])]
		require.EqualValues(t, 1, first.Value.Counts["storedOpen"])
		require.Equal(t, saved[0], first.Value.OpenSnapshotID)
		checkSnapshotClosed(t, rows[snapshotResultID(t, lastIDs[1])], saved[1])
		logSnapshotRow(t, "list last engine first child read", first)
	})

	// A module function's run is a process of the engine that ran it: what it
	// returns names that engine's results by handle. Its exec answers only the
	// evaluation that made it, so a call dagql evaluates again after a restart,
	// here after a failed attempt, runs the function again rather than being
	// served the old process's output.
	t.Run("a module function's run doesn't answer it after a restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "entrypoint-run-" + rand.Text()
		runID := rand.Text()
		failedAfter := regexp.MustCompile(`failed after \W*([0-9a-f-]{36})`)
		nonce := func(client *dagger.Client) string {
			t.Helper()
			require.NoError(t, nonceModule(client, runID).AsModuleSource().AsModule().Serve(ctx))
			_, err := testutil.QueryWithClient[struct{ Nonces struct{ Failing string } }](client, t, `{nonces{failing}}`, nil)
			require.Error(t, err)
			match := failedAfter.FindStringSubmatch(err.Error())
			require.NotNil(t, match, err.Error())
			return match[1]
		}

		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		before := nonce(a)
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		require.NotEqual(t, before, nonce(b), "the run before the restart doesn't answer the call after it: the function runs again")
	})

	// The container that an entrypoint's runtime member builds is kept for the
	// module, and not only the execs that built it: the member's random string
	// would differ if it were evaluated again.
	t.Run("a module entrypoint's runtime survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "entrypoint-runtime-" + rand.Text()
		entrypoint := takesRuntime(fmt.Sprintf(`container
      .from(%q)
      .withNewFile("/random", Random.string)
      .withExec(["cp", "/random", "/built"])`, alpineImage))
		built := func(client *dagger.Client, nonce string) string {
			t.Helper()
			mod := core.NewQuery(client).Directory().
				WithNewFile("dagger-module.toml", runtimeModuleManifest).
				WithNewFile("entrypoint/main.dang", entrypoint).
				WithNewFile("nonce", nonce)
			require.NoError(t, mod.AsModuleSource().AsModule().Serve(ctx))
			res, err := testutil.QueryWithClient[struct{ Shared struct{ Built string } }](client, t, fmt.Sprintf(`{shared{built(tag: %q)}}`, rand.Text()), nil)
			require.NoError(t, err)
			runtime, _, ok := strings.Cut(res.Shared.Built, "@")
			require.True(t, ok, res.Shared.Built)
			require.NotEqual(t, "no runtime", runtime)
			return runtime
		}
		nonce := rand.Text()

		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		before := built(a, nonce)
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		require.Equal(t, before, built(b, nonce), "the module's runtime is the one built before the restart")

		addr, err := tunnelB.Address(ctx, "tcp-1234")
		require.NoError(t, err)
		other, err := dagger.Connect(ctx, dagger.WithRunnerHost("tcp://"+addr), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
		require.NoError(t, err)
		defer other.Close()
		require.NotEqual(t, before, built(other, rand.Text()), "a changed module has a runtime of its own")
	})

	t.Run("module core metadata returns survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "core-metadata-returns-" + rand.Text()
		opts := snapshotTestOptions(ctx, t)
		type response struct {
			EnvVar struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"envVar"`
			Ports []struct {
				ID          string  `json:"id"`
				Port        int     `json:"port"`
				Description *string `json:"description"`
			} `json:"ports"`
			Schema struct {
				ID string `json:"id"`
			} `json:"schema"`
			Clients []struct {
				ID        string `json:"id"`
				Generator string `json:"generator"`
				Directory string `json:"directory"`
			} `json:"clients"`
		}
		request := func(client *dagger.Client) response {
			t.Helper()
			raw, err := moduleFixture(t, client, "go/persisted-core-returns").
				WithEnvVariable("REQUEST_NUMBER", rand.Text()).
				With(daggerQueryAt(".", "{envVar{id name value} ports{id port description} schema{id} clients{id generator directory}}")).Stdout(ctx)
			require.NoError(t, err)
			var res response
			require.NoError(t, json.Unmarshal([]byte(raw), &res))
			require.Equal(t, "CI", res.EnvVar.Name)
			require.Equal(t, "true", res.EnvVar.Value)
			require.Len(t, res.Ports, 2)
			// Container.exposedPorts iterates a Go map and returns the ports in
			// no defined order; compare them sorted by port number.
			sort.Slice(res.Ports, func(i, j int) bool { return res.Ports[i].Port < res.Ports[j].Port })
			require.Equal(t, 8080, res.Ports[0].Port)
			require.NotNil(t, res.Ports[0].Description)
			require.Equal(t, "web", *res.Ports[0].Description)
			require.Equal(t, 9090, res.Ports[1].Port)
			require.Nil(t, res.Ports[1].Description)
			require.Len(t, res.Clients, 1)
			require.Equal(t, "go", res.Clients[0].Generator)
			require.Equal(t, "./gen", res.Clients[0].Directory)
			return res
		}
		rowIDs := func(res response) map[string]uint64 {
			return map[string]uint64{
				"envVar": snapshotResultID(t, res.EnvVar.ID),
				"port0":  snapshotResultID(t, res.Ports[0].ID),
				"port1":  snapshotResultID(t, res.Ports[1].ID),
				"schema": snapshotResultID(t, res.Schema.ID),
				"client": snapshotResultID(t, res.Clients[0].ID),
			}
		}
		checkByID := func(client *dagger.Client, res response) {
			t.Helper()
			value, err := core.Ref[*core.EnvVariable](core.NewQuery(client), core.ID(res.EnvVar.ID)).Value(ctx)
			require.NoError(t, err)
			require.Equal(t, "true", value)
			description, err := core.Ref[*core.Port](core.NewQuery(client), core.ID(res.Ports[0].ID)).Description(ctx)
			require.NoError(t, err)
			require.Equal(t, "web", description)
			port, err := core.Ref[*core.Port](core.NewQuery(client), core.ID(res.Ports[1].ID)).Port(ctx)
			require.NoError(t, err)
			require.Equal(t, 9090, port)
			contents, err := core.Ref[*core.Schema](core.NewQuery(client), core.ID(res.Schema.ID)).Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, string(contents), `"sourceMap"`)
			generator, err := core.Ref[*core.ModuleConfigClient](core.NewQuery(client), core.ID(res.Clients[0].ID)).Generator(ctx)
			require.NoError(t, err)
			require.Equal(t, "go", generator)
		}

		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		first := request(a)
		ids := rowIDs(first)
		rows := readSnapshotRows(ctx, t, c, upA)
		for name, id := range ids {
			require.Contains(t, rows, id, "%s row is retained on the first engine", name)
			logSnapshotRow(t, "first engine "+name, rows[id])
		}
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		// Middle engine: the saved rows load by ID before the module runs,
		// then the module request preserves each exact row, then the engine
		// saves again from the typed-read state.
		upB, tunnelB, b := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })
		rows = readSnapshotRows(ctx, t, c, upB)
		for name, id := range ids {
			require.Contains(t, rows, id, "%s row survived the restart", name)
			logSnapshotRow(t, "middle engine before read "+name, rows[id])
		}
		checkByID(b, first)
		middle := request(b)
		require.Equal(t, ids, rowIDs(middle), "the middle engine hands back the exact saved rows")
		stopEngine(ctx, t, upB, tunnelB, b)
		upB, tunnelB, b = nil, nil, nil

		upC, tunnelC, last := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upC, tunnelC, last) })
		checkByID(last, first)
		require.Equal(t, ids, rowIDs(request(last)), "the second save preserved every row")
		rows = readSnapshotRows(ctx, t, c, upC)
		for name, id := range ids {
			logSnapshotRow(t, "last engine "+name, rows[id])
		}
	})

	t.Run("container parts preserve mutations and unopened snapshots", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "container-parts-" + rand.Text()
		opts := []func(*core.Container) *core.Container{
			engineWithPersistenceTestGC(ctx, t),
			engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
				cfg.GRPC.DebugAddress = "0.0.0.0:6060"
				return cfg
			}),
			func(ctr *core.Container) *core.Container {
				return ctr.WithEnvVariable("_DAGGER_TEST_CONTAINER_PART_DIAGNOSTICS", "1")
			},
		}
		type partState struct {
			Computed         bool   `json:"computed"`
			Consumed         bool   `json:"consumed"`
			StoredKind       string `json:"storedKind"`
			StoredSnapshotID string `json:"storedSnapshotID"`
			OpenSnapshotID   string `json:"openSnapshotID"`
		}
		type rowState struct {
			ID        uint64                          `json:"shared_result_id"`
			Payload   string                          `json:"payload_state"`
			Persisted bool                            `json:"has_persisted_edge"`
			Links     []struct{ RefKey, Role string } `json:"snapshot_links"`
			Value     *struct {
				Parts  map[string]partState `json:"parts"`
				Counts map[string]uint64    `json:"counts"`
			} `json:"value_state"`
		}
		readRows := func(svc *core.Service) map[uint64]rowState {
			t.Helper()
			raw := readCacheDebugSnapshot(ctx, t, c, svc)
			var snapshot struct {
				Results []rowState `json:"results"`
			}
			require.NoError(t, json.Unmarshal(raw, &snapshot))
			rows := make(map[uint64]rowState, len(snapshot.Results))
			for _, row := range snapshot.Results {
				rows[row.ID] = row
			}
			return rows
		}
		resultID := func(id core.ID) uint64 {
			t.Helper()
			var decoded call.ID
			require.NoError(t, decoded.Decode(string(id)))
			require.True(t, decoded.IsHandle(), "observe the actual retained row")
			return decoded.EngineResultID()
		}
		checkClosed := func(row rowState, part, snapshotID string) {
			t.Helper()
			require.NotNil(t, row.Value)
			value := row.Value.Parts[part]
			require.True(t, value.Computed)
			require.Equal(t, snapshotID, value.StoredSnapshotID)
			require.Empty(t, value.OpenSnapshotID)
			require.Zero(t, row.Value.Counts["storedOpen:"+part])
		}
		logRow := func(checkpoint string, row rowState) {
			t.Helper()
			data, err := json.Marshal(row)
			require.NoError(t, err)
			t.Logf("%s: %s", checkpoint, data)
		}

		upstreamA, tunnelA, clientA := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamA, tunnelA, clientA) })
		parent := core.NewQuery(clientA).Container().From(alpineImage).WithExec([]string{"sh", "-ec", "printf ancestor > /exec-ran"})
		base := core.NewQuery(clientA).Directory().WithNewFile("base.txt", "base")
		payload := core.NewQuery(clientA).Directory()
		for i := range 32 {
			payload = payload.WithNewFile(fmt.Sprintf("file-%02d.txt", i), strings.Repeat(fmt.Sprintf("payload-%02d\n", i), 512))
		}
		mounted := parent.WithMountedDirectory("/work", base)
		typed := mounted.WithDirectory("/work/typed", payload)
		envelope := mounted.WithDirectory("/work/envelope", payload)
		parentID, err := parent.ID(ctx)
		require.NoError(t, err)
		typedID, err := typed.ID(ctx)
		require.NoError(t, err)
		envelopeID, err := envelope.ID(ctx)
		require.NoError(t, err)
		for _, ctr := range []*core.Container{typed, envelope} {
			path := "/work/typed/file-00.txt"
			if ctr == envelope {
				path = "/work/envelope/file-00.txt"
			}
			contents, err := ctr.File(path).Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, strings.Repeat("payload-00\n", 512), contents)
		}
		joint, err := core.NewQuery(clientA).Container().From(alpineImage).WithMountedDirectory("/joint", base).
			WithExec([]string{"sh", "-ec", "printf joint > /joint/output; printf completed"}).Sync(ctx)
		require.NoError(t, err)
		jointID, err := joint.ID(ctx)
		require.NoError(t, err)
		pid, xid, yid, jid := resultID(parentID), resultID(typedID), resultID(envelopeID), resultID(jointID)
		rowsA := readRows(upstreamA)
		mountIDs := map[uint64]string{}
		for _, id := range []uint64{xid, yid} {
			row := rowsA[id]
			require.True(t, row.Persisted)
			require.NotNil(t, row.Value)
			require.EqualValues(t, 1, row.Value.Counts["writerBody"])
			require.EqualValues(t, 1, row.Value.Counts["directoryCommit"])
			require.False(t, row.Value.Parts["fs"].Computed)
			require.False(t, row.Value.Parts["execMeta"].Computed)
			require.True(t, row.Value.Parts["mount:/work"].Computed)
			mountIDs[id] = row.Value.Parts["mount:/work"].OpenSnapshotID
			require.NotEmpty(t, mountIDs[id])
			logRow("before first shutdown", row)
		}
		require.Zero(t, rowsA[pid].Value.Counts["execRun"])
		require.EqualValues(t, 1, rowsA[jid].Value.Counts["execRun"])
		jointParts := rowsA[jid].Value.Parts
		for _, part := range []string{"fs", "execMeta", "mount:/joint"} {
			require.NotEmpty(t, jointParts[part].OpenSnapshotID)
		}
		stopEngine(ctx, t, upstreamA, tunnelA, clientA)
		upstreamA, tunnelA, clientA = nil, nil, nil

		upstreamB, tunnelB, clientB := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamB, tunnelB, clientB) })
		_, err = core.Ref[*core.Container](core.NewQuery(clientB), typedID).User(ctx)
		require.NoError(t, err)
		stdout, err := core.Ref[*core.Container](core.NewQuery(clientB), jointID).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "completed", stdout)
		rowsB := readRows(upstreamB)
		checkClosed(rowsB[xid], "mount:/work", mountIDs[xid])
		require.Equal(t, "imported_lazy_envelope", rowsB[yid].Payload)
		require.Nil(t, rowsB[yid].Value)
		require.Contains(t, rowsB[yid].Links, struct{ RefKey, Role string }{mountIDs[yid], "mount_dir:0"})
		checkClosed(rowsB[jid], "fs", jointParts["fs"].OpenSnapshotID)
		checkClosed(rowsB[jid], "mount:/joint", jointParts["mount:/joint"].OpenSnapshotID)
		require.EqualValues(t, 1, rowsB[jid].Value.Counts["storedOpen:execMeta"])
		require.Zero(t, rowsB[jid].Value.Counts["execRun"])
		for _, id := range []uint64{xid, yid, jid} {
			logRow("middle engine", rowsB[id])
		}
		stopEngine(ctx, t, upstreamB, tunnelB, clientB)
		upstreamB, tunnelB, clientB = nil, nil, nil

		upstreamC, tunnelC, clientC := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamC, tunnelC, clientC) })
		typedC := core.Ref[*core.Container](core.NewQuery(clientC), typedID)
		envelopeC := core.Ref[*core.Container](core.NewQuery(clientC), envelopeID)
		for _, ctr := range []*core.Container{typedC, envelopeC} {
			_, err := ctr.User(ctx)
			require.NoError(t, err)
		}
		rowsC := readRows(upstreamC)
		for _, id := range []uint64{xid, yid} {
			checkClosed(rowsC[id], "mount:/work", mountIDs[id])
		}
		for _, item := range []struct {
			ctr  *core.Container
			path string
		}{{typedC, "/work/typed"}, {envelopeC, "/work/envelope"}} {
			// This selector was never queried on either earlier engine.
			contents, err := item.ctr.File(item.path + "/file-31.txt").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, strings.Repeat("payload-31\n", 512), contents)
		}
		jointC := core.Ref[*core.Container](core.NewQuery(clientC), jointID)
		contents, err := jointC.File("/joint/output").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "joint", contents)
		rowsC = readRows(upstreamC)
		checkClosed(rowsC[jid], "fs", jointParts["fs"].OpenSnapshotID)
		checkClosed(rowsC[jid], "execMeta", jointParts["execMeta"].OpenSnapshotID)
		require.EqualValues(t, 1, rowsC[jid].Value.Counts["storedOpen:mount:/joint"])
		for _, id := range []uint64{xid, yid} {
			row := rowsC[id]
			require.Equal(t, mountIDs[id], row.Value.Parts["mount:/work"].OpenSnapshotID)
			require.EqualValues(t, 1, row.Value.Counts["storedOpen:mount:/work"])
			require.Zero(t, row.Value.Counts["writerBody"])
			require.Zero(t, row.Value.Counts["directoryCommit"])
			require.False(t, row.Value.Parts["fs"].Computed)
			logRow("saved mounted output opened", row)
		}
		// Construct schema children while the completed parent's rootfs is closed.
		// Their fresh selectors must route through that parent and open its output.
		metadataChild := jointC.WithLabel("restored-child", "yes")
		mountChild := jointC.WithMountedDirectory("/extra", core.NewQuery(clientC).Directory().WithNewFile("child", "extra"))
		_, err = metadataChild.ID(ctx)
		require.NoError(t, err)
		_, err = mountChild.ID(ctx)
		require.NoError(t, err)
		checkClosed(readRows(upstreamC)[jid], "fs", jointParts["fs"].OpenSnapshotID)
		for _, child := range []*core.Container{metadataChild, mountChild} {
			contents, err := child.File("/etc/alpine-release").Contents(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, contents)
		}
		require.EqualValues(t, 1, readRows(upstreamC)[jid].Value.Counts["storedOpen:fs"])
		for _, ctr := range []*core.Container{typedC, envelopeC} {
			contents, err := ctr.File("/exec-ran").Contents(ctx)
			require.NoError(t, err)
			require.Equal(t, "ancestor", contents)
		}
		rowsC = readRows(upstreamC)
		require.EqualValues(t, 1, rowsC[pid].Value.Counts["execRun"])
		for _, id := range []uint64{xid, yid} {
			row := rowsC[id]
			require.Equal(t, mountIDs[id], row.Value.Parts["mount:/work"].OpenSnapshotID)
			require.EqualValues(t, 1, row.Value.Counts["storedOpen:mount:/work"])
			require.Zero(t, row.Value.Counts["writerBody"])
			require.Zero(t, row.Value.Counts["directoryCommit"])
			logRow("pending ancestor completed", row)
		}
	})

	t.Run("local cache survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-local-cache-state-" + rand.Text()

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		_, err := core.NewQuery(engineClientA).
			Container().
			From(alpineImage).
			WithExec([]string{"sh", "-ec", "echo persist-local-cache > /tmp/persist.txt"}).
			Sync(ctx)
		require.NoError(t, err)

		entryCountA, err := core.NewQuery(engineClientA).Engine().LocalCache().EntrySet().EntryCount(ctx)
		require.NoError(t, err)
		require.Greater(t, entryCountA, 0)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		entryCount, err := core.NewQuery(engineClientB).Engine().LocalCache().EntrySet().EntryCount(ctx)
		require.NoError(t, err)
		require.Greater(t, entryCount, 0)
	})

	t.Run("lazy imported snapshot links count toward local cache usage and max-used prune", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-lazy-import-cache-usage-state-" + rand.Text()

		runWorkload := func(ctx context.Context, t *testctx.T, client *dagger.Client) string {
			t.Helper()
			out, err := core.NewQuery(client).
				Container().
				From(alpineImage).
				WithExec([]string{
					"sh",
					"-ec",
					`token="$(dd if=/dev/urandom bs=32 count=1 status=none | base64)"
dd if=/dev/urandom of=/bigfile bs=1M count=64 status=none
printf "%s" "$token"`,
				}).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}

		localCacheDiskBytes := func(ctx context.Context, t *testctx.T, client *dagger.Client) int {
			t.Helper()
			used, err := core.NewQuery(client).Engine().LocalCache().EntrySet().DiskSpaceBytes(ctx)
			require.NoError(t, err)
			return used
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA := runWorkload(ctx, t, engineClientA)
		usedA := localCacheDiskBytes(ctx, t, engineClientA)
		require.Greater(t, usedA, 32*1024*1024)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		usedB := localCacheDiskBytes(ctx, t, engineClientB)
		require.Greater(t, usedB, 32*1024*1024)

		stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB)
		upstreamSvcB = nil
		engineSvcB = nil
		engineClientB = nil

		upstreamSvcC, engineSvcC, engineClientC := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcC, engineSvcC, engineClientC) })

		err := core.NewQuery(engineClientC).Engine().LocalCache().Prune(ctx, core.EngineCachePruneOpts{
			UseDefaultPolicy: false,
			MaxUsedSpace:     "1",
			ReservedSpace:    "0",
			MinFreeSpace:     "0",
			TargetSpace:      "1",
		})
		require.NoError(t, err)

		outC := runWorkload(ctx, t, engineClientC)
		require.NotEqual(t, outA, outC, "max-used prune should evict lazy imported snapshot-backed results before they are cache-hit")
	})

	t.Run("unclean shutdown discards local cache state and recovers", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-unclean-reset-state-" + rand.Text()
		const sentinelPath = "/state/worker/reset-sentinel"
		randomScript := `
set -eu
mkdir -p /work
head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/random.txt
`

		runRandom := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) string {
			t.Helper()

			randomContents, err := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithExec([]string{"sh", "-ec", randomScript}).
				Directory("/work").
				File("random.txt").
				Contents(ctx)
			require.NoError(t, err)
			random := strings.TrimSpace(randomContents)
			require.NotEmpty(t, random)
			return random
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		randomA := runRandom(ctx, t, engineClientA)

		_, err := upstreamSvcA.Stop(ctx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err)
		upstreamSvcA = nil
		err = engineSvcA.Stop(ctx)
		require.NoError(t, err)
		engineSvcA = nil
		// The engine is gone, so this close cannot succeed. It still has to
		// run: the client's session process has its stderr bound to this
		// test, and leaving it alive lets it log after the test completes.
		_ = engineClientA.Close()
		engineClientA = nil

		_, err = core.NewQuery(c).
			Container().
			From(alpineImage).
			WithMountedCache("/state", core.NewQuery(c).CacheVolume(stateKey)).
			WithExec([]string{"sh", "-ec", "test -d /state/worker && touch " + sentinelPath}).
			Sync(ctx)
		require.NoError(t, err)

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		randomB := runRandom(ctx, t, engineClientB)
		require.NotEqual(t, randomA, randomB, "cache state from before the unclean shutdown should be discarded")

		// The reset recreates the snapshotter on an empty worker dir; it must
		// still be overlayfs, whose snapshots each keep their files in fs/,
		// rather than the native snapshotter, which copies every layer whole.
		snapshotLayout, err := core.NewQuery(c).
			Container().
			From(alpineImage).
			WithMountedCache("/state", core.NewQuery(c).CacheVolume(stateKey)).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-ec", "ls -d /state/worker/snapshots/snapshots/* | wc -l; ls -d /state/worker/snapshots/snapshots/*/fs | wc -l"}).
			Stdout(ctx)
		require.NoError(t, err)
		snapshotCounts := strings.Fields(snapshotLayout)
		require.Len(t, snapshotCounts, 2)
		require.NotEqual(t, "0", snapshotCounts[0], "the reset engine should have made snapshots")
		require.Equal(t, snapshotCounts[0], snapshotCounts[1], "every snapshot after a reset should be an overlayfs snapshot")

		// The reset renames the invalid worker state aside to a sibling
		// worker-trash-* directory and removes it in the background; poll the
		// state volume until the trash is swept, so discarded state cannot
		// leak across resets.
		require.Eventually(t, func() bool {
			out, err := core.NewQuery(c).
				Container().
				From(alpineImage).
				WithMountedCache("/state", core.NewQuery(c).CacheVolume(stateKey)).
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				WithExec([]string{"sh", "-ec", "ls -d /state/worker-trash-* 2>/dev/null | wc -l"}).
				Stdout(ctx)
			if err != nil {
				return false
			}
			return strings.TrimSpace(out) == "0"
		}, 120*time.Second, 3*time.Second, "discarded worker state should be swept in the background")

		stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB)
		upstreamSvcB = nil
		engineSvcB = nil
		engineClientB = nil

		_, err = core.NewQuery(c).
			Container().
			From(alpineImage).
			WithMountedCache("/state", core.NewQuery(c).CacheVolume(stateKey)).
			WithExec([]string{"sh", "-ec", "test ! -e " + sentinelPath}).
			Sync(ctx)
		require.NoError(t, err)

		upstreamSvcC, engineSvcC, engineClientC := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcC, engineSvcC, engineClientC) })

		randomC := runRandom(ctx, t, engineClientC)
		require.Equal(t, randomB, randomC, "cache state produced after reset should survive a later clean restart")
	})

	t.Run("native snapshotter keeps its cache across a restart and resets after an unclean shutdown", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-native-snapshotter-" + rand.Text()
		nativeOpts := func() []func(*core.Container) *core.Container {
			return []func(*core.Container) *core.Container{
				engineWithPersistenceTestGC(ctx, t),
				engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
					cfg.Workers.OCI.Snapshotter = "native"
					return cfg
				}),
			}
		}
		runRandom := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) string {
			t.Helper()
			out, err := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithExec([]string{"sh", "-ec", "head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1"}).
				Stdout(ctx)
			require.NoError(t, err)
			random := strings.TrimSpace(out)
			require.NotEmpty(t, random)
			return random
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, nativeOpts()...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		randomA := runRandom(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA, engineSvcA, engineClientA = nil, nil, nil

		// overlayfs keeps a work directory beside each snapshot; native
		// doesn't, so the engine really ran on the native snapshotter.
		_, err := core.NewQuery(c).
			Container().
			From(alpineImage).
			WithMountedCache("/state", core.NewQuery(c).CacheVolume(stateKey)).
			WithExec([]string{"sh", "-ec", "test -n \"$(ls /state/worker/snapshots/snapshots)\" && test -z \"$(ls -d /state/worker/snapshots/snapshots/*/work 2>/dev/null)\""}).
			Sync(ctx)
		require.NoError(t, err)

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, nativeOpts()...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		require.Equal(t, randomA, runRandom(ctx, t, engineClientB), "the cache should survive a clean restart")

		_, err = upstreamSvcB.Stop(ctx, core.ServiceStopOpts{Kill: true})
		require.NoError(t, err)
		upstreamSvcB = nil
		err = engineSvcB.Stop(ctx)
		require.NoError(t, err)
		engineSvcB = nil
		// The engine is gone, so this close can't succeed, but it stops the
		// client's session process from logging after the test.
		_ = engineClientB.Close()
		engineClientB = nil

		upstreamSvcC, engineSvcC, engineClientC := startEngine(c, ctx, t, stateKey, nativeOpts()...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcC, engineSvcC, engineClientC) })
		require.NotEqual(t, randomA, runRandom(ctx, t, engineClientC), "the cache from before the unclean shutdown should be discarded")
	})

	t.Run("a start that fails without a reset leaves the cache for the next start", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-failed-start-" + rand.Text()
		runRandom := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) string {
			t.Helper()
			out, err := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithExec([]string{"sh", "-ec", "head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1"}).
				Stdout(ctx)
			require.NoError(t, err)
			random := strings.TrimSpace(out)
			require.NotEmpty(t, random)
			return random
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		randomA := runRandom(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA, engineSvcA, engineClientA = nil, nil, nil

		// An unknown snapshotter fails the start after the engine has opened
		// its metadata stores, for a reason a reset can't fix.
		badEngine := devEngineContainerWithStateKey(c, stateKey,
			engineWithPersistenceTestGC(ctx, t),
			engineWithBkConfig(ctx, t, func(_ context.Context, _ *testctx.T, cfg bkconfig.Config) bkconfig.Config {
				cfg.Workers.OCI.Snapshotter = "fuse-overlayfs"
				return cfg
			}),
		)
		_, err := devEngineContainerAsService(badEngine).Start(ctx)
		require.Error(t, err, "an engine with an unknown snapshotter should fail to start")

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		require.Equal(t, randomA, runRandom(ctx, t, engineClientB), "the failed start should leave the cache for the next start")
	})

	t.Run("container withNewFile hit survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-container-with-new-file-state-" + rand.Text()
		const newFilePath = "/tmp/persisted-new-file.txt"
		const newFileContents = "persisted withNewFile\n"

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		ctrID, err := core.NewQuery(engineClientA).
			Container().
			From(alpineImage).
			WithNewFile(newFilePath, newFileContents).
			ID(ctx)
		require.NoError(t, err)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		contents, err := core.Ref[*core.Container](core.NewQuery(engineClientB), ctrID).
			File(newFilePath).
			Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, newFileContents, contents)
	})

	t.Run("container selector lazy dependencies survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-container-selector-lazy-state-" + rand.Text()
		const fileContents = "selector lazy persisted\n"

		buildRetainedGraph := func(engineClient *dagger.Client) *core.Directory {
			source := core.NewQuery(engineClient).
				Directory().
				WithNewFile("file.txt", fileContents)
			ctr := core.NewQuery(engineClient).
				Container().
				WithDirectory("/work", source)

			return core.NewQuery(engineClient).
				Directory().
				WithDirectory("rootfs", ctr.Rootfs()).
				WithDirectory("selected-dir", ctr.Directory("/work")).
				WithFile("selected-file.txt", ctr.File("/work/file.txt"))
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		dirID, err := buildRetainedGraph(engineClientA).ID(ctx)
		require.NoError(t, err)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		loaded := core.Ref[*core.Directory](core.NewQuery(engineClientB), dirID)

		selectedFile, err := loaded.File("selected-file.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, fileContents, selectedFile)

		selectedDirFile, err := loaded.File("selected-dir/file.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, fileContents, selectedDirFile)

		rootfsFile, err := loaded.File("rootfs/work/file.txt").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, fileContents, rootfsFile)
	})

	t.Run("directory search result list survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-directory-search-result-state-" + rand.Text()
		const pattern = `^\s*//\s*workspace:include\s+\S+\s*$`

		runSearch := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) []string {
			t.Helper()

			results, err := core.NewQuery(engineClient).
				Directory().
				WithNewFile("one.go", "package main\n// workspace:include ./one\n").
				WithNewFile("two.go", "package main\n// workspace:include ./two\n").
				Search(ctx, pattern, core.DirectorySearchOpts{
					Paths: []string{"one.go", "two.go"},
				})
			require.NoError(t, err)
			require.Len(t, results, 2)

			matches := make([]string, 0, len(results))
			for _, result := range results {
				filePath, err := result.FilePath(ctx)
				require.NoError(t, err)

				matchedLines, err := result.MatchedLines(ctx)
				require.NoError(t, err)

				submatches, err := result.Submatches(ctx)
				require.NoError(t, err)
				require.NotEmpty(t, submatches)
				submatchText, err := submatches[0].Text(ctx)
				require.NoError(t, err)
				require.Contains(t, submatchText, "workspace:include")

				matches = append(matches, filePath+":"+strings.TrimSpace(matchedLines))
			}
			require.ElementsMatch(t, []string{
				"one.go:// workspace:include ./one",
				"two.go:// workspace:include ./two",
			}, matches)

			return matches
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		matchesA := runSearch(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		matchesB := runSearch(ctx, t, engineClientB)
		require.ElementsMatch(t, matchesA, matchesB)
	})

	t.Run("changeset diff stat list survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-changeset-diff-stat-state-" + rand.Text()

		runDiffStats := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) []string {
			t.Helper()

			before := core.NewQuery(engineClient).
				Directory().
				WithNewFile("same.txt", "same\n").
				WithNewFile("changed.txt", "old\n").
				WithNewFile("removed.txt", "gone\n")
			after := core.NewQuery(engineClient).
				Directory().
				WithNewFile("same.txt", "same\n").
				WithNewFile("changed.txt", "new\n").
				WithNewFile("added.txt", "new\n")

			stats, err := after.Changes(before).DiffStats(ctx)
			require.NoError(t, err)
			require.Len(t, stats, 3)

			got := make([]string, 0, len(stats))
			for _, stat := range stats {
				path, err := stat.Path(ctx)
				require.NoError(t, err)
				kind, err := stat.Kind(ctx)
				require.NoError(t, err)
				added, err := stat.AddedLines(ctx)
				require.NoError(t, err)
				removed, err := stat.RemovedLines(ctx)
				require.NoError(t, err)
				got = append(got, fmt.Sprintf("%s:%s:%d:%d", path, kind, added, removed))
			}
			require.ElementsMatch(t, []string{
				"added.txt:ADDED:1:0",
				"changed.txt:MODIFIED:1:1",
				"removed.txt:REMOVED:0:1",
			}, got)

			return got
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		statsA := runDiffStats(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		statsB := runDiffStats(ctx, t, engineClientB)
		require.ElementsMatch(t, statsA, statsB)
	})

	t.Run("service-bound graph does not break disk persistence", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-service-binding-state-" + rand.Text()
		serviceScript := "#!/bin/sh\nexec httpd -f -p 8080 -h /work\n"
		serviceSetupScript := `
set -eu
mkdir -p /work
head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/service-random.txt
`
		serviceRunScript := `
set -eu
mkdir -p /work
wget -q -O /work/service.txt http://sidecar:8080/service-random.txt
head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/client-random.txt
`

		type serviceBoundOutput struct {
			serviceRandom string
			clientRandom  string
		}

		runServiceBound := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client, clientBust string) serviceBoundOutput {
			t.Helper()

			service := core.NewQuery(engineClient).
				Container().
				From(busyboxImage).
				WithExec([]string{"sh", "-ec", serviceSetupScript}).
				WithNewFile("/bin/app", serviceScript, core.ContainerWithNewFileOpts{Permissions: 0o755}).
				WithExposedPort(8080).
				WithDefaultArgs([]string{"/bin/app"}).
				AsService()

			clientCtr := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithServiceBinding("sidecar", service)
			if clientBust != "" {
				clientCtr = clientCtr.WithEnvVariable("CLIENT_BUST", clientBust)
			}
			workDir := clientCtr.
				WithExec([]string{"sh", "-ec", serviceRunScript}).
				Directory("/work")

			serviceContents, err := workDir.File("service.txt").Contents(ctx)
			require.NoError(t, err)
			serviceRandom := strings.TrimSpace(serviceContents)
			require.NotEmpty(t, serviceRandom)

			clientContents, err := workDir.File("client-random.txt").Contents(ctx)
			require.NoError(t, err)
			clientRandom := strings.TrimSpace(clientContents)
			require.NotEmpty(t, clientRandom)

			return serviceBoundOutput{
				serviceRandom: serviceRandom,
				clientRandom:  clientRandom,
			}
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA := runServiceBound(ctx, t, engineClientA, "")
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		outB := runServiceBound(ctx, t, engineClientB, "")
		require.Equal(t, outA.serviceRandom, outB.serviceRandom, "service container output should survive engine restart")
		require.Equal(t, outA.clientRandom, outB.clientRandom, "service-bound client output should survive engine restart")

		outC := runServiceBound(ctx, t, engineClientB, rand.Text())
		require.Equal(t, outA.serviceRandom, outC.serviceRandom, "service container output should still be cached when only the client container is invalidated")
		require.NotEqual(t, outA.clientRandom, outC.clientRandom, "client container output should be recomputed after invalidation")
	})

	t.Run("generator group graph does not break disk persistence", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-generator-group-state-" + rand.Text()
		// Copy the fixture out of the repo tree before pointing the client
		// workdir at it. The repo root now carries its own dagger.toml
		// workspace, so an in-repo workdir makes workspace detection walk up
		// and load the dev workspace's generators instead of this fixture,
		// leaving "generate-files" unresolved. An isolated dir has no ancestor
		// dagger.toml, so detection falls back to the fixture's own dagger.json
		// compat workspace.
		generatorWorkdir := t.TempDir()
		copyTestdataFixture(ctx, t, generatorWorkdir, "generators", "hello-with-generators")
		clientOpts := []dagger.ClientOpt{
			dagger.WithWorkdir(generatorWorkdir),
			dagger.WithLoadWorkspaceModules(),
		}
		randomScript := `
set -eu
mkdir -p /work
head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/random.txt
`

		runRandom := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) string {
			t.Helper()

			randomContents, err := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithExec([]string{"sh", "-ec", randomScript}).
				Directory("/work").
				File("random.txt").
				Contents(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(randomContents)
		}

		runGeneratorArtifact := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) {
			t.Helper()

			artifact := core.NewQuery(engineClient).CurrentWorkspace().Artifacts(core.WorkspaceArtifactsOpts{Include: []string{"generate-files"}}).FilterTypes([]string{"Generator"}).One()
			changes := artifactValue[*core.Changeset](ctx, t, engineClient, artifact)
			empty, err := changes.IsEmpty(ctx)
			require.NoError(t, err)
			require.False(t, empty)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		randomA := runRandom(ctx, t, engineClientA)
		runGeneratorArtifact(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngineWithClientOpts(c, ctx, t, stateKey, clientOpts, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		randomB := runRandom(ctx, t, engineClientB)
		require.Equal(t, randomA, randomB, "unrelated withExec output should survive engine restart after a generator group graph")
	})

	t.Run("private field handle survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-private-field-handle-state-" + rand.Text()
		seed := rand.Text()

		callHolderUse := func(client *dagger.Client, salt string) (string, error) {
			return moduleFixture(t, client, "go/cross-session-private-field").
				With(withModuleFixture(t, client, "cred", "go/cross-session-private-field-cred")).
				WithEnvVariable("CACHE_BUST", rand.Text()).
				With(daggerCall("holder", "--seed", seed, "use", "--salt", salt)).
				Stdout(ctx)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA, err := callHolderUse(engineClientA, "salt-a-"+rand.Text())
		require.NoError(t, err)
		_, tokenA, ok := strings.Cut(strings.TrimSpace(outA), ":")
		require.True(t, ok, "unexpected output %q", outA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		outB, err := callHolderUse(engineClientB, "salt-b-"+rand.Text())
		require.NoError(t, err)
		_, tokenB, ok := strings.Cut(strings.TrimSpace(outB), ":")
		require.True(t, ok, "unexpected output %q", outB)
		require.Equal(t, tokenA, tokenB, "private-field credential result should survive engine restart with the cached holder state")
	})

	t.Run("module object with inline object fields survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-inline-object-field-state-" + rand.Text()
		seed := rand.Text()

		callOuterTokens := func(client *dagger.Client) string {
			out, err := moduleFixture(t, client, "go/persist-inline-object-field").
				WithEnvVariable("CACHE_BUST", rand.Text()).
				With(daggerCall("outer", "--seed", seed, "tokens")).
				Stdout(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		tokensA := callOuterTokens(engineClientA)
		require.Len(t, strings.Split(tokensA, ","), 3)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		tokensB := callOuterTokens(engineClientB)
		require.Equal(t, tokensA, tokensB, "a cached object whose inline object fields hold directories should survive engine restart")
	})

	// A check run from a Git workspace keeps its planning, which holds the
	// module; after a restart the check runs on that module, decoded from the
	// persistent cache. Its runtime must still see the core API of the engine
	// version it declares, not the client's: File.asJSON is asJson from
	// engine.IdentifierCasingVersion on, so a Dang module declaring an
	// earlier version only type-checks against its own view.
	t.Run("module reloaded after restart keeps its core API view", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-module-view-state-" + rand.Text()
		repo := core.NewQuery(c).Directory().
			WithNewFile("nonce.txt", rand.Text()).
			WithNewFile("dagger.toml", `[modules.viewprobe]
source = ".dagger/modules/viewprobe"
main = true
`).
			WithNewFile(".dagger/modules/viewprobe/dagger.json", `{"name":"viewprobe","engineVersion":"v1.0.0-beta.22","sdk":{"source":"dang"}}`).
			// Never cached, so the check runs again after the restart, from
			// the planning the first engine saved.
			WithNewFile(".dagger/modules/viewprobe/main.dang", `type Viewprobe {
  @cache(policy: FunctionCachePolicy.Never)
  pub verify: Void @check {
    directory.withNewFile("value.json", "{\"value\": \"ok\"}").file("value.json").asJSON.field(path: ["value"]).asString
    null
  }
}
`)
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, repo)

		cliCtr := func(engineClient *dagger.Client) *core.Container {
			return core.NewQuery(engineClient).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, engineClient)).
				WithWorkdir("/empty")
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		workspaceIdentityExec(ctx, t, cliCtr(engineClientA), true, "check", "-W", remoteRef)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		workspaceIdentityExec(ctx, t, cliCtr(engineClientB), true, "check", "-W", remoteRef)
	})

	// checkAcrossRestart runs dagger check on a git workspace of content,
	// restarts the engine with its state kept, and checks again. It returns
	// the second check's output and error. From a git workspace at one
	// commit, the second engine plans the checks from what the first saved,
	// the workspace's modules among them, and a check cached per session runs
	// again with them.
	checkAcrossRestart := func(ctx context.Context, t *testctx.T, content func(*dagger.Client) *core.Directory) (string, error) {
		t.Helper()
		c := connect(ctx, t)
		stateKey := "persist-module-view-state-" + rand.Text()
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, content(c).WithNewFile("nonce.txt", rand.Text()))
		check := func(engineClient *dagger.Client) (string, error) {
			return core.NewQuery(engineClient).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, engineClient)).
				WithWorkdir("/empty").
				WithEnvVariable("CACHE_BUST", rand.Text()).
				WithExec([]string{"dagger", "--progress=report", "check", "-W", remoteRef}, core.ContainerWithExecOpts{
					UseEntrypoint:            true,
					DaggerInDaggerNewSession: true,
				}).
				CombinedOutput(ctx)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		out, err := check(engineClientA)
		require.NoError(t, err, out)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		return check(engineClientB)
	}

	t.Run("a module from a git workspace keeps the core view it declares after restart", func(ctx context.Context, t *testctx.T) {
		// The module declares v1.0.0-beta.25, whose view spells the cache
		// policy PerSession. The CLI that checks it runs this engine's
		// version, past engine.IdentifierCasingVersion, whose view spells it
		// PER_SESSION. The entrypoint is type checked against the module's
		// view each time a function runs, and Verify, a check cached per
		// session, runs again in every session.
		const source = `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Tiny")
        .withConstructor(function("", typeDef.withObject("Tiny")))
        .withFunction(
          function("Verify", typeDef.withKind(TypeDefKind.VOID_KIND).withOptional(true))
            .withCachePolicy(FunctionCachePolicy.PerSession)
            .withCheck
        ),
    ]
  }

  pub call(
    workspace: Workspace!,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else {
      ("null" :: JSON!)
    }
  }
}
`
		out, err := checkAcrossRestart(ctx, t, func(c *dagger.Client) *core.Directory {
			return core.NewQuery(c).Directory().
				WithNewFile("dagger.toml", "[modules.tiny]\nsource = \"tiny\"\n").
				WithNewFile("tiny/dagger-module.toml", "name = \"tiny\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n").
				WithNewFile("tiny/entrypoint/dang.toml", "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.25\"\n").
				WithNewFile("tiny/entrypoint/main.dang", source)
		})
		require.NoError(t, err, "the module must be served the view it declares after the restart: %s", out)
	})

	t.Run("a module whose client declares no version is answered at its own view after restart", func(ctx context.Context, t *testctx.T) {
		// A Go module's process declares no client version, so the engine
		// serves it the module's own core view: the view of the version it
		// declares, v1.0.0-beta.25. Nothing in the API it uses differs
		// between that view and the CLI's, so a wrong one would go unnoticed;
		// the check reads the view its calls are answered at, the one every
		// view-gated field reads.
		const source = `package main

import (
	"context"
	"fmt"

	"github.com/Khan/genqlient/graphql"
)

type Viewed struct{}

// Served checks that this module is answered at the view it declares.
// +check
// +cache="session"
func (m *Viewed) Served(ctx context.Context) error {
	resp := &graphql.Response{}
	if err := dag.GraphQLClient().MakeRequest(ctx, &graphql.Request{Query: "{__schemaVersion}"}, resp); err != nil {
		return err
	}
	if view := resp.Data.(map[string]any)["__schemaVersion"]; view != "v1.0.0-beta.25" {
		return fmt.Errorf("answered at view %v, not v1.0.0-beta.25", view)
	}
	return nil
}
`
		out, err := checkAcrossRestart(ctx, t, func(c *dagger.Client) *core.Directory {
			return core.NewQuery(c).Directory().
				WithNewFile("dagger.toml", "[modules.viewed]\nsource = \"viewed\"\n").
				WithNewFile("viewed/dagger.json", `{"name": "viewed", "engineVersion": "v1.0.0-beta.25", "sdk": {"source": "go"}}`).
				WithNewFile("viewed/main.go", source)
		})
		require.NoError(t, err, "the module must be answered at the view it declares after the restart: %s", out)
	})

	t.Run("a module that calls itself can still call itself after restart", func(ctx context.Context, t *testctx.T) {
		// A Dang module's API includes the module itself, so its code can
		// call its own constructor, as Verify calls selfcall.greeting. Dang
		// type checks the whole module each time a function runs, and
		// Verify, a check never cached, runs again in every session, from
		// the Module the first engine saved.
		const source = `type Selfcall {
  pub greeting: String! { "hello" }

  @cache(policy: FunctionCachePolicy.NEVER)
  pub verify: Void @check {
    let got = selfcall.greeting
    if (got != "hello") { raise "a self call returned " + got }
    null
  }
}
`
		out, err := checkAcrossRestart(ctx, t, func(c *dagger.Client) *core.Directory {
			return core.NewQuery(c).Directory().
				WithNewFile("dagger.toml", "[modules.selfcall]\nsource = \"selfcall\"\n").
				WithNewFile("selfcall/dagger-module.toml", "name = \"selfcall\"\nengineVersion = \"v1.0.0-beta.26\"\n\n[runtime]\nsource = \"dang\"\n").
				WithNewFile("selfcall/main.dang", source)
		})
		require.NoError(t, err, "the module must still find its own constructor after the restart: %s", out)
	})

	t.Run("function cache control survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-function-cache-state-" + rand.Text()

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		modA := moduleFixture(t, engineClientA, "go/cache-random")
		outA, err := modA.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			With(daggerCallAt(".", "test-always-cache")).
			Stdout(ctx)
		require.NoError(t, err)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		modB := moduleFixture(t, engineClientB, "go/cache-random")
		outB, err := modB.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			With(daggerCallAt(".", "test-always-cache")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, outA, outB, "always-cached function result should survive engine restart")
	})

	t.Run("typescript function cache control survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-typescript-function-cache-state-" + rand.Text()

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		modA := moduleFixture(t, engineClientA, "typescript/runtime-cache-control")
		outA, err := modA.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			With(daggerCallAt(".", "test-always-cache")).
			Stdout(ctx)
		require.NoError(t, err)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		modB := moduleFixture(t, engineClientB, "typescript/runtime-cache-control")
		outB, err := modB.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			With(daggerCallAt(".", "test-always-cache")).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, outA, outB, "always-cached TypeScript function result should survive engine restart")
	})

	t.Run("contextual function cache survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-contextual-function-cache-state-" + rand.Text()

		getMod := func(client *dagger.Client) *core.Container {
			return moduleFixture(t, client, "go/contextual-cache").
				WithEnvVariable("GIT_AUTHOR_DATE", "2000-01-01T00:00:00Z").
				WithEnvVariable("GIT_COMMITTER_DATE", "2000-01-01T00:00:00Z").
				WithExec([]string{"git", "add", "."}).
				WithExec([]string{"git", "commit", "-m", "make HEAD exist"})
		}

		runCalls := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client) map[string]string {
			t.Helper()

			mod := getMod(engineClient)
			outputs := map[string]string{}
			for _, fn := range []string{
				"context-dir",
				"context-file",
				"context-git-repository",
				"context-git-ref",
			} {
				out, err := mod.With(daggerCallAt(".", fn)).Stdout(ctx)
				require.NoError(t, err)
				outputs[fn] = out
			}
			return outputs
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA := runCalls(ctx, t, engineClientA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		outB := runCalls(ctx, t, engineClientB)
		require.Equal(t, outA, outB, "contextual function results should survive engine restart")
	})

	// The restarted engine has none of the first engine's clients, so the
	// object reused from before the restart holds a workspace whose client is
	// gone; reading the effective config through it still needs one.
	t.Run("git workspace identity survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-workspace-identity-state-" + rand.Text()
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, workspaceIdentityRepo(t, c).WithNewFile("nonce.txt", rand.Text()))

		cliCtr := func(engineClient *dagger.Client) *core.Container {
			return core.NewQuery(engineClient).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, engineClient)).
				WithWorkdir("/empty")
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		checkA := workspaceIdentityCall(ctx, t, cliCtr(engineClientA), "-W", remoteRef, "check")
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		ctrB := cliCtr(engineClientB)
		require.Equal(t, checkA, workspaceIdentityCall(ctx, t, ctrB, "-W", remoteRef, "check"),
			"a check given the same Git workspace must not run again after a restart")
		out := workspaceIdentityCall(ctx, t, ctrB, "-W", remoteRef, "config", "--nonce", rand.Text())
		require.Contains(t, out, "included-ignore")
	})

	// A check run from a Git workspace keeps its planning past the session,
	// so the engine saves those results at shutdown too. A result it can't
	// store, or can't load back, costs the whole saved cache: a function's
	// result from the same engine would then not survive the restart.
	t.Run("a check run from a git workspace is saved at shutdown", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-git-check-planning-state-" + rand.Text()
		remoteRef := workspaceSelectionRemoteRef(ctx, t, c, workspaceIdentityRepo(t, c).WithNewFile("nonce.txt", rand.Text()))

		cliCtr := func(engineClient *dagger.Client) *core.Container {
			return core.NewQuery(engineClient).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, engineClient)).
				WithWorkdir("/empty")
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		ctrA := cliCtr(engineClientA)
		workspaceIdentityExec(ctx, t, ctrA, true, "check", "-W", remoteRef, "recorded")
		value := workspaceIdentityCall(ctx, t, ctrA, "-W", remoteRef, "check")
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		ctrB := cliCtr(engineClientB)
		require.Equal(t, value, workspaceIdentityCall(ctx, t, ctrB, "-W", remoteRef, "check"),
			"the first engine's results must survive the restart")
		workspaceIdentityExec(ctx, t, ctrB, true, "check", "-W", remoteRef, "recorded")
		require.Equal(t, "1", workspaceIdentityCall(ctx, t, ctrB, "-W", remoteRef, "runs"),
			"the check must be reused after the restart")
	})

	t.Run("passing check result survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-check-result-state-" + rand.Text()
		nonce := rand.Text()
		checkModule := func(engineClient *dagger.Client) *core.Container {
			return core.NewQuery(engineClient).Container().From(alpineImage).
				WithMountedFile(testCLIBinPath, daggerCliFile(t, engineClient)).
				WithDirectory("/work", core.NewQuery(engineClient).Host().Directory(testDataPath(t, "checks", "check-caching"))).
				WithWorkdir("/work").
				WithNewFile("nonce.go", "package main\n\nconst nonce = \""+nonce+"\"\n")
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		checkCachingRun(ctx, t, checkModule(engineClientA), core.ReturnTypeSuccess, "check", "pass")
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		modB := checkModule(engineClientB)
		checkCachingRun(ctx, t, modB, core.ReturnTypeSuccess, "check", "pass")
		require.Equal(t, "1", checkCachingRuns(ctx, t, modB, "--name", "pass"),
			"a passing check whose inputs are unchanged must not run again after a restart")
	})

	t.Run("container withExec output on host mount survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-container-host-mount-state-" + rand.Text()

		hostDirA := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(hostDirA, "input.txt"), []byte("same-content\n"), 0o600))
		hostDirB := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(hostDirB, "input.txt"), []byte("same-content\n"), 0o600))

		runChain := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client, hostPath string) string {
			t.Helper()
			workDir := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithMountedDirectory("/src", core.NewQuery(engineClient).Host().Directory(hostPath)).
				WithExec([]string{"sh", "-ec", "mkdir -p /work && cp /src/input.txt /work/input.txt && head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/random.txt"}).
				Directory("/work")

			entries, err := workDir.Entries(ctx)
			require.NoError(t, err)
			require.Contains(t, entries, "input.txt")
			require.Contains(t, entries, "random.txt")

			randomContents, err := workDir.File("random.txt").Contents(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(randomContents)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		randomA := runChain(ctx, t, engineClientA, hostDirA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		randomB := runChain(ctx, t, engineClientB, hostDirB)
		require.Equal(t, randomA, randomB, "withExec output should survive engine restart for equivalent host-mounted input")
	})

	t.Run("container withExec output on host mounted file survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-container-host-file-state-" + rand.Text()

		hostDirA := t.TempDir()
		hostFileA := filepath.Join(hostDirA, "input.txt")
		require.NoError(t, os.WriteFile(hostFileA, []byte("same-content\n"), 0o600))
		hostDirB := t.TempDir()
		hostFileB := filepath.Join(hostDirB, "input.txt")
		require.NoError(t, os.WriteFile(hostFileB, []byte("same-content\n"), 0o600))

		runChain := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client, hostPath string) string {
			t.Helper()
			workDir := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithMountedFile("/src/input.txt", core.NewQuery(engineClient).Host().File(hostPath)).
				WithExec([]string{"sh", "-ec", "mkdir -p /work && cp /src/input.txt /work/input.txt && head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/random.txt"}).
				Directory("/work")

			entries, err := workDir.Entries(ctx)
			require.NoError(t, err)
			require.Contains(t, entries, "input.txt")
			require.Contains(t, entries, "random.txt")

			randomContents, err := workDir.File("random.txt").Contents(ctx)
			require.NoError(t, err)
			return strings.TrimSpace(randomContents)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		randomA := runChain(ctx, t, engineClientA, hostFileA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		randomB := runChain(ctx, t, engineClientB, hostFileB)
		require.Equal(t, randomA, randomB, "withExec output should survive engine restart for equivalent host-mounted file input")
	})

	t.Run("container child exec during concurrent mounted directory parent eval", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-mounted-dir-parent-eval-race-state-" + rand.Text()

		hostDir := t.TempDir()
		gitDir := filepath.Join(hostDir, ".git")
		require.NoError(t, os.MkdirAll(gitDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))

		upstreamSvc, engineSvc, engineClient := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvc, engineSvc, engineClient) })

		base := core.NewQuery(engineClient).Container().From(alpineImage)
		for i := range 24 {
			src := core.NewQuery(engineClient).Directory().WithNewFile("file.txt", fmt.Sprintf("slow-clone-%d\n", i))
			base = base.WithMountedDirectory(fmt.Sprintf("/slow/%02d", i), src)
		}
		var err error
		base, err = base.Sync(ctx)
		require.NoError(t, err)

		secret := core.NewQuery(engineClient).SetSecret("mounted-dir-parent-eval-race-"+rand.Text(), "secret")
		source := core.NewQuery(engineClient).Host().Directory(gitDir)

		for attempt := range 50 {
			parent := base.
				WithMountedCache("/root/.cache/uv", core.NewQuery(engineClient).CacheVolume("persist-race-uv-"+rand.Text())).
				WithMountedCache("/var/cache/foobar/plugins", core.NewQuery(engineClient).CacheVolume("persist-race-foobar-"+rand.Text())).
				WithWorkdir("/work").
				WithMountedDirectory(".git", source).
				WithSecretVariable("FOOBAR_TOKEN", secret)

			parentID, err := parent.ID(ctx)
			require.NoError(t, err)

			start := make(chan struct{})
			var eg errgroup.Group
			eg.Go(func() error {
				<-start
				_, err := core.Ref[*core.Container](core.NewQuery(engineClient), parentID).Sync(ctx)
				return err
			})
			for worker := range 8 {
				worker := worker
				eg.Go(func() error {
					<-start
					if worker > 0 {
						time.Sleep(time.Duration(worker) * time.Millisecond)
					}
					out, err := core.Ref[*core.Container](core.NewQuery(engineClient), parentID).
						WithEnvVariable("CACHE_BUSTER", fmt.Sprintf("%d-%d", attempt, worker)).
						WithExec([]string{"sh", "-ec", "cat .git/HEAD"}).
						Stdout(ctx)
					if err != nil {
						return fmt.Errorf("attempt %d worker %d: %w", attempt, worker, err)
					}
					if out != "ref: refs/heads/main\n" {
						return fmt.Errorf("attempt %d worker %d: unexpected HEAD contents %q", attempt, worker, out)
					}
					return nil
				})
			}
			close(start)

			require.NoError(t, eg.Wait(), "attempt %d", attempt)
		}
	})

	t.Run("git repository and ref survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-git-restart-state-" + rand.Text()
		repoDir := t.TempDir()

		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
		}

		runGit("init")
		runGit("config", "user.email", "dagger@example.com")
		runGit("config", "user.name", "Dagger Tests")
		require.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("git persistence\n"), 0o600))
		runGit("add", "README.md")
		runGit("commit", "-m", "initial commit")

		type gitRunOutput struct {
			commit  string
			random  string
			readme  string
			layered string
			summary string
		}

		runChain := func(ctx context.Context, t *testctx.T, engineClient *dagger.Client, layerExtra bool) gitRunOutput {
			t.Helper()

			repo := core.NewQuery(engineClient).Host().Directory(repoDir).AsGit()
			ref := repo.Head()
			commitFromRef, err := ref.CommitSHA(ctx)
			require.NoError(t, err)

			ctr := core.NewQuery(engineClient).
				Container().
				From(alpineImage).
				WithExec([]string{"apk", "add", "git"}).
				WithMountedDirectory("/repo", ref.Tree()).
				WithExec([]string{"sh", "-ec", `
set -eu
mkdir -p /work
git -C /repo rev-parse HEAD > /work/commit.txt
cat /repo/README.md > /work/readme.txt
head -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /work/random.txt
`})

			if layerExtra {
				ctr = ctr.WithExec([]string{"sh", "-ec", `
set -eu
printf 'layered\n' > /work/layered.txt
{
  printf 'commit='
  tr -d '\n' < /work/commit.txt
  printf '\nrandom='
  tr -d '\n' < /work/random.txt
  printf '\n'
} > /work/summary.txt
`})
			}

			workDir := ctr.Directory("/work")

			commitFromWorktree, err := workDir.File("commit.txt").Contents(ctx)
			require.NoError(t, err)
			commitFromWorktree = strings.TrimSpace(commitFromWorktree)
			require.Equal(t, commitFromRef, commitFromWorktree)

			randomContents, err := workDir.File("random.txt").Contents(ctx)
			require.NoError(t, err)

			readmeContents, err := workDir.File("readme.txt").Contents(ctx)
			require.NoError(t, err)

			out := gitRunOutput{
				commit: commitFromWorktree,
				random: strings.TrimSpace(randomContents),
				readme: readmeContents,
			}
			if layerExtra {
				layeredContents, err := workDir.File("layered.txt").Contents(ctx)
				require.NoError(t, err)
				summaryContents, err := workDir.File("summary.txt").Contents(ctx)
				require.NoError(t, err)
				out.layered = strings.TrimSpace(layeredContents)
				out.summary = summaryContents
			}
			return out
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA := runChain(ctx, t, engineClientA, false)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		outB := runChain(ctx, t, engineClientB, true)
		require.Equal(t, outA.commit, outB.commit, "git ref commit should survive engine restart")
		require.Equal(t, outA.random, outB.random, "git-backed withExec result should survive engine restart")
		require.Equal(t, outA.readme, outB.readme, "mounted git tree contents should survive engine restart")
		require.Equal(t, "layered", outB.layered, "new withExec should still apply on top of the cached git-backed state")
		require.Contains(t, outB.summary, "commit="+outB.commit)
		require.Contains(t, outB.summary, "random="+outB.random)
	})

	t.Run("git commit changes survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "git-commit-changes-restart-" + rand.Text()
		upstreamA, serviceA, clientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamA, serviceA, clientA) })

		repo := core.NewQuery(clientA).Container().From(alpineImage).
			WithExec([]string{"apk", "add", "git"}).WithWorkdir("/repo").
			WithExec([]string{"sh", "-ec", `
git init
git config user.name Test
git config user.email test@example.com
printf 'before\n' > file
git add . && git commit -m root && git tag root
printf 'after\n' > file
git commit -am next
`}).Directory("/repo").AsGit()
		root := repo.Tag("root").TargetCommit()
		head := repo.Head().TargetCommit()
		changesets := []*core.Changeset{
			root.Changes(),
			head.Changes(),
			root.Changes(core.GitCommitChangesOpts{Against: head}),
			head.Changes(core.GitCommitChangesOpts{Against: head}),
		}
		ids := make([]core.ID, len(changesets))
		for i, changes := range changesets {
			_, err := changes.Sync(ctx)
			require.NoError(t, err)
			ids[i], err = changes.ID(ctx)
			require.NoError(t, err)
		}
		stopEngine(ctx, t, upstreamA, serviceA, clientA)
		upstreamA, serviceA, clientA = nil, nil, nil

		upstreamB, serviceB, clientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamB, serviceB, clientB) })
		for i, id := range ids {
			changes := core.Ref[*core.Changeset](core.NewQuery(clientB), id)
			// Traverse the persisted tree dependencies for the first time after restart.
			contents, err := changes.After().File("file").Contents(ctx)
			require.NoError(t, err)
			if i == 0 || i == 2 {
				require.Equal(t, "before\n", contents)
			} else {
				require.Equal(t, "after\n", contents)
			}
			empty, err := changes.IsEmpty(ctx)
			require.NoError(t, err)
			require.Equal(t, i == 3, empty)
			if i == 0 {
				entries, err := changes.Before().Entries(ctx)
				require.NoError(t, err)
				require.Empty(t, entries)
			} else {
				contents, err := changes.Before().File("file").Contents(ctx)
				require.NoError(t, err)
				if i == 1 {
					require.Equal(t, "before\n", contents)
				} else {
					require.Equal(t, "after\n", contents)
				}
			}
		}
	})

	t.Run("engine-dev container build survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-engine-dev-build-state-" + rand.Text()
		// Workspace detection anchors on the git root, but the repo tree's .git
		// varies by environment (a full dir in local checkouts, absent when the
		// outer check runs from a remote git workspace whose clone discards it).
		// Normalize: drop whatever is there and plant a worktree-style gitfile,
		// which workspace detection accepts as the boundary while `go build`'s
		// buildvcs stamping ignores it (a broken .git directory would be a hard
		// error there).
		//
		// The workspace lists only the module this calls: the source the tests
		// run in holds engine-dev and the local modules its generated clients
		// serve (testSourceExclude in .dagger/modules/engine-tests/test.go:
		// cli-dev, cni-plugins, python-client-payload, qemu, sshfs and tini),
		// not every module the repository's dagger.toml lists.
		repoDir := core.NewQuery(c).Host().Directory("/app", core.HostDirectoryOpts{Exclude: []string{".git"}}).
			WithNewFile(".git", "gitdir: /nonexistent\n").
			WithNewFile("dagger.toml", "[modules.engine-dev]\nsource = \".dagger/modules/engine-dev\"\n")
		engineDevVersion := "v0.0.0-test"
		writeRandomScript := "set -eu\nhead -c 32 /dev/urandom | sha256sum | cut -d' ' -f1 > /tmp/random\n"
		writeSummaryScript := "set -eu\ntest -x /usr/local/bin/dagger-engine\nprintf '%s|layered\\n' \"$(cat /tmp/random)\" > /tmp/summary\n"

		type startedDevEngine struct {
			service  *core.Service
			endpoint string
		}

		startDevEngine := func(ctx context.Context, t *testctx.T, bootID string) *startedDevEngine {
			t.Helper()

			engineCtr := devEngineContainerWithStateKey(
				c,
				stateKey,
				engineWithPersistenceTestGC(ctx, t),
				func(ctr *core.Container) *core.Container {
					return ctr.WithEnvVariable("_DAGGER_EGRAPH_BOOT_ID", bootID)
				},
			)
			service := devEngineContainerAsService(engineCtr)

			endpoint, err := serviceEndpointURL(ctx, service, 0, "tcp")
			require.NoError(t, err)

			return &startedDevEngine{
				service:  service,
				endpoint: endpoint,
			}
		}

		stopDevEngine := func(ctx context.Context, t *testctx.T, engine *startedDevEngine) {
			t.Helper()
			if engine == nil {
				return
			}
			if engine.service != nil {
				_, err := engine.service.Stop(ctx)
				require.NoError(t, err)
			}
		}

		runCLI := func(ctx context.Context, t *testctx.T, engine *startedDevEngine, mutateVersionAnnotation bool, args ...string) (string, error) {
			t.Helper()

			daggerCli := daggerCliFile(t, c)
			execArgs := append([]string{"/bin/dagger"}, args...)
			ctr := core.NewQuery(c).Container().From(alpineImage).
				WithServiceBinding("dev-engine", engine.service).
				WithMountedFile("/bin/dagger", daggerCli).
				WithEnvVariable("_EXPERIMENTAL_DAGGER_CLI_BIN", "/bin/dagger").
				WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", engine.endpoint).
				WithDirectory("/app", repoDir).
				WithWorkdir("/app").
				WithEnvVariable("CACHE_BUST", rand.Text())

			if mutateVersionAnnotation {
				ctr = ctr.WithExec([]string{
					"sh",
					"-ec",
					`test -f /app/.dagger/modules/engine-dev/builder.go
sed -i 's/var versionAnnotation = ocispecs.AnnotationVersion/var versionAnnotation = ocispecs.AnnotationVersion + "-test"/' /app/.dagger/modules/engine-dev/builder.go
grep -q 'var versionAnnotation = ocispecs.AnnotationVersion + "-test"' /app/.dagger/modules/engine-dev/builder.go`,
				})
			}

			ctr = ctr.WithExec(execArgs)

			stdout, err := ctr.Stdout(ctx)
			return strings.TrimSpace(stdout), err
		}

		runEngineDevRandom := func(ctx context.Context, t *testctx.T, engine *startedDevEngine, mutateVersionAnnotation bool) (string, error) {
			t.Helper()
			return runCLI(
				ctx,
				t,
				engine,
				mutateVersionAnnotation,
				"call", "engine-dev", "container",
				"--version", engineDevVersion,
				"with-exec", "--args", "true",
				"with-new-file", "--path", "/tmp/write-random.sh", "--contents", writeRandomScript,
				"with-exec", "--args", "sh,/tmp/write-random.sh",
				"file", "--path", "/tmp/random",
				"contents",
			)
		}

		engineABootID := "persist-engine-dev-build-engine-a"
		engineBBootID := "persist-engine-dev-build-engine-b"
		engineCBootID := "persist-engine-dev-build-engine-c"

		engineA := startDevEngine(ctx, t, engineABootID)
		t.Cleanup(func() { stopDevEngine(ctx, t, engineA) })

		randomA, err := runEngineDevRandom(ctx, t, engineA, false)
		require.NoError(t, err)
		require.NotEmpty(t, randomA)

		randomASecondSession, err := runEngineDevRandom(ctx, t, engineA, false)
		require.NoError(t, err)
		require.Equal(t, randomA, randomASecondSession, "engine-dev container build result should survive a new session on the same engine before restart")

		stopDevEngine(ctx, t, engineA)
		engineA = nil

		engineB := startDevEngine(ctx, t, engineBBootID)
		t.Cleanup(func() { stopDevEngine(ctx, t, engineB) })

		randomB, err := runEngineDevRandom(ctx, t, engineB, false)
		require.NoError(t, err)
		require.Equal(t, randomA, randomB, "engine-dev container build result should survive engine restart")

		layered, err := runCLI(
			ctx,
			t,
			engineB,
			false,
			"call", "engine-dev", "container",
			"--version", engineDevVersion,
			"with-exec", "--args", "true",
			"with-new-file", "--path", "/tmp/write-random.sh", "--contents", writeRandomScript,
			"with-exec", "--args", "sh,/tmp/write-random.sh",
			"with-new-file", "--path", "/tmp/write-summary.sh", "--contents", writeSummaryScript,
			"with-exec", "--args", "sh,/tmp/write-summary.sh",
			"file", "--path", "/tmp/summary",
			"contents",
		)
		require.NoError(t, err)
		require.Equal(t, randomB+"|layered", layered, "new withExec should still apply on top of the cached engine-dev container build")

		randomBChanged, err := runEngineDevRandom(ctx, t, engineB, true)
		require.NoError(t, err)
		require.NotEqual(t, randomB, randomBChanged, "engine-dev container build result should miss after the repo source changes")

		stopDevEngine(ctx, t, engineB)
		engineB = nil

		engineC := startDevEngine(ctx, t, engineCBootID)
		t.Cleanup(func() { stopDevEngine(ctx, t, engineC) })

		randomCChanged, err := runEngineDevRandom(ctx, t, engineC, true)
		require.NoError(t, err)
		require.Equal(t, randomBChanged, randomCChanged, "engine-dev container build result should survive engine restart with the repo source change in place")

		randomCRestored, err := runEngineDevRandom(ctx, t, engineC, false)
		require.NoError(t, err)
		require.Equal(t, randomB, randomCRestored, "engine-dev container build result should survive engine restart without the repo source change")
	})

	t.Run("cache volume survives restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-cache-volume-state-" + rand.Text()
		cacheKey := "persist-cache-volume-data-" + rand.Text()
		cacheValue := rand.Text()

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		cacheA := core.NewQuery(engineClientA).CacheVolume(cacheKey)
		outA, err := core.NewQuery(engineClientA).
			Container().
			From(alpineImage).
			WithEnvVariable("CACHE_VALUE", cacheValue).
			WithMountedCache("/mnt/cache", cacheA).
			WithExec([]string{"sh", "-ec", "echo \"$CACHE_VALUE\" >> /mnt/cache/sub-file; cat /mnt/cache/sub-file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, cacheValue+"\n", outA)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		cacheB := core.NewQuery(engineClientB).CacheVolume(cacheKey)
		outB, err := core.NewQuery(engineClientB).
			Container().
			From(alpineImage).
			WithMountedCache("/mnt/cache", cacheB).
			WithExec([]string{"sh", "-ec", "cat /mnt/cache/sub-file"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, cacheValue+"\n", outB)
	})

	t.Run("source-backed cache volume supports concurrent mounts after restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-source-cache-volume-state-" + rand.Text()
		cacheKey := "persist-source-cache-volume-data-" + rand.Text()

		cacheSource := func(client *dagger.Client) *core.Directory {
			return core.NewQuery(client).
				Container().
				From(alpineImage).
				WithNewFile("/cache-source/seed.txt", "seed\n").
				Directory("/cache-source")
		}

		mountSourceCache := func(client *dagger.Client) *core.Container {
			return core.NewQuery(client).
				Container().
				From(alpineImage).
				WithMountedCache(
					"/mnt/cache",
					core.NewQuery(client).CacheVolume(cacheKey),
					core.ContainerWithMountedCacheOpts{Source: cacheSource(client)},
				)
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })

		outA, err := mountSourceCache(engineClientA).
			WithExec([]string{"sh", "-ec", "cat /mnt/cache/seed.txt; echo initialized >> /mnt/cache/log.txt"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "seed\n", outA)

		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })

		var eg errgroup.Group
		for i := range 8 {
			eg.Go(func() error {
				out, err := mountSourceCache(engineClientB).
					WithEnvVariable("WORKER", fmt.Sprint(i)).
					WithExec([]string{"sh", "-ec", "cat /mnt/cache/seed.txt; sleep 2; echo \"$WORKER\" >> /mnt/cache/log.txt"}).
					Stdout(ctx)
				if err != nil {
					return fmt.Errorf("worker %d: %w", i, err)
				}
				if out != "seed\n" {
					return fmt.Errorf("worker %d: expected seed output, got %q", i, out)
				}
				return nil
			})
		}
		require.NoError(t, eg.Wait())
	})

	// A function that returns a list of lists must return the same items on
	// the first call, on a repeat call from the engine's own memory and on a
	// call after a restart, from what the first engine saved. Every item
	// differs from every other, so an item answered with another's value
	// shows. The module returns lists of lists of strings, of its own objects
	// and of core files, an owner that holds lists of its own objects, which
	// hold core files, and a list of collections. The SDK reads the owner's
	// list of lists and each collection, from what the engine sends back.
	t.Run("a list of lists a module returns keeps its items across a repeat call and a restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "persist-nested-list-state-" + rand.Text()
		opts := snapshotTestOptions(ctx, t)

		// The methods that the SDK runs take the step, which the answer echoes,
		// so that each step runs them in the SDK on what the engine sends back,
		// and the owner and the collections are read through the cache.
		type read struct{ name, query, want string }
		reads := func(step string) []read {
			return []read{
				{"strings", `{ strs }`, `{"strs": [["a", "b"], ["c"]]}`},
				{"module objects", `{ objs { name } }`, `{"objs": [[{"name": "a"}, {"name": "b"}], [{"name": "c"}]]}`},
				{"core files", `{ files { name contents } }`, `{"files": [[{"name": "a.txt", "contents": "a"}, {"name": "b.txt", "contents": "b"}], [{"name": "c.txt", "contents": "c"}]]}`},
				{"an owner's list of objects", `{ owner { pairs { name file { contents } } } }`, `{"owner": {"pairs": [{"name": "p", "file": {"contents": "P"}}, {"name": "q", "file": {"contents": "Q"}}]}}`},
				{"an owner's list of lists of objects, read by the SDK", fmt.Sprintf(`{ owner { describe(step: %q) } }`, step), fmt.Sprintf(`{"owner": {"describe": "%s: a:A,b:B|c:C"}}`, step)},
				// A collection's stored list has the name of its list operation.
				// The operation is read first on one list of collections, so
				// that the SDK's conversion of the stored list comes after it,
				// and second on the other, so that it comes before.
				{"a collection's list operation, first", `{ colls { list { name } } }`, `{"colls": [{"list": [{"name": "a"}, {"name": "b"}]}, {"list": [{"name": "c"}]}]}`},
				{"collections, read by the SDK", fmt.Sprintf(`{ colls { joined(step: %q) } }`, step), fmt.Sprintf(`{"colls": [{"joined": "%[1]s: a,b / stored-ab"}, {"joined": "%[1]s: c / stored-c"}]}`, step)},
				{"collections read by the SDK, first", fmt.Sprintf(`{ colls2 { joined(step: %q) } }`, step), fmt.Sprintf(`{"colls2": [{"joined": "%s: x,y / stored-xy"}]}`, step)},
				{"a collection's list operation, second", `{ colls2 { list { name } } }`, `{"colls2": [{"list": [{"name": "x"}, {"name": "y"}]}]}`},
			}
		}
		// Each read is a new session, so a repeat is answered by the cache,
		// not by the session's own state. A failed read is reported with the
		// others, so one run shows every function at every step.
		readAll := func(step string, client *dagger.Client) {
			t.Helper()
			for _, read := range reads(step) {
				out, err := moduleFixture(t, client, "go/nested-lists").
					WithEnvVariable("CACHE_BUST", rand.Text()).
					With(daggerQueryAt(".", read.query)).
					Stdout(ctx)
				var execErr *core.ExecError
				if errors.As(err, &execErr) {
					err = fmt.Errorf("%w\nstderr: %s", err, execErr.Stderr)
				}
				if !assert.NoError(t, err, "%s: %s", step, read.name) {
					continue
				}
				assert.JSONEq(t, read.want, out, "%s: %s", step, read.name)
			}
		}
		// logItems prints the call of every item the engine holds: the
		// function it came from, its position and its receiver.
		logItems := func(step string, svc *core.Service) {
			t.Helper()
			rows := readSnapshotRows(ctx, t, c, svc)
			ids := make([]uint64, 0, len(rows))
			for id := range rows {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			for _, id := range ids {
				call := rows[id].Call
				if call == nil || call.Nth == 0 || (call.Field != "strs" && call.Field != "objs" && call.Field != "files" && call.Field != "pairs" && call.Field != "grid" && call.Field != "colls" && call.Field != "colls2") {
					continue
				}
				var receiver uint64
				if call.Receiver != nil {
					receiver = call.Receiver.ResultID
				}
				typ, err := json.Marshal(call.Type)
				require.NoError(t, err)
				t.Logf("%s: result %d is item %d of %s, type %s, receiver result %d", step, id, call.Nth, call.Field, typ, receiver)
			}
		}

		upstreamSvcA, engineSvcA, engineClientA := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA) })
		readAll("first call", engineClientA)
		readAll("repeat call", engineClientA)
		logItems("before the restart", upstreamSvcA)
		stopEngine(ctx, t, upstreamSvcA, engineSvcA, engineClientA)
		upstreamSvcA = nil
		engineSvcA = nil
		engineClientA = nil

		upstreamSvcB, engineSvcB, engineClientB := startEngine(c, ctx, t, stateKey, opts...)
		t.Cleanup(func() { stopEngine(ctx, t, upstreamSvcB, engineSvcB, engineClientB) })
		readAll("call after the restart", engineClientB)
		logItems("after the restart", upstreamSvcB)
	})

	// A label that a module function sets before its commands is no part of
	// them: with a new value of it, after an engine restart, no command of the
	// function or of its caller runs again. A command that was left pending
	// below the label then shows under the session's call of it.
	t.Run("commands below a module function's label survive restart", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		stateKey := "below-labels-" + rand.Text()
		// Each command's output is random, so two sessions share one only if
		// the command ran once.
		random := func(path string) string {
			return fmt.Sprintf(`["sh", "-c", "head -c 16 /dev/urandom | od -An -tx1 > %s"]`, path)
		}
		seed := rand.Text()
		source := fmt.Sprintf(`type Test {
  pub base(build: String!): Container! {
    container
      .from(%q)
      .withEnvVariable("SEED", %q)
      .withLabel("build", build)
      .withExec(%s)
  }
}
`, alpineImage, seed, random("/first"))

		serve := func(client *dagger.Client) {
			t.Helper()
			mod := core.NewQuery(client).Directory().
				WithNewFile("dagger.json", dangModuleConfig("test", "")).
				WithNewFile("main.dang", source)
			require.NoError(t, mod.AsModuleSource().AsModule().Serve(ctx))
		}
		// A command on the function's result, of which a session reads a label
		// alone, which runs no command.
		onPending := func(client *dagger.Client, selection string) {
			t.Helper()
			_, err := testutil.QueryWithClient[struct{}](client, t, fmt.Sprintf(
				`{test{base(build: "1"){withExec(args: ["sh", "-c", "printf 'ran-%%s\\n' \"$SEED\" >&2"]){%s}}}}`,
				selection), nil)
			require.NoError(t, err)
		}

		type outputs struct{ First, Second, Third, Label string }
		build := func(client *dagger.Client, label string) (out outputs) {
			t.Helper()
			serve(client)

			res, err := testutil.QueryWithClient[struct {
				Test struct {
					Base struct {
						File     struct{ Contents string }
						WithExec struct {
							Label string
							File  struct{ ID, Contents string }
						}
					}
				}
			}](client, t, fmt.Sprintf(`{test{base(build: %q){
				file(path: "/first"){contents}
				withExec(args: %s){label(name: "build") file(path: "/second"){id contents}}
			}}}`, label, random("/second")), nil)
			require.NoError(t, err)
			base := res.Test.Base
			out.First = base.File.Contents
			out.Second = base.WithExec.File.Contents
			out.Label = base.WithExec.Label

			third, err := core.NewQuery(client).Container().From(alpineImage).
				WithFile("/second", core.Ref[*core.File](core.NewQuery(client), core.ID(base.WithExec.File.ID))).
				WithExec([]string{"sh", "-c", "cat /second; head -c 16 /dev/urandom | od -An -tx1"}).
				Stdout(ctx)
			require.NoError(t, err)
			out.Third = third
			return out
		}

		upA, tunnelA, a := startEngine(c, ctx, t, stateKey, engineWithPersistenceTestGC(ctx, t))
		t.Cleanup(func() { stopEngine(ctx, t, upA, tunnelA, a) })
		first := build(a, "1")
		require.Equal(t, "1", first.Label)
		onPending(a, `label(name: "build")`)
		stopEngine(ctx, t, upA, tunnelA, a)
		upA, tunnelA, a = nil, nil, nil

		upB := devEngineContainerAsService(devEngineContainerWithStateKey(c, stateKey, engineWithPersistenceTestGC(ctx, t)))
		tunnelB, endpoint, err := startTunnelURL(ctx, core.NewQuery(c), upB, 0, "tcp")
		require.NoError(t, err)
		var b *dagger.Client
		t.Cleanup(func() { stopEngine(ctx, t, upB, tunnelB, b) })

		// This session calls a later command on the pending one, which runs
		// both. The output is the first one's to show.
		traced, sink := connectWithTrace(ctx, t, engineconn.Config{RunnerHost: endpoint})
		serve(traced)
		onPending(traced, `withExec(args: ["true"]){sync}`)
		require.NoError(t, traced.Close())
		calls := sink.shownSpans("Container.withExec")
		require.Len(t, calls, 2)
		under := sink.spansWithLog("ran-" + seed)
		require.NotEmpty(t, under)
		for _, id := range under {
			require.Equal(t, hex.EncodeToString(calls[0].SpanId), id)
		}

		b, err = dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
		require.NoError(t, err)
		second := build(b, "2")
		first.Label = "2"
		require.Equal(t, first, second)
	})
}
