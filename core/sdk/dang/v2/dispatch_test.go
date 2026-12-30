package dangv2

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
)

// inBoundedProcess runs the calling test in a process of its own, and reports
// whether this is that process. Work that never ends can't be stopped from
// within, so it is given a time and a heap that kill the process.
func inBoundedProcess(t *testing.T) bool {
	const (
		childEnv = "DANG_TEST_BOUNDED_PROCESS"
		maxTime  = 20 * time.Second
		maxHeap  = 512 << 20
	)
	if os.Getenv(childEnv) == t.Name() {
		started := time.Now()
		go func() {
			for range time.Tick(20 * time.Millisecond) {
				var mem goruntime.MemStats
				goruntime.ReadMemStats(&mem)
				if time.Since(started) > maxTime || mem.HeapAlloc > maxHeap {
					os.Stdout.WriteString("still running after " + time.Since(started).String() + "\n")
					os.Exit(3)
				}
			}
		}()
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), maxTime+10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: "+t.Name())
	return false
}

// Whether a type's objects survive the engine is told from the types of its
// fields, whatever a generic type among them is given and however it uses
// itself. A generic type whose field is a larger instance of itself has no end
// of instances, so looking at each once never finished, in an engine that
// others share.
func TestSurvivesEngine(t *testing.T) {
	if !inBoundedProcess(t) {
		return
	}
	ctx := context.Background()
	const prelude = `
let shout(s: String!): String! { s + "!" }
interface Named { name: String! }
type Cat implements Named { name: String! }
`
	const tree = "type Tree[a] {\n value: a\n more: Tree[[a]] = null\n}\n"
	const link = "type Link[a] {\n value: a\n next: Link[a] = null\n}\n"
	const box = "type Box[a] { value: a }\n"
	const adder = "type Adder { &add(x: Int!): Int! = { x => x } }\n"
	for _, tc := range []struct {
		name string
		body string // Nest's
		want bool
	}{
		{"recursive generic", link + `let held = Link(3)`, true},
		{"recursive generic given a function", link + `let held = Link(&shout)`, false},
		{"growing generic", tree + `let held = Tree(3)`, true},
		{"growing generic given a function", tree + `let held = Tree(&shout)`, false},
		{"growing generic given an object holding a callback", adder + tree + `let held = Tree(Adder)`, false},
		{"growing generic in collections and a record", tree + `let held = [["k": {{t: Tree(3)}}]]`, true},
		{"growing generic given a function, in collections and a record", tree + `let held = [["k": {{t: Tree(&shout)}}]]`, false},
		{"growing by another generic", box + "type Tree[a] {\n value: a\n more: Tree[Box[a]] = null\n}\nlet held = Tree(3)", true},
		{"growing by a record", "type Tree[a] {\n value: a\n more: Tree[{{x: a}}] = null\n}\nlet held = Tree(3)", true},
		{"growing by an object holding a callback", adder + box + "type Tree[a] {\n value: a\n more: Tree[{{x: a, f: Adder}}] = null\n}\nlet held = Tree(3)", false},
		{"two generics growing by each other", "type A[a] {\n value: a\n b: B[[a]] = null\n}\ntype B[a] {\n value: a\n a: A[[a]] = null\n}\nlet held = A(3)", true},
		{"a parameter held only deeper", adder + "type Alt[a, b] {\n value: a\n more: Alt[b, [a]] = null\n}\nlet held: Alt[Int!, Adder!]! = Alt(3)", false},
		{"generic with a list settled by a method", "type Box[a] {\n value: a\n let hooks = []\n add: Box[a]! { hooks += [&shout]; self }\n}\nlet held = Box(3)", false},
		{"growing generic with a callback", "type Tree[a] {\n value: a\n &show(x: Int!): Int! = { x => x }\n more: Tree[[a]] = null\n}\nlet held = Tree(3)", false},
		{"growing generic reading a field", "n: Int! = 1\ntype Tree[a] {\n value: a\n more: Tree[[a]] = null\n plus: Int! { n }\n}\nlet held = Tree(3)", false},

		{"one generic, safe arguments", box + "let one = Box(3)\nlet two = Box(\"x\")\nlet deep = Box(Box(4))", true},
		{"one generic, a function second", box + "let one = Box(3)\nlet two = Box(&shout)", false},
		{"one generic, a function first", box + "let one = Box(&shout)\nlet two = Box(3)", false},
		{"one generic, a function within", box + "let one = Box(3)\nlet deep = Box(Box(&shout))", false},
		{"one generic, an interface second", box + "let one = Box(3)\nlet two: Box[Named!]! = Box(Cat(\"c\"))", false},
		{"a parameter that no field holds", adder + "type Tag[a] {\n n: Int!\n is(x: a): Boolean! { true }\n}\nlet held: Tag[Adder!]! = Tag(1)", true},

		// An extension's methods are on the rebuilt object as its own are.
		{"extended", "n: Int! = 1\n}\nextend type Nest {\n more: Int! { n }\n plus(x: Int!): Int! { n + x }", true},
		{"extended, holding a function", "let held = &shout\n}\nextend type Nest {\n more: Int! { 1 }", false},
		{"holding an extended generic", box + "let held = Box(3)\n}\nextend type Nest {\n more: Int! { held.value }", true},

		// Rebuilt, an object finds its type on the objects around it.
		{"a type given to a generic beside it", "type Inner { x: Int! }\ntype Crate[a] { value: a }\ntype Mid {\n type Box[a] { crate: Crate[a] }\n let held = Box(Crate(Inner(3)))\n}\nlet mid = Mid", true},
		{"a type given to a generic outside its owner", "type Crate[a] { value: a }\ntype Mid {\n type Inner { x: Int! }\n type Box[a] { crate: Crate[a] }\n let held = Box(Crate(Inner(3)))\n}\nlet mid = Mid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			source := prelude + "type Nest {\n" + tc.body + "\n}\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "main.dang"), []byte(source), 0o600))
			env, err := dang.RunDir(ctx, dir, false)
			require.NoError(t, err)
			nest, found, err := env.Lookup(ctx, "Nest")
			require.NoError(t, err)
			require.True(t, found)
			d := &dangDispatcher{bodies: sync.OnceValue(func() map[*dang.Type]dangTypeBody {
				return collectDangTypeBodies(ctx, env, collectDangLocalTypes(env))
			})}
			returned := hm.NonNullType{Type: nest.(*dang.ConstructorFunction).ObjectType}
			require.Equal(t, tc.want, d.survivesEngine(returned))
		})
	}
}
