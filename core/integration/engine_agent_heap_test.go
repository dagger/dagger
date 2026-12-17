package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/google/pprof/profile"
	"github.com/stretchr/testify/require"
)

// heapProfile reads the engine's heap profile, taken after a collection.
func (e *clientEngine) heapProfile(ctx context.Context, t *testctx.T, outer *dagger.Client) *profile.Profile {
	t.Helper()
	// Twice, so that what the first collection's finalizers and cleanups
	// freed is gone from the second's profile.
	e.debugGet(ctx, t, outer, "/debug/gc")
	out, err := core.NewQuery(outer).Container().From(alpineImage).
		WithServiceBinding("dev-engine", e.service).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"sh", "-c", "wget -qO- 'http://dev-engine:6060/debug/pprof/heap?gc=1' | base64"}).
		Stdout(ctx)
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(out), ""))
	require.NoError(t, err)
	prof, err := profile.Parse(bytes.NewReader(raw))
	require.NoError(t, err)
	return prof
}

// heapGoroutines reads how many goroutines the engine has.
func (e *clientEngine) heapGoroutines(ctx context.Context, t *testctx.T, outer *dagger.Client) string {
	t.Helper()
	out := e.debugGet(ctx, t, outer, "/debug/pprof/goroutine?debug=1")
	line, _, _ := strings.Cut(out, "\n")
	return strings.TrimSuffix(strings.TrimPrefix(line, "goroutine profile: total "), "\n")
}

