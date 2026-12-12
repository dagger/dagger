package core

// These tests cover modules authored with the Go SDK. They verify generated Go
// bindings and executing Go module functions.
//
// See also:
// - module_definition_test.go: SDK-neutral module API definition behavior.
// - module_type_test.go: cross-SDK custom type behavior.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type GoSuite struct{}

func TestGo(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(GoSuite{})
}

func (GoSuite) TestSignatures(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/minimal")

	t.Run("func Hello() string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{hello}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"hello":"hello"}`, out)
	})

	t.Run("func Echo(string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echo(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echo":"hello...hello...hello..."}`, out)
	})

	t.Run("func EchoPointer(*string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoPointer(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoPointer":"hello...hello...hello..."}`, out)
	})

	t.Run("func EchoPointerPointer(**string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoPointerPointer(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoPointerPointer":"hello...hello...hello..."}`, out)
	})

	t.Run("func EchoOptional(string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptional(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptional":"hello...hello...hello..."}`, out)
		out, err = modGen.With(daggerQueryAt(".", `{echoOptional}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptional":"default...default...default..."}`, out)
	})

	t.Run("func EchoOptionalPointer(string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptionalPointer(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptionalPointer":"hello...hello...hello..."}`, out)
		out, err = modGen.With(daggerQueryAt(".", `{echoOptionalPointer}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptionalPointer":"default...default...default..."}`, out)
	})

	t.Run("func EchoOptionalSlice([]string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptionalSlice(msg: ["hello", "there"])}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptionalSlice":"hello+there...hello+there...hello+there..."}`, out)
		out, err = modGen.With(daggerQueryAt(".", `{echoOptionalSlice}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptionalSlice":"foobar...foobar...foobar..."}`, out)
	})

	t.Run("func Echoes([]string) []string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoes(msgs: ["hello"])}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoes":["hello...hello...hello..."]}`, out)
	})

	t.Run("func EchoesVariadic(...string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoesVariadic(msgs: ["hello"])}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoesVariadic":"hello...hello...hello..."}`, out)
	})

	t.Run("func HelloContext(context.Context) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{helloContext}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"helloContext":"hello context"}`, out)
	})

	t.Run("func EchoContext(context.Context, string) string", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoContext(msg: "hello")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoContext":"ctx.hello...ctx.hello...ctx.hello..."}`, out)
	})

	t.Run("func HelloStringError() (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{helloStringError}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"helloStringError":"hello i worked"}`, out)
	})

	t.Run("func HelloVoid()", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{helloVoid}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"helloVoid":null}`, out)
	})

	t.Run("func HelloVoidError() error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{helloVoidError}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"helloVoidError":null}`, out)
	})

	t.Run("func EchoOpts(string, string, int) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOpts(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOpts":"hi"}`, out)

		out, err = modGen.With(daggerQueryAt(".", `{echoOpts(msg: "hi", suffix: "!", times: 2)}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOpts":"hi!hi!"}`, out)
	})

	t.Run("func EchoOptsInline(struct{string, string, int}) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptsInline(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInline":"hi"}`, out)

		out, err = modGen.With(daggerQueryAt(".", `{echoOptsInline(msg: "hi", suffix: "!", times: 2)}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInline":"hi!hi!"}`, out)
	})

	t.Run("func EchoOptsInlinePointer(*struct{string, string, int}) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptsInlinePointer(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlinePointer":"hi"}`, out)

		out, err = modGen.With(daggerQueryAt(".", `{echoOptsInlinePointer(msg: "hi", suffix: "!", times: 2)}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlinePointer":"hi!hi!"}`, out)
	})

	t.Run("func EchoOptsInlineCtx(ctx, struct{string, string, int}) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptsInlineCtx(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlineCtx":"hi"}`, out)

		out, err = modGen.With(daggerQueryAt(".", `{echoOptsInlineCtx(msg: "hi", suffix: "!", times: 2)}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlineCtx":"hi!hi!"}`, out)
	})

	t.Run("func EchoOptsInlineTags(struct{string, string, int}) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptsInlineTags(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlineTags":"hi"}`, out)

		out, err = modGen.With(daggerQueryAt(".", `{echoOptsInlineTags(msg: "hi", suffix: "!", times: 2)}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsInlineTags":"hi!hi!"}`, out)
	})

	t.Run("func EchoOptsPragmas(string, string, int) error", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", `{echoOptsPragmas(msg: "hi")}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"echoOptsPragmas":"hi...hi...hi..."}`, out)
	})
}

