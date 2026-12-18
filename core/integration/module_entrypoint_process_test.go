package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"

	dagcore "github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql/dagui"
	telemetry "github.com/dagger/otel-go"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

// The process reads the engine with the dagger CLI that the module ships, so
// the test needs no SDK. Lazy separates creating the process from running it.
// Shared starts a process whose recipe holds nothing of the module, so modules
// sharing its cache key would show. Stdio prints from a helper without API
// access, then from the module process, which returns its result in a file as
// SDK entrypoints do.
const moduleProcessEntrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Probe")
        .withConstructor(function("", typeDef.withObject("Probe")))
        .withFunction(function("Process", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Grandchild", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Call", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Lazy", typeDef.withObject("Container")))
        .withFunction(function("Shared", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("DefaultNesting", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Stdio", typeDef.withKind(TypeDefKind.STRING_KIND))),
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
    } else if (fnName == "Process") {
      (JSON.encode(process("process").stdout) :: JSON!)
    } else if (fnName == "Grandchild") {
      (JSON.encode(process("grandchild").stdout) :: JSON!)
    } else if (fnName == "Call") {
      (JSON.encode(process("call").stdout) :: JSON!)
    } else if (fnName == "DefaultNesting") {
      (JSON.encode(sharedProcess.withExec(["sh", "/query.sh"]).stdout) :: JSON!)
    } else if (fnName == "Stdio") {
      (stdio.file("/result.json").contents :: JSON!)
    } else if (fnName == "Lazy") {
      (JSON.encode(process("process").id) :: JSON!)
    } else {
      (JSON.encode(shared) :: JSON!)
    }
  }

  let shared: String! {
    sharedProcess.withExec(["sh", "/query.sh"], experimentalPrivilegedNesting: true).stdout
  }

  let sharedProcess: Container! {
    container.from("%[1]s").withNewFile("/query.sh", %[2]q)
  }

  let stdio: Container! {
    container
      .from("%[1]s")
      .withFile("/probe.sh", currentModule.source.file("probe.sh"))
      .withFile("/nonce", currentModule.source.file("nonce"))
      .withExec(["sh", "/probe.sh", "helper"], disableDaggerInDagger: true)
      .withExec(["sh", "/probe.sh", "stdio"])
  }

  let process(mode: String!): Container! {
    container
      .from("%[1]s")
      .withFile("/usr/local/bin/dagger", currentModule.source.file("bin/dagger"))
      .withFile("/probe.sh", currentModule.source.file("probe.sh"))
      .withEnvVariable("IMAGE", "%[1]s")
      .withExec(["sh", "/probe.sh", mode], experimentalPrivilegedNesting: true)
  }
}
`

// The grandchild reuses the CLI through its file ID, which only a process that
// serves the module can read.
const moduleProcessScript = `set -e
query() { echo "$1" | dagger query; }
case "$1" in
process)
  query '{currentModule{name}}'
  ;;
call)
  query '{currentFunctionCall{name}}' 2>&1 || true
  ;;
helper)
  echo "helper-$(cat /nonce)"
  ;;
stdio)
  echo "stdout-$(cat /nonce)"
  echo "stderr-$(cat /nonce)" >&2
  printf '"done"' > /result.json
  ;;
grandchild)
  cli=$(query '{currentModule{source{file(path:"bin/dagger"){id}}}}' | tr -d ' \n' | sed 's/.*"id":"\([^"]*\)".*/\1/')
  query "{
    container {
      from(address: \"$IMAGE\") {
        withFile(path: \"/usr/local/bin/dagger\", source: \"$cli\") {
          withExec(
            args: [\"sh\", \"-c\", \"echo {currentModule{name}} | dagger query\"]
            experimentalPrivilegedNesting: true
            expect: ANY
          ) { stderr }
        }
      }
    }
  }"
  ;;
esac
`

// sharedProcessScript asks the engine for the module without the CLI, which
// would put a file of the module into the process's recipe.
const sharedProcessScript = `wget -q -O- \
  --header "Content-Type: application/json" \
  --header "Authorization: Basic $(printf %s: "$DAGGER_SESSION_TOKEN" | base64)" \
  --post-data '{"query":"{currentModule{name}}"}' \
  "http://127.0.0.1:$DAGGER_SESSION_PORT/query"