// heapFrameName shortens a function's name: without this repository's
// import path, nor its type arguments.
func heapFrameName(name string) string {
	name = strings.TrimPrefix(name, "github.com/dagger/dagger/")
	var b strings.Builder
	depth := 0
	for _, r := range name {
		switch r {
		case '[':
			depth++
		case ']':
			depth--
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// heapCategories name what an allocation is kept for, by a function on its
// stack: the innermost frame that any of them matches decides.
var heapCategories = []struct {
	name   string
	frames []string
}{
	{"session: call payload delivery state", []string{"callPayloadDeliveryStore", "callPayloadStates", "claimCallPayload", "takeCallPayloadForWrite", "settleCallPayload"}},
	{"session: telemetry seen keys", []string{"TelemetrySeenKey"}},
	{"session: client records", []string{"cloneClientMetadata", "sealClientMetadata", "registerNestedClientTransport", "getOrInitClient", "initializeDaggerClient", "clientRecord"}},
	{"session: workload uses", []string{"workloadUses"}},
	{"session: agents and conversations", []string{"core.(*AgentRuntime)", "core.(*AgentRuntimes)", "core.(*LLM)", "core.(*LLMContentBlock)", "core.cloneLLM", "llmSchema", "agentSchema"}},
	{"telemetry store (engine/clientdb)", []string{"engine/clientdb."}},
	{"telemetry pipeline", []string{"go.opentelemetry.io/", "engine/telemetry.", "enginetel.", "dagger.io/dagger/telemetry."}},
	{"cache: in-memory bolt (leases, snapshot records)", []string{"go.etcd.io/bbolt."}},
	{"cache: snapshot manager", []string{"engine/snapshots.", "engine/snapshots/"}},
	{"cache: a result's lazy evaluation and parts", []string{"runLazyTask", "runLazyEvalBody", "PartHost", "PartGateCell", "lazyState", "registerLazyEvaluation", "completePartsHeld", "resultSnapshots", "syncResultSnapshotLeases", "snapshotChains"}},
	{"cache: session ownership of results", []string{"sessionResult", "ownerScope", "OwnerScope", "trackSessionResult"}},
	{"cache: results and their index", []string{"dagql.(*Cache)", "dagql.(*ResultCall", "dagql.(*idSetIndex)", "dagql.(*digestPostings)", "dagql.newEgraphTerm", "dagql.(*sharedResult)"}},
	{"cache: values of results (core)", []string{"core.", "core/schema."}},
	{"http and graphql serving", []string{"net/http", "gqlgen", "dagql.(*Server)"}},
}

func heapCategory(frames []string) string {
	for _, frame := range frames {
		for _, category := range heapCategories {
			for _, match := range category.frames {
				if strings.Contains(frame, match) {
					return category.name
				}
			}
		}
	}
	return "other"
}

// heapSites sums a heap profile's live bytes and objects by a key of each
// sample's stack.
func heapSites(prof *profile.Profile, key func(frames []string) string) map[string][2]int64 {
	space, objects := -1, -1
	for i, st := range prof.SampleType {
		switch st.Type {
		case "inuse_space":
			space = i
		case "inuse_objects":
			objects = i
		}
	}
	out := map[string][2]int64{}
	if space < 0 || objects < 0 {
		return out
	}
	for _, sample := range prof.Sample {
		var frames []string
		for _, loc := range sample.Location {
			for _, line := range loc.Line {
				if line.Function != nil {
					frames = append(frames, heapFrameName(line.Function.Name))
				}
			}
		}
		k := key(frames)
		cur := out[k]
		cur[0] += sample.Value[space]
		cur[1] += sample.Value[objects]
		out[k] = cur
	}
	return out
}

// heapGrowthReport says where the live heap of cur grew over base's, per
// step: by the function that allocated, and by the stack that did.
func heapGrowthReport(label string, base, cur *profile.Profile, steps, topFuncs, topStacks, stackDepth int) string {
	var b strings.Builder
	table := func(title string, top int, key func([]string) string) {
		before, after := heapSites(base, key), heapSites(cur, key)
		type row struct {
			key            string
			bytes, objects int64
		}
		var rows []row
		var total int64
		for k, v := range after {
			rows = append(rows, row{k, v[0] - before[k][0], v[1] - before[k][1]})
		}
		for k, v := range before {
			if _, ok := after[k]; !ok {
				rows = append(rows, row{k, -v[0], -v[1]})
			}
		}
		for _, r := range rows {
			total += r.bytes
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].bytes != rows[j].bytes {
				return rows[i].bytes > rows[j].bytes
			}
			return rows[i].key < rows[j].key
		})
		fmt.Fprintf(&b, "HEAP %s | %s: %+d bytes over %d steps, %+.0f B/step\n", label, title, total, steps, float64(total)/float64(steps))
		for i, r := range rows {
			if i == top || r.bytes <= 0 {
				break
			}
			fmt.Fprintf(&b, "HEAP %s | %8.0f B/step %7.2f obj/step  %s\n", label, float64(r.bytes)/float64(steps), float64(r.objects)/float64(steps), r.key)
		}
	}
	table("by what it is kept for", len(heapCategories)+1, heapCategory)
	table("by allocating function", topFuncs, func(frames []string) string {
		if len(frames) == 0 {
			return "?"
		}
		return frames[0]
	})
	table("by allocating stack", topStacks, func(frames []string) string {
		// The runtime's own frames say nothing of who allocated, nor do
		// those every call goes through.
		var kept []string
		for _, frame := range frames {
			if len(kept) > 0 && (strings.HasPrefix(frame, "runtime.") || strings.HasPrefix(frame, "sync.(*Once)") ||
				strings.HasPrefix(frame, "dagql.(*Cache).getOrInitCall") || strings.HasPrefix(frame, "dagql.(*Cache).wait")) {
				continue
			}
			kept = append(kept, frame)
			if len(kept) == stackDepth {
				break
			}
		}
		return strings.Join(kept, " < ")
	})
	return b.String()
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestAgentStepHeapGrowth measures what an engine's live heap gains per agent
// step, and names the allocations it is made of, by the difference of two
// heap profiles taken after a collection: one once the agent's first turn
// is done, one after its last. It then closes the session and compares the
// heap of the engine, now idle, with what it was before the session.
//
// Each mode runs in an engine of its own: "default", and "control" with the
// release of a step's results and the detaching of conversations off. It is
// a measurement, not a check, and long: it runs only with _DAGGER_BENCH set
// (engine-dev's test-profile sets it), for _DAGGER_AGENT_HEAP_STEPS steps
// (1000 if unset). The reports' lines start with HEAP.
func (EngineSuite) TestAgentStepHeapGrowth(ctx context.Context, t *testctx.T) {
	if os.Getenv("_DAGGER_BENCH") == "" {
		t.Skip("a measurement: set _DAGGER_BENCH to run it")
	}
	const stepsPerTurn = 100
	turns := max(2, envInt("_DAGGER_AGENT_HEAP_STEPS", 1000)/stepsPerTurn)

	for _, mode := range []struct {
		name string
		env  []string
		// scopes is how many owner scopes a session is left with between
		// an agent's steps.
		scopes int
	}{
		{name: "default", scopes: 1},
		{name: "control", env: []string{"_DAGGER_NO_SCOPED_RELEASE", "_DAGGER_NO_CONVERSATION_DETACH"}},
	} {
		t.Run(mode.name, func(ctx context.Context, t *testctx.T) {
			outer := connect(ctx, t)
			e := startClientEngine(ctx, t, outer, "agent-heap-"+mode.name, func(ctr *core.Container) *core.Container {
				for _, name := range mode.env {
					ctr = ctr.WithEnvVariable(name, "1")
				}
				// A step's growth is spread over many small allocations:
				// sample them finely enough to tell them apart.
				return ctr.WithEnvVariable("GODEBUG", "memprofilerate=4096")
			})

			// idle waits for the engine to have no session left.
			idle := func() {
				t.Helper()
				var ownership, lifecycle struct {
					Sessions []json.RawMessage `json:"sessions"`
				}
				for range 120 {
					require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/dagql/ownership")), &ownership))
					require.NoError(t, json.Unmarshal([]byte(e.debugGet(ctx, t, outer, "/debug/client-lifecycle")), &lifecycle))
					if len(ownership.Sessions) == 0 && len(lifecycle.Sessions) == 0 {
						return
					}
					time.Sleep(time.Second)
				}
				require.Fail(t, "the engine still has a session")
			}

			// prune has the engine drop every cache entry it may: what is left
			// of a closed session then is what the engine cannot give back.
			prune := func() {
				t.Helper()
				client := e.connect(ctx, t, t.TempDir())
				require.NoError(t, core.NewQuery(client).Engine().LocalCache().Prune(ctx))
				require.NoError(t, client.Close())
				idle()
			}

			// The first conversation an engine has pays for what the engine
			// sets up once.
			func() {
				client := e.connect(ctx, t, t.TempDir())
				defer func() { require.NoError(t, client.Close()) }()
				warmup := spawnScriptedAgent(ctx, t, client, "warmup", 1, 20, false)
				_, _, err := warmup.agent.sendAndWait(ctx, t, warmup.prompt(0))
				require.NoError(t, err)
			}()
			idle()
			prune()
			before := e.heapProfile(ctx, t, outer)
			t.Logf("%s: heap profiles sample an allocation per %d bytes", mode.name, before.Period)

			var first, last *profile.Profile
			func() {
				client := e.connect(ctx, t, t.TempDir())
				defer func() { require.NoError(t, client.Close()) }()
				scripted := spawnScriptedAgent(ctx, t, client, "measured", turns, stepsPerTurn, false)
				for turn := range turns {
					_, got, err := scripted.agent.sendAndWait(ctx, t, scripted.prompt(turn))
					require.NoError(t, err)
					require.Equal(t, scripted.reply(turn), got)
					holdings := e.holdings(ctx, t, outer, mode.scopes, true)
					t.Logf("%s: after %d steps: %.2f MiB live heap, %d results in the cache, %d of them held by the session, %d install spans, %d lazy spans, %d client records, %s goroutines",
						mode.name, (turn+1)*stepsPerTurn, float64(holdings.HeapBytes)/(1<<20), holdings.CacheResults, holdings.Results, holdings.InstallSpans, holdings.LazySpans, holdings.ClientRecords, e.heapGoroutines(ctx, t, outer))
					switch turn {
					case 0:
						first = e.heapProfile(ctx, t, outer)
					case turns - 1:
						last = e.heapProfile(ctx, t, outer)
					}
				}
			}()
			t.Logf("%s: live heap growth per step, from step %d to step %d:\n%s",
				mode.name, stepsPerTurn, turns*stepsPerTurn, heapGrowthReport(mode.name+" live", first, last, (turns-1)*stepsPerTurn, 60, 40, 10))

			idle()
			closed := e.heapProfile(ctx, t, outer)
			t.Logf("%s: live heap of the idle engine, after a session of %d steps over before it:\n%s",
				mode.name, turns*stepsPerTurn, heapGrowthReport(mode.name+" closed", before, closed, turns*stepsPerTurn, 20, 20, 10))
			prune()
			pruned := e.heapProfile(ctx, t, outer)
			t.Logf("%s: live heap of the idle engine with its cache pruned, after a session of %d steps over before it:\n%s",
				mode.name, turns*stepsPerTurn, heapGrowthReport(mode.name+" pruned", before, pruned, turns*stepsPerTurn, 20, 20, 10))
		})
	}
}