func (GoSuite) TestSignaturesBuiltinTypes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/builtin-types")

	out, err := modGen.With(daggerQueryAt(".", `{directory{withNewFile(path: "foo", contents: "bar"){id}}}`)).Stdout(ctx)
	require.NoError(t, err)
	dirID := gjson.Get(out, "directory.withNewFile.id").String()

	t.Run("func Read(ctx, Directory) (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", fmt.Sprintf(`{read(dir: "%s")}`, dirID))).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"read":"bar"}`, out)
	})

	t.Run("func ReadPointer(ctx, *core.Directory) (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", fmt.Sprintf(`{readPointer(dir: "%s")}`, dirID))).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"readPointer":"bar"}`, out)
	})

	t.Run("func ReadSlice(ctx, []Directory) (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", fmt.Sprintf(`{readSlice(dir: ["%s"])}`, dirID))).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"readSlice":"bar"}`, out)
	})

	t.Run("func ReadVariadic(ctx, ...Directory) (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", fmt.Sprintf(`{readVariadic(dir: ["%s"])}`, dirID))).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"readVariadic":"bar"}`, out)
	})

	t.Run("func ReadOptional(ctx, Optional[Directory]) (string, error)", func(ctx context.Context, t *testctx.T) {
		out, err := modGen.With(daggerQueryAt(".", fmt.Sprintf(`{readOptional(dir: "%s")}`, dirID))).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"readOptional":"bar"}`, out)
		out, err = modGen.With(daggerQueryAt(".", `{readOptional}`)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, `{"readOptional":""}`, out)
	})
}

func (GoSuite) TestSignaturesUnexported(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	modGen := moduleFixture(t, c, "go/unexported-root-only")

	objs := inspectModuleObjects(ctx, t, modGen)
	require.Equal(t, 1, len(objs.Array()))
	require.Equal(t, "Minimal", objs.Get("0.name").String())

	modGen = moduleFixture(t, c, "go/unexported-return")

	objs = inspectModuleObjects(ctx, t, modGen)
	require.Equal(t, 2, len(objs.Array()))
	require.Equal(t, "Minimal", objs.Get("0.name").String())
	require.Equal(t, "MinimalFoo", objs.Get("1.name").String())

	modGen = moduleFixture(t, c, "go/unexported-field-error")

	_, err := modGen.With(moduleIntrospection).Stderr(ctx)
	require.Error(t, err)
	require.NoError(t, c.Close())
	require.Regexp(t, "cannot code-generate unexported type bar", logs.String())
}

func (GoSuite) TestSignaturesMixMatch(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	modGen := moduleFixture(t, c, "go/mix-match")

	_, err := modGen.With(daggerQueryAt(".", `{hello}`)).Stdout(ctx)
	require.Error(t, err)
	require.NoError(t, c.Close())
	require.Regexp(t, "nested structs are not supported", logs.String())
}

func (GoSuite) TestSignaturesNameConflict(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	modGen := moduleFixture(t, c, "go/name-conflict")

	objs := inspectModuleObjects(ctx, t, modGen)
	require.Equal(t, 4, len(objs.Array()))
	require.Equal(t, "Minimal", objs.Get("0.name").String())
	require.Equal(t, "MinimalFoo", objs.Get("1.name").String())
	require.Equal(t, "MinimalBar", objs.Get("2.name").String())
	require.Equal(t, "MinimalBaz", objs.Get("3.name").String())
}

func (GoSuite) TestDocs(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/minimal")

	obj := inspectModuleObjects(ctx, t, modGen).Get("0")
	require.Equal(t, "Minimal", obj.Get("name").String())

	hello := obj.Get(`functions.#(name="hello")`)
	require.Equal(t, "hello", hello.Get("name").String())
	require.Empty(t, hello.Get("description").String())
	require.Empty(t, hello.Get("args").Array())

	// test the args-based form
	echoOpts := obj.Get(`functions.#(name="echoOpts")`)
	require.Equal(t, "echoOpts", echoOpts.Get("name").String())
	require.Equal(t, "EchoOpts does some opts things", echoOpts.Get("description").String())
	require.Len(t, echoOpts.Get("args").Array(), 3)
	require.Equal(t, "msg", echoOpts.Get("args.0.name").String())
	require.Equal(t, "the message to echo", echoOpts.Get("args.0.description").String())
	require.Equal(t, "suffix", echoOpts.Get("args.1.name").String())
	require.Equal(t, "String to append to the echoed message", echoOpts.Get("args.1.description").String())
	require.Equal(t, "times", echoOpts.Get("args.2.name").String())
	require.Equal(t, "Number of times to repeat the message", echoOpts.Get("args.2.description").String())

	// test the inline struct form
	echoOpts = obj.Get(`functions.#(name="echoOptsInline")`)
	require.Equal(t, "echoOptsInline", echoOpts.Get("name").String())
	require.Equal(t, "EchoOptsInline does some opts things", echoOpts.Get("description").String())
	require.Len(t, echoOpts.Get("args").Array(), 3)
	require.Equal(t, "msg", echoOpts.Get("args.0.name").String())
	require.Equal(t, "the message to echo", echoOpts.Get("args.0.description").String())
	require.Equal(t, "suffix", echoOpts.Get("args.1.name").String())
	require.Equal(t, "String to append to the echoed message", echoOpts.Get("args.1.description").String())
	require.Equal(t, "times", echoOpts.Get("args.2.name").String())
	require.Equal(t, "Number of times to repeat the message", echoOpts.Get("args.2.description").String())

	// test the arg-based form (with pragmas)
	echoOpts = obj.Get(`functions.#(name="echoOptsPragmas")`)
	require.Equal(t, "echoOptsPragmas", echoOpts.Get("name").String())
	require.Len(t, echoOpts.Get("args").Array(), 3)
	require.Equal(t, "msg", echoOpts.Get("args.0.name").String())
	require.Equal(t, "", echoOpts.Get("args.0.defaultValue").String())
	require.Equal(t, "suffix", echoOpts.Get("args.1.name").String())
	require.Equal(t, "String to append to the echoed message", echoOpts.Get("args.1.description").String())
	require.Equal(t, "\"...\"", echoOpts.Get("args.1.defaultValue").String())
	require.Equal(t, "times", echoOpts.Get("args.2.name").String())
	require.Equal(t, "3", echoOpts.Get("args.2.defaultValue").String())
	require.Equal(t, "Number of times to repeat the message", echoOpts.Get("args.2.description").String())
}