`

func moduleProcessFixture(t *testctx.T, ctr *core.Container, dir, name string) *core.Container {
	t.Helper()
	return ctr.
		WithNewFile(dir+"/dagger-module.toml", strings.Replace(sourcesModuleManifest, `name = "m"`, fmt.Sprintf("name = %q", name), 1)).
		WithNewFile(dir+"/entrypoint/main.dang", fmt.Sprintf(moduleProcessEntrypoint, alpineImage, sharedProcessScript)).
		WithNewFile(dir+"/probe.sh", moduleProcessScript)
}

// An SDK entrypoint runs each function in a process that it starts, so that
// process must serve the module, as the process of a container runtime does.
func (ModuleSuite) TestModuleEntrypointProcessServesModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	cli := daggerCliFile(t, c)
	ctr := goGitBase(t, c)
	ctr = moduleProcessFixture(t, ctr, "m", "m").WithFile("m/bin/dagger", cli)
	call := func(ctx context.Context, t *testctx.T, ctr *core.Container, args ...string) string {
		t.Helper()
		out, err := ctr.With(daggerCallAt(args[0], args[1:]...)).Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	t.Run("the process serves the module", func(ctx context.Context, t *testctx.T) {
		require.Contains(t, call(ctx, t, ctr, "./m", "process"), `"name": "m"`)
	})

	t.Run("a process with the default nesting serves the module", func(ctx context.Context, t *testctx.T) {
		require.Contains(t, call(ctx, t, ctr, "./m", "default-nesting"), `"name":"m"`)
	})

	t.Run("the process does not get the call", func(ctx context.Context, t *testctx.T) {
		require.Contains(t, call(ctx, t, ctr, "./m", "call"), "no current function call")
	})

	t.Run("a process started by the module process does not", func(ctx context.Context, t *testctx.T) {
		require.Contains(t, call(ctx, t, ctr, "./m", "grandchild"), "no current module")
	})

	t.Run("the caller that runs the returned process gets the module", func(ctx context.Context, t *testctx.T) {
		require.Contains(t, call(ctx, t, ctr, "./m", "lazy", "stdout"), `"name": "m"`)
	})

	t.Run("modules with the same process do not share its result", func(ctx context.Context, t *testctx.T) {
		both := moduleProcessFixture(t, ctr, "n", "n").WithFile("n/bin/dagger", cli)
		require.Contains(t, call(ctx, t, both, "./m", "shared"), `"name":"m"`)
		require.Contains(t, call(ctx, t, both, "./n", "shared"), `"name":"n"`)
	})
}

// The module process prints the function body's output, so the output shows on
// the function call as a runtime's does. A helper without API access stays in
// the entrypoint's plumbing.
func (ModuleSuite) TestModuleEntrypointStdoutLogs(ctx context.Context, t *testctx.T) {
	if _, nested := os.LookupEnv("DAGGER_SESSION_PORT"); nested {
		t.Skip("needs its own CLI session to forward telemetry to the sink")
	}
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, sink.clientOpts()...)
	nonce := rand.Text()
	stdout, stderr, helper := "stdout-"+nonce, "stderr-"+nonce, "helper-"+nonce

	run := moduleProcessFixture(t, goGitBase(t, c), "m", "m").
		WithNewFile("m/nonce", nonce).
		WithExec([]string{"dagger", "--progress=logs", "call", "-m", "./m", "stdio"}, core.ContainerWithExecOpts{UseEntrypoint: true})
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "done", strings.TrimSpace(out), "the result is unchanged")
	rendered, err := run.Stderr(ctx)
	require.NoError(t, err)
	require.NoError(t, c.Close())

	// The logs frontend prints a span's output at default verbosity only when
	// no parent encapsulates it.
	require.Equal(t, 1, strings.Count(rendered, stdout), rendered)
	require.Equal(t, 1, strings.Count(rendered, stderr), rendered)
	require.NotContains(t, rendered, helper)

	// Module m namespaces its Probe object.
	const fnSpan, entrypointSpan = "MProbe.stdio", "call module entrypoint"
	// owner -> output -> stdio.stream of each record. The run's own exec
	// echoes the rendered output on a span that has neither owner. The dagger
	// CLI forwards the telemetry it receives to its exec's OTLP endpoint, so
	// the sink gets each record of its session twice, unchanged; a record
	// emitted twice has another timestamp.
	got := map[string]map[string][]int64{fnSpan: {}, entrypointSpan: {}}
	seen := map[string]bool{}
	_, exports := sink.capture()
	sink.read(func(db *dagui.DB) {
		for _, req := range exports {
			for _, rl := range req.ResourceLogs {
				for _, sl := range rl.ScopeLogs {
					for _, lr := range sl.LogRecords {
						var id trace.SpanID
						copy(id[:], lr.SpanId)
						span := db.Spans.Map[dagui.SpanID{SpanID: id}]
						body := strings.TrimSpace(lr.GetBody().GetStringValue())
						key := fmt.Sprintf("%x %d %s", lr.SpanId, lr.TimeUnixNano, body)
						if span == nil || !strings.HasSuffix(body, nonce) || seen[key] {
							continue
						}
						seen[key] = true
						owner := span.Name
						if owner != fnSpan {
							owner = nearestAncestor(span, fnSpan, entrypointSpan).Name
						}
						for _, attr := range lr.Attributes {
							if got[owner] != nil && attr.Key == telemetry.StdioStreamAttr {
								got[owner][body] = append(got[owner][body], attr.GetValue().GetIntValue())
							}
						}
					}
				}
			}
		}
	})
	require.Equal(t, map[string]map[string][]int64{
		fnSpan:         {stdout: {1}, stderr: {2}},
		entrypointSpan: {helper: {1}},
	}, got)
}

// markedProcessEntrypoint declares callDigest and sets it on its module
// process only, as generated entrypoints do. Before that process it runs a
// build step with API access, as an SDK's build does with the default nesting.
const markedProcessEntrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Probe")
        .withConstructor(function("", typeDef.withObject("Probe")))
        .withFunction(function("Modules", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Stdio", typeDef.withKind(TypeDefKind.STRING_KIND))),
    ]
  }

  pub call(
    workspace: Workspace!,
    receiverType: String!,
    receiverValue: JSON,
    fnName: String!,
    fnArgs: JSON!,
    callDigest: String,
  ): JSON! {
    if (fnName == "") {
      ("{}" :: JSON!)
    } else if (fnName == "Modules") {
      let build = base.withExec(["sh", "/probe.sh", "module"]).stdout
      let process = base
        .withEnvVariable("%[2]s", callDigest ?? "")
        .withExec(["sh", "/probe.sh", "module"])
        .stdout
      (JSON.encode("build: " + build + "process: " + process) :: JSON!)
    } else {
      (base
        .withExec(["sh", "/probe.sh", "build"])
        .withEnvVariable("%[2]s", callDigest ?? "")
        .withExec(["sh", "/probe.sh", "stdio"])
        .file("/result.json")
        .contents :: JSON!)
    }
  }

  let base: Container! {
    container
      .from("%[1]s")
      .withFile("/usr/local/bin/dagger", currentModule.source.file("bin/dagger"))
      .withFile("/probe.sh", currentModule.source.file("probe.sh"))
      .withFile("/nonce", currentModule.source.file("nonce"))
  }
}
`

