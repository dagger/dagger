package core

// These tests cover a module invoking functions from its own Dagger API. They
// verify direct GraphQL self-queries and SDK-generated helpers for self-calls.
//
// See also:
// - module_current_module_test.go: `dag.CurrentModule()` introspection.
// - module_runtime_behavior_test.go: general module execution behavior.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

func (ModuleSuite) TestSelfAPICall(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	out, err := moduleFixture(t, c, "go/self-api-call").
		With(daggerQueryAt(".", `{fnA}`)).
		Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"fnA": "hi from b"}`, out)
}

func (ModuleSuite) TestSelfCalls(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	tcs := []struct {
		sdk     string
		fixture string
	}{
		{sdk: "go", fixture: "go/self-calls"},
		{sdk: "dang", fixture: "dang/self-calls"},
	}

	for _, tc := range tcs {
		t.Run(tc.sdk, func(ctx context.Context, t *testctx.T) {
			modGen := moduleFixture(t, c, tc.fixture)

			t.Run("can call with arguments", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerQueryAt(".", `{print(stringArg:"hello")}`)).
					Stdout(ctx)
				require.NoError(t, err)
				require.JSONEq(t, `{"print":"hello\n"}`, out)
			})

			t.Run("can call with optional arguments", func(ctx context.Context, t *testctx.T) {
				out, err := modGen.
					With(daggerQueryAt(".", `{printDefault}`)).
					Stdout(ctx)
				require.NoError(t, err)
				require.JSONEq(t, `{"printDefault":"Hello Self Calls\n"}`, out)
			})

			if tc.sdk == "go" {
				t.Run("can expose exported scalar fields", func(ctx context.Context, t *testctx.T) {
					out, err := modGen.
						With(daggerQueryAt(".", `{message}`)).
						Stdout(ctx)
					require.NoError(t, err)
					require.JSONEq(t, `{"message":"hello from field"}`, out)
				})

				t.Run("can self-call with enum arguments", func(ctx context.Context, t *testctx.T) {
					// The engine exposes enum values in SCREAMING_SNAKE; the
					// self-call schema emitter must match, or the generated
					// self-client sends an unknown wire value and this fails.
					out, err := modGen.
						With(daggerQueryAt(".", `{describeSelf}`)).
						Stdout(ctx)
					require.NoError(t, err)
					require.JSONEq(t, `{"describeSelf":"got green"}`, out)
				})

				t.Run("can self-call through a secondary object type", func(ctx context.Context, t *testctx.T) {
					// The fixture's Box type is installed by the engine as
					// TestBox; the emitter must namespace it the same way or
					// the generated binding queries a type the engine doesn't
					// serve.
					out, err := modGen.
						With(daggerQueryAt(".", `{boxedTag}`)).
						Stdout(ctx)
					require.NoError(t, err)
					require.JSONEq(t, `{"boxedTag":"boxed"}`, out)
				})

				t.Run("can self-call with an object argument", func(ctx context.Context, t *testctx.T) {
					// Object args pass by ID with @expectedType; the emitter
					// must mirror that or the binding takes the wrong
					// parameter type.
					out, err := modGen.
						With(daggerQueryAt(".", `{relabeledTag}`)).
						Stdout(ctx)
					require.NoError(t, err)
					require.JSONEq(t, `{"relabeledTag":"relabeled"}`, out)
				})
			}
		})
	}
}

// A call that waits on itself fails instead of waiting for ever. One session is
// enough: the second call is the first call, so it joins its run, which waits
// for it.
func (ModuleSuite) TestSelfCallThatWaitsOnItsOwnRun(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen := moduleFixture(t, c, "go/self-calls")

	t.Run("through a module function", func(ctx context.Context, t *testctx.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		_, err := modGen.
			With(daggerQueryAt(".", `{loop(tag:"x")}`)).
			Stdout(ctx)
		require.NoError(t, ctx.Err(), "the call failed instead of waiting for ever")
		var execErr *core.ExecError
		require.ErrorAs(t, err, &execErr)
		require.Contains(t, execErr.Stderr, "recursive call detected")
	})

	t.Run("through an exec", func(ctx context.Context, t *testctx.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		out, err := modGen.
			With(daggerQueryAt(".", `{execLoop(tag:"x")}`)).
			Stdout(ctx)
		require.NoError(t, err, "the exec's process gets the failure and ends, so the exec returns what it printed")
		var res struct {
			ExecLoop string `json:"execLoop"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &res))
		// The process's call is the call it runs under, so it fails on the spot.
		// Were it another call, it would run the function again, whose process
		// would call the function a third time, and the reply would carry that
		// call's result.
		var reply struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		// The process printed the reply to serving the module, then this one.
		lines := strings.Split(strings.TrimSpace(res.ExecLoop), "\n")
		require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &reply), "the exec printed %q", res.ExecLoop)
		require.NotEmpty(t, reply.Errors, "the exec printed %q", res.ExecLoop)
		require.Contains(t, reply.Errors[0].Message, "recursive call detected")
	})
}

func (ModuleSuite) TestSelfCallsAsDependency(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen := moduleFixture(t, c, "go/self-calls-as-dep")

	t.Run("can call dependency function that self-calls", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerQueryAt(".", `{viaDep(stringArg:"hello")}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"viaDep":"direct-hello\n"}`, out)
	})

	t.Run("can use object returned by dependency self-call", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerQueryAt(".", `{viaDepContainer(stringArg:"hello")}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"viaDepContainer":"container-hello\n"}`, out)
	})

	t.Run("can self-call from dependency secondary object", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerQueryAt(".", `{viaDepWorker(stringArg:"hello")}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"viaDepWorker":"worker-hello\n"}`, out)
	})
}

func (ModuleSuite) TestSelfCallsAsTransitiveDependency(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen := moduleFixture(t, c, "go/self-calls-transitive")

	t.Run("can call transitive dependency function that self-calls", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.
			With(daggerQueryAt(".", `{viaTransitiveDep(stringArg:"hello")}`)).
			Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"viaTransitiveDep":"transitive-hello\n"}`, out)
	})
}