func (GoSuite) TestDocsEdgeCases(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/docs-edge-cases")

	obj := inspectModuleObjects(ctx, t, modGen).Get("0")
	require.Equal(t, "Minimal", obj.Get("name").String())
	require.Equal(t, "Minimal is a thing", obj.Get("description").String())

	hello := obj.Get(`functions.#(name="hello")`)
	require.Equal(t, "hello", hello.Get("name").String())
	require.Len(t, hello.Get("args").Array(), 5)
	require.Equal(t, "foo", hello.Get("args.0.name").String())
	require.Equal(t, "", hello.Get("args.0.description").String())
	require.Equal(t, "bar", hello.Get("args.1.name").String())
	require.Equal(t, "", hello.Get("args.1.description").String())
	require.Equal(t, "baz", hello.Get("args.2.name").String())
	require.Equal(t, "hello", hello.Get("args.2.description").String())
	require.Equal(t, "qux", hello.Get("args.3.name").String())
	require.Equal(t, "", hello.Get("args.3.description").String())
	require.Equal(t, "x", hello.Get("args.4.name").String())
	require.Equal(t, "lol", hello.Get("args.4.description").String())

	hello = obj.Get(`functions.#(name="helloMore")`)
	require.Equal(t, "helloMore", hello.Get("name").String())
	require.Len(t, hello.Get("args").Array(), 2)
	require.Equal(t, "foo", hello.Get("args.0.name").String())
	require.Equal(t, "foo here", hello.Get("args.0.description").String())
	require.Equal(t, "bar", hello.Get("args.1.name").String())
	require.Equal(t, "bar here", hello.Get("args.1.description").String())

	hello = obj.Get(`functions.#(name="helloMoreInline")`)
	require.Equal(t, "helloMoreInline", hello.Get("name").String())
	require.Len(t, hello.Get("args").Array(), 2)
	require.Equal(t, "foo", hello.Get("args.0.name").String())
	require.Equal(t, "foo here", hello.Get("args.0.description").String())
	require.Equal(t, "bar", hello.Get("args.1.name").String())
	require.Equal(t, "", hello.Get("args.1.description").String())

	hello = obj.Get(`functions.#(name="helloAgain")`)
	require.Equal(t, "helloAgain", hello.Get("name").String())
	require.Len(t, hello.Get("args").Array(), 3)
	require.Equal(t, "foo", hello.Get("args.0.name").String())
	require.Equal(t, "", hello.Get("args.0.description").String())
	require.Equal(t, "bar", hello.Get("args.1.name").String())
	require.Equal(t, "docs for bar", hello.Get("args.1.description").String())
	require.Equal(t, "baz", hello.Get("args.2.name").String())
	require.Equal(t, "", hello.Get("args.2.description").String())

	hello = obj.Get(`functions.#(name="helloFinal")`)
	require.Equal(t, "helloFinal", hello.Get("name").String())
	require.Len(t, hello.Get("args").Array(), 1)
	require.Equal(t, "foo", hello.Get("args.0.name").String())
	require.Equal(t, "", hello.Get("args.0.description").String())

	require.Len(t, obj.Get(`fields`).Array(), 2)
	prop := obj.Get(`fields.#(name="x")`)
	require.Equal(t, "x", prop.Get("name").String())
	require.Equal(t, "X is this", prop.Get("description").String())
	prop = obj.Get(`fields.#(name="y")`)
	require.Equal(t, "y", prop.Get("name").String())
	require.Equal(t, "", prop.Get("description").String())
}