const markedProcessScript = `case "$1" in
module)
  echo '{currentModule{name}}' | dagger query 2>&1 | tr '\n' ' '
  echo
  ;;
build)
  echo "build-$(cat /nonce)"
  ;;
stdio)
  echo "stdout-$(cat /nonce)"
  echo "stderr-$(cat /nonce)" >&2
  printf '"done"' > /result.json
  ;;
esac
`

func markedProcessFixture(t *testctx.T, c *dagger.Client, nonce string) *core.Container {
	t.Helper()
	return goGitBase(t, c).
		WithNewFile("m/dagger-module.toml", sourcesModuleManifest).
		WithNewFile("m/entrypoint/main.dang", fmt.Sprintf(markedProcessEntrypoint, alpineImage, dagcore.ModuleCallDigestEnv)).
		WithNewFile("m/probe.sh", markedProcessScript).
		WithNewFile("m/nonce", nonce).
		WithFile("m/bin/dagger", daggerCliFile(t, c))
}

// An entrypoint that declares callDigest marks its module process with it,
// so only that exec serves the module: a build step with API access, which an
// SDK's build gets with the default nesting, doesn't.
func (ModuleSuite) TestModuleEntrypointMarkedProcessServesModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out, err := markedProcessFixture(t, c, rand.Text()).With(daggerCallAt("./m", "modules")).Stdout(ctx)
	require.NoError(t, err)
	build, process, ok := strings.Cut(out, "process: ")
	require.True(t, ok, out)
	require.Contains(t, build, "no current module", out)
	require.Contains(t, process, `"name": "m"`, out)
}