func (GoSuite) TestPragmaParsing(ctx context.Context, t *testctx.T) {
	// corner cases of pragma parsing

	c := connect(ctx, t)

	// corner cases where a +default pragma has a value that itself has a + in it
	modGen := moduleFixture(t, c, "go/pragma-parsing")

	out, err := modGen.With(daggerCallAt(".", "hello")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, `blah+dagger-ci@dagger.io`, out)
}

func (GoSuite) TestWeirdFields(ctx context.Context, t *testctx.T) {
	// fields whose type spec and AST disagree must still load and resolve

	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/weird-fields")

	out, err := modGen.With(daggerQueryAt(".", `{w, x, y, z}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"w": "-", "x": "-", "y": "-", "z": "-"}`, out)

	for _, name := range []string{"say", "sayOpts"} {
		out, err := modGen.With(daggerQueryAt(".", `{%s(a: "hello", b: "world", c: "!")}`, name)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"%s": "hello world !"}`, name), out)
	}

	for _, name := range []string{"hello", "helloOpts"} {
		out, err := modGen.With(daggerQueryAt(".", `{%s(string: "")}`, name)).Stdout(ctx)
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`{"%s": "hello"}`, name), out)
	}
}

func (GoSuite) TestFieldMustBeNil(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/field-must-be-nil")

	out, err := modGen.With(daggerQueryAt(".", `{isEmpty}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"isEmpty": true}`, out)
}

func (GoSuite) TestPrivateEnumField(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := moduleFixture(t, c, "go/private-enum-field")

	out, err := ctr.With(daggerQueryAt(".", `{publish}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"publish": "registry/repo:latest"}`, out)
}

func (GoSuite) TestJSONField(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/json-field")

	out, err := modGen.With(daggerQueryAt(".", `{config}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"config":"{\"a\":1}"}`, out)
}

// A module cannot add methods to core types, which are aliases of the generated
// core package. Go rejects the extension before the module can load.
func (GoSuite) TestExtendCore(ctx context.Context, t *testctx.T) {
	moreContents := `package dagger

import (
	"context"
)