// The build steps of an entrypoint that marks its module process keep their
// own span and logs; only the module process's output shows on the function
// call (trace 150bc33a: a failed Java build's output was on the function).
// The exec that runs the CLI also logs the CLI's rendering of that output on
// its own span, which the test leaves out.
func (ModuleSuite) TestModuleEntrypointBuildLogsStayOnBuild(ctx context.Context, t *testctx.T) {
	if _, nested := os.LookupEnv("DAGGER_SESSION_PORT"); nested {
		t.Skip("needs its own CLI session to forward telemetry to the sink")
	}
	sink := newAgentTraceSink(t)
	c := connect(ctx, t, sink.clientOpts()...)
	nonce := rand.Text()
	stdout, stderr, build := "stdout-"+nonce, "stderr-"+nonce, "build-"+nonce

	run := markedProcessFixture(t, c, nonce).
		WithExec([]string{"dagger", "--progress=logs", "call", "-m", "./m", "stdio"}, core.ContainerWithExecOpts{UseEntrypoint: true})
	out, err := run.Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "done", strings.TrimSpace(out))
	require.NoError(t, c.Close())

	const fnSpan = "MProbe.stdio"
	// output -> name of the span it was logged on, and of that span's
	// nearest function call ancestor. The sink gets each record twice (see
	// TestModuleEntrypointStdoutLogs). ids lists the spans of each output, to
	// name them when the test fails.
	type owner struct{ span, fn string }
	got := map[string]map[owner]bool{}
	ids := map[string][]string{}
	_, exports := sink.capture()
	sink.read(func(db *dagui.DB) {
		// The exec that runs the CLI prints the logs frontend's rendering of
		// the function's output on its stderr, and the engine logs a stream
		// as one record for each chunk it reads. The lines of the output come
		// in one record or in several, as the engine's reads fall, and a
		// record of one line has the body that the process printed. That exec
		// is an ancestor of the function call, and the module's own spans,
		// the process's among them, are below it, so the records of the
		// ancestors are left out.
		echo := map[dagui.SpanID]bool{}
		for span := range db.Spans.Iter() {
			if span.Name == fnSpan {
				for parent := span.ParentSpan; parent != nil; parent = parent.ParentSpan {
					echo[parent.ID] = true
				}
			}
		}
		for _, req := range exports {
			for _, rl := range req.ResourceLogs {
				for _, sl := range rl.ScopeLogs {
					for _, lr := range sl.LogRecords {
						var id trace.SpanID
						copy(id[:], lr.SpanId)
						span := db.Spans.Map[dagui.SpanID{SpanID: id}]
						body := strings.TrimSpace(lr.GetBody().GetStringValue())
						if span == nil || echo[span.ID] || !strings.HasSuffix(body, nonce) {
							continue
						}
						ids[body] = append(ids[body], span.Name+" "+span.ID.SpanID.String())
						o := owner{span: span.Name, fn: span.Name}
						if o.fn != fnSpan {
							o.fn = nearestAncestor(span, fnSpan).Name
						}
						if got[body] == nil {
							got[body] = map[owner]bool{}
						}
						got[body][o] = true
					}
				}
			}
		}
	})
	require.Equal(t, map[owner]bool{{span: fnSpan, fn: fnSpan}: true}, got[stdout], "owners %v, spans %v", got, ids)
	require.Equal(t, map[owner]bool{{span: fnSpan, fn: fnSpan}: true}, got[stderr], "owners %v, spans %v", got, ids)
	require.Len(t, got[build], 1, "owners %v, spans %v", got, ids)
	for o := range got[build] {
		require.Contains(t, o.span, "withExec", "the build's output is on its own exec")
		require.Equal(t, fnSpan, o.fn, "under the function call")
	}
}