func (c *Container) Echo(ctx context.Context, msg string) (string, error) {
	return c.WithExec([]string{"echo", msg}).Stdout(ctx)
}
`

	t.Run("in different mod name", func(ctx context.Context, t *testctx.T) {
		var logs safeBuffer
		c := connect(ctx, t, dagger.WithLogOutput(&logs))
		_, err := moduleFixture(t, c, "go/pragma-parsing").
			WithoutFile("/work/.gitignore"). // Remove .gitignore so we can override files inside internal/dagger without ignoring them.
			WithNewFile("/work/internal/dagger/more.go", moreContents).
			With(daggerQueryAt(".", `{container{from(address:"`+alpineImage+`"){echo(msg:"echo!"){stdout}}}}`)).
			Sync(ctx)
		require.Error(t, err)
		require.NoError(t, c.Close())
		t.Log(logs.String())

		require.Contains(t, logs.String(), "cannot define new methods on non-local type Container")
	})

	t.Run("in same mod name", func(ctx context.Context, t *testctx.T) {
		var logs safeBuffer
		c := connect(ctx, t, dagger.WithLogOutput(&logs))
		_, err := moduleFixture(t, c, "go/extend-core-container").
			WithoutFile("/work/.gitignore"). // Remove .gitignore so we can override files inside internal/dagger without ignoring them.
			WithNewFile("/work/internal/dagger/more.go", moreContents).
			With(daggerQueryAt(".", `{container{from(address:"`+alpineImage+`"){echo(msg:"echo!"){stdout}}}}`)).
			Sync(ctx)
		require.Error(t, err)
		require.NoError(t, c.Close())
		t.Log(logs.String())
		require.Contains(t, logs.String(), "cannot define new methods on non-local type Container")
	})
}

// A main object takes the module's name, so it is not namespaced and would
// clash with a core type of the same name. Such a module is refused.
func (GoSuite) TestMainObjectNamedAfterCoreType(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	_, err := moduleFixture(t, c, "go/core-type-named-directory").
		With(daggerCall("text")).
		Stdout(ctx)
	requireErrOut(t, err, `type "Directory" is already defined by module "daggercore"`)
}

func (GoSuite) TestBadCtx(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	_, err := moduleFixture(t, c, "go/bad-ctx").
		With(daggerQueryAt(".", `{echo}`)).
		Sync(ctx)
	require.Error(t, err)
	require.NoError(t, c.Close())
	t.Log(logs.String())
	require.Regexp(t, "unexpected context type", logs.String())
}

func (GoSuite) TestWithOtherModuleTypes(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := goGitBase(t, c).
		With(withModuleFixture(t, c, ".", "go/other-module-types")).
		WithWorkdir("/work/test")

	t.Run("return as other module object", func(ctx context.Context, t *testctx.T) {
		t.Run("direct", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.
				With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "return-direct.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q function %q cannot return external type from dependency module %q",
				"Test", "Fn", "dep",
			))
		})

		t.Run("list", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.
				With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "return-list.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q function %q cannot return external type from dependency module %q",
				"Test", "Fn", "dep",
			))
		})
	})

	t.Run("arg as other module object", func(ctx context.Context, t *testctx.T) {
		t.Run("direct", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "arg-direct.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q function %q arg %q cannot reference external type from dependency module %q",
				"Test", "Fn", "obj", "dep",
			))
		})

		t.Run("list", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "arg-list.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q function %q arg %q cannot reference external type from dependency module %q",
				"Test", "Fn", "obj", "dep",
			))
		})
	})

	t.Run("field as other module object", func(ctx context.Context, t *testctx.T) {
		t.Run("direct", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.
				With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "field-direct.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q field %q cannot reference external type from dependency module %q",
				"Obj", "Foo", "dep",
			))
		})

		t.Run("list", func(ctx context.Context, t *testctx.T) {
			_, err := ctr.
				With(withTestdataFile(t, c, "main.go", "modules", "go", "other-module-types", "cases", "field-list.go")).
				With(daggerFunctions("-m", ".")).
				Stdout(ctx)
			require.Error(t, err)
			requireErrOut(t, err, fmt.Sprintf(
				"object %q field %q cannot reference external type from dependency module %q",
				"Obj", "Foo", "dep",
			))
		})
	})
}

func (GoSuite) TestUseDaggerTypesDirect(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	modGen := moduleFixture(t, c, "go/use-dagger-types-direct")

	out, err := modGen.With(daggerQueryAt(".", `{directory{id}}`)).Stdout(ctx)
	require.NoError(t, err)
	dirID := gjson.Get(out, "directory.id").String()

	out, err = modGen.With(daggerQueryAt(".", `{foo(dir: "%s"){file(path: "foo"){contents}}}`, dirID)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"foo":{"file":{"contents": "xxx"}}}`, out)

	out, err = modGen.With(daggerQueryAt(".", `{bar(dir: "%s"){file(path: "bar"){contents}}}`, dirID)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"bar":{"file":{"contents": "yyy"}}}`, out)
}

func (GoSuite) TestUtilsPkg(ctx context.Context, t *testctx.T) {
	var logs safeBuffer
	c := connect(ctx, t, dagger.WithLogOutput(&logs))

	modGen := moduleFixture(t, c, "go/utils-pkg")

	out, err := modGen.With(daggerQueryAt(".", `{hello}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"hello":"hello world"}`, out)
}

func (GoSuite) TestNameCase(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := goGitBase(t, c).
		With(withModuleFixture(t, c, "/toplevel", "go/name-case")).
		WithWorkdir("/toplevel/ssh")
	out, err := ctr.With(daggerQueryAt(".", `{sayHello}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"sayHello":"hello!"}`, out)

	ctr = ctr.
		WithWorkdir("/toplevel")
	out, err = ctr.With(daggerQueryAt(".", `{sayHello}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"sayHello":"hello!"}`, out)
}

func (GoSuite) TestEmbedded(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	ctr := goGitBase(t, c).
		With(withModuleFixture(t, c, "/playground", "go/embedded")).
		WithWorkdir("/playground")

	out, err := ctr.With(daggerQueryAt(".", `{sayHello, directory{entries}}`)).Stdout(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"sayHello":"hello!", "directory":{"entries": []}}`, out)
}