func (ModuleSuite) TestModuleFunctionProcessHasNoModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out, err := goGitBase(t, c).
		WithNewFile("dagger.json", `{"name":"plain","engineVersion":"latest","sdk":{"source":"dang"}}`).
		WithNewFile("main.dang", fmt.Sprintf(`type Plain {
  pub process(cli: File!): String! {
    container
      .from("%s")
      .withFile("/usr/local/bin/dagger", cli)
      .withExec(["sh", "-c", "echo '{currentModule{name}}' | dagger query"], experimentalPrivilegedNesting: true, expect: ReturnType.ANY)
      .stderr
  }
}
`, alpineImage)).
		With(daggerCall("process", "--cli", testCLIBinPath)).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "no current module")
}

// moduleCacheEntrypoint appends the module's name to a cache volume, once from
// the entrypoint itself and once from a process it starts, and returns every
// name appended so far, which shows the modules each volume is shared with.
const moduleCacheEntrypoint = `type Entrypoint implements ModuleEntrypoint {
  pub types(workspace: Workspace!): [TypeDef!]! {
    [
      typeDef
        .withObject("Probe")
        .withConstructor(function("", typeDef.withObject("Probe")))
        .withFunction(function("Entrypoint", typeDef.withKind(TypeDefKind.STRING_KIND)))
        .withFunction(function("Process", typeDef.withKind(TypeDefKind.STRING_KIND))),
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
    } else if (fnName == "Entrypoint") {
      (JSON.encode(base
        .withMountedCache("/cache", cacheVolume(%[2]q))
        .withExec(["sh", "-c", "echo " + currentModule.name + " >> /cache/log; cat /cache/log"])
        .stdout) :: JSON!)
    } else {
      (JSON.encode(base
        .withFile("/usr/local/bin/dagger", currentModule.source.file("bin/dagger"))
        .withFile("/probe.sh", currentModule.source.file("probe.sh"))
        .withEnvVariable("IMAGE", %[1]q)
        .withEnvVariable("NAME", currentModule.name)
        .withExec(["sh", "/probe.sh"], experimentalPrivilegedNesting: true)
        .stdout) :: JSON!)
    }
  }

  let base: Container! {
    container.from(%[1]q)
  }
}
`

// moduleCacheProcessScript does what the entrypoint does, from the module's
// process.
const moduleCacheProcessScript = `set -e
query() { echo "$1" | dagger query; }
cache=$(query '{cacheVolume(key: "%[1]s"){id}}' | tr -d ' \n' | sed 's/.*"id":"\([^"]*\)".*/\1/')
query "{
  container {
    from(address: \"$IMAGE\") {
      withMountedCache(path: \"/cache\", cache: \"$cache\") {
        withExec(args: [\"sh\", \"-c\", \"echo $NAME >> /cache/log; cat /cache/log\"]) { stdout }
      }
    }
  }
}" | tr -d ' \n' | sed 's/.*"stdout":"\([^"]*\)".*/\1/'
`

// An SDK entrypoint builds every module with the same SDK code, such as the Go
// SDK building its dispatcher, so its cache volumes are shared across modules.
// The module's own code keeps its volumes.
func (ModuleSuite) TestModuleEntrypointCacheVolumes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	cli := daggerCliFile(t, c)
	entrypointKey := "entrypoint-" + rand.Text()
	processKey := "process-" + rand.Text()
	ctr := goGitBase(t, c)
	for _, name := range []string{"m", "n"} {
		ctr = ctr.
			WithNewFile(name+"/dagger-module.toml", strings.Replace(sourcesModuleManifest, `name = "m"`, fmt.Sprintf("name = %q", name), 1)).
			WithNewFile(name+"/entrypoint/main.dang", fmt.Sprintf(moduleCacheEntrypoint, alpineImage, entrypointKey)).
			WithNewFile(name+"/probe.sh", fmt.Sprintf(moduleCacheProcessScript, processKey)).
			WithFile(name+"/bin/dagger", cli)
	}
	call := func(ctx context.Context, t *testctx.T, args ...string) string {
		t.Helper()
		out, err := ctr.With(daggerCallAt(args[0], args[1:]...)).Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	t.Run("the entrypoint's volumes are shared across modules", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, "m\n", call(ctx, t, "./m", "entrypoint"))
		require.Equal(t, "m\nn\n", call(ctx, t, "./n", "entrypoint"))
	})

	t.Run("the module process's volumes are not", func(ctx context.Context, t *testctx.T) {
		require.Equal(t, `m\n`, strings.TrimSpace(call(ctx, t, "./m", "process")))
		require.Equal(t, `n\n`, strings.TrimSpace(call(ctx, t, "./n", "process")))
	})
}