func (GoSuite) TestContainerDefaultValue(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	modGen := moduleFixture(t, c, "go/container-default-value")

	out, err := modGen.With(daggerCallAt(".", "test-with-default-container")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "3.19") // Alpine version contains a dot like "3.19.0"

	// Test that we can override the default
	out2, err := modGen.With(daggerCallAt(".", "test-with-default-container", "--ctr=alpine:3.18")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out2, "3.18")
}

// A module whose go.mod still has the replaces earlier Go SDKs wrote, pinning
// OpenTelemetry's log modules to v0.16.0, builds: codegen drops them. Kept,
// they would make an import cycle with otel v1.47's internal/global.
func (GoSuite) TestStaleOTelLogReplaces(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	out, err := moduleFixture(t, c, "go/stale-otel-replaces").With(daggerCall("hello")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "hello", strings.TrimSpace(out))
}

// Go SDK module builds use a GOPROXY that retries proxy.golang.org and then
// the origin, unless the engine (or the container itself) sets GOPROXY.
func (GoSuite) TestGoProxyDefault(ctx context.Context, t *testctx.T) {
	const fallback = "https://proxy.golang.org|https://proxy.golang.org/|direct"

	t.Run("module build without an engine setting", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		out, err := moduleFixture(t, c, "go/goproxy").With(daggerCall("value")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, fallback, strings.TrimSpace(out))
	})

	t.Run("module build with an engine setting", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		const engineSetting = "https://proxy.golang.org"
		devEngine := devEngineContainerAsService(devEngineContainer(c, func(ctr *core.Container) *core.Container {
			return ctr.WithEnvVariable("_DAGGER_ENGINE_SYSTEMENV_GOPROXY", engineSetting)
		}))
		endpoint, err := devEngine.Endpoint(ctx, core.ServiceEndpointOpts{Port: 1234, Scheme: "tcp"})
		require.NoError(t, err)
		out, err := moduleFixture(t, c, "go/goproxy").
			WithServiceBinding("dev-engine", devEngine).
			WithEnvVariable("_EXPERIMENTAL_DAGGER_RUNNER_HOST", endpoint).
			WithExec([]string{"dagger", "call", "value"}, core.ContainerWithExecOpts{DisableDaggerInDagger: true}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, engineSetting, strings.TrimSpace(out))
	})

	// A container's own GOPROXY, even an empty one, wins over the fallback.
	for _, tc := range []struct {
		name string
		with string
		want string
	}{
		{name: "container without a setting", want: "fallback"},
		{name: "container setting", with: `withEnvVariable(name: "GOPROXY", value: "mine") {`, want: "mine"},
		{name: "empty container setting", with: `withEnvVariable(name: "GOPROXY", value: "") {`, want: ""},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)
			closing := ""
			if tc.with != "" {
				closing = "}"
			}
			query := fmt.Sprintf(`{ container { from(address: %q) { %s
				__withSystemEnvVariable(name: "GOPROXY", default: "fallback") {
					withExec(args: ["sh", "-c", "echo \"${GOPROXY-unset}\""]) { stdout }
				} %s } } }`, alpineImage, tc.with, closing)
			var result json.RawMessage
			require.NoError(t, c.Do(ctx, &dagger.Request{Query: query}, &dagger.Response{Data: &result}))
			path := "container.from."
			if tc.with != "" {
				path += "withEnvVariable."
			}
			stdout := gjson.GetBytes(result, path+"__withSystemEnvVariable.withExec.stdout")
			require.True(t, stdout.Exists(), string(result))
			require.Equal(t, tc.want, strings.TrimSpace(stdout.String()))
		})
	}
}

// A fresh engine takes what a Go module load needs from its image's entries:
// its first load of a small module runs none of the calls that made them. It
// doesn't install git and SSH for the Go SDK's container, build a tool such
// as gobuild's, or download a dependency into the module cache; it only
// compiles the module's own packages.
func (GoSuite) TestBuiltinSDKFromImageEntries(ctx context.Context, t *testctx.T) {
	outer := connect(ctx, t)
	logs := core.NewQuery(outer).CacheVolume("go-sdk-image-entries-log-" + rand.Text())
	engine := devEngineContainerAsService(devEngineContainerWithStateKey(outer, "go-sdk-image-entries-"+rand.Text(), func(ctr *core.Container) *core.Container {
		// The engine's own log, on a volume the test reads.
		return ctr.WithMountedCache("/log", logs).
			WithEntrypoint([]string{"sh", "-c", `exec /usr/local/bin/dagger-entrypoint.sh "$@" 2>>/log/engine.log`, "dagger-engine"})
	}))
	tunnel, err := core.NewQuery(outer).Host().Tunnel(engine).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = tunnel.Stop(ctx, core.ServiceStopOpts{Kill: true})
		_, _ = engine.Stop(ctx)
	})
	endpoint, err := tunnel.Endpoint(ctx, core.ServiceEndpointOpts{Scheme: "tcp"})
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dagger.json"), []byte(`{"name":"probe","engineVersion":"latest","sdk":{"source":"go"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\ntype Probe struct{}\n\nfunc (m *Probe) Hello() string { return \"hello\" }\n"), 0o644))
	c, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithWorkdir(dir), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, core.NewQuery(c).ModuleSource(".").AsModule().Serve(ctx))
	var res struct{ Probe struct{ Hello string } }
	require.NoError(t, c.Do(ctx, &dagger.Request{Query: `{probe{hello}}`}, &dagger.Response{Data: &res}))
	require.Equal(t, "hello", res.Probe.Hello)

	log, err := core.NewQuery(outer).Container().From(alpineImage).WithMountedCache("/log", logs).
		WithEnvVariable("READ", rand.Text()).
		WithExec([]string{"cat", "/log/engine.log"}).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, log, `msg="starting container"`, "the log records the load's containers")
	var made []string
	for _, line := range strings.Split(log, "\n") {
		if !strings.Contains(line, `msg="starting container"`) {
			continue
		}
		if strings.Contains(line, `args="[/.init apk add`) || // the Go SDK's container
			strings.Contains(line, `args="[go build -o `) || // a tool
			strings.Contains(line, `mkdir -p '/gobuild/modcache/`) { // a dependency's download into its module@version directory
			made = append(made, line)
		}
	}
	require.Empty(t, made, "the load made again what the image's entries hold")
}
