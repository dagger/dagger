package core

import (
	"fmt"
	"testing"

	"github.com/dagger/dagger/dagql"
)

// BenchmarkReadHookOfACollection is what a call costs before the cache can
// answer it, on a receiver like the package collection of the Go module: one
// inline object per package, each with the names of its tests and the module,
// its tool and the test inputs, which all the packages hold. The collection's
// `package` is called once per package, so what one call costs per package
// counts squared in a run.
func BenchmarkReadHookOfACollection(b *testing.B) {
	for _, packages := range []int{30, 300} {
		b.Run(fmt.Sprintf("packages=%d", packages), func(b *testing.B) {
			r := newRebindFixture(b)
			r.f.root.Server.(*moduleObjectTestServer).session = NewSchemaBuilderMemo()
			ctx := dagql.ContextWithServer(r.ctx, r.f.dag)

			str := newTypeDefDetachedResult(b, r.f.dag, "bench-string", &TypeDef{Kind: TypeDefKindString})
			listOf := func(name string, elem dagql.ObjectResult[*TypeDef]) dagql.ObjectResult[*TypeDef] {
				return newTypeDefDetachedResult(b, r.f.dag, "bench-"+name+"-list", (&TypeDef{}).WithListOf(
					newTypeDefDetachedResult(b, r.f.dag, "bench-"+name+"-list-def", &ListTypeDef{ElementTypeDef: elem})))
			}
			strs := listOf("string", str)
			ref := func(name string) dagql.ObjectResult[*TypeDef] {
				return newTypeDefDetachedResult(b, r.f.dag, "bench-"+name+"-ref", (&TypeDef{}).WithObjectTypeDef(
					newTypeDefDetachedResult(b, r.f.dag, "bench-"+name+"-ref-def", NewObjectTypeDef(name, "", nil))))
			}
			type field struct {
				name string
				typ  dagql.ObjectResult[*TypeDef]
			}
			object := func(name string, fields ...field) *ObjectTypeDef {
				def := NewObjectTypeDef(name, "", nil)
				for _, field := range fields {
					def.Fields = append(def.Fields, newTypeDefDetachedResult(b, r.f.dag, "bench-"+name+"-"+field.name,
						NewFieldTypeDef(field.name, field.typ, "", nil)))
				}
				return def
			}
			mod := r.f.module(ctx, "golang", moduleOwnershipModuleOpts{git: true, revision: "one", objects: []*ObjectTypeDef{
				object("Tool", field{"version", str}, field{"test", strs}, field{"generate", strs}, field{"build", strs}, field{"mountPath", str}),
				object("Mod", field{"path", str}, field{"includeExtraFiles", strs}, field{"mountPath", str}),
				object("TestInputs"),
				object("ExecutionEnv"),
				object("Tests", field{"names", strs}),
				object("PackageSelection", field{"directory", str}, field{"tests", ref("Tests")}),
				object("Packages", field{"paths", strs}, field{"entries", listOf("selection", ref("PackageSelection"))}),
			}})
			defs := map[string]*ObjectTypeDef{}
			for _, def := range mod.Self().ObjectDefs {
				def := def.Self().AsObject.Value.Self()
				defs[def.OriginalName] = def
				if err := (&ModuleObject{Module: mod, TypeDef: def}).Install(ctx, r.f.dag); err != nil {
					b.Fatal(err)
				}
			}
			publish := func(typ string, fields map[string]any) dagql.AnyResult {
				obj := &ModuleObject{Module: mod, TypeDef: defs[typ], Fields: fields}
				res, err := dagql.NewObjectResultForCall(obj, r.f.dag, moduleObjectTestSyntheticCall("bench-"+typ, obj))
				if err != nil {
					b.Fatal(err)
				}
				return r.publish(res)
			}
			directory := func(name string) dagql.AnyResult {
				dir := &Directory{}
				call := moduleObjectTestSyntheticCall("bench-directory-"+name, dir)
				detached, err := dagql.NewObjectResultForCall(dir, r.f.dag, call)
				if err != nil {
					b.Fatal(err)
				}
				res, err := r.f.cache.GetOrInitCall(r.ctx, r.sess, r.f.dag, &dagql.CallRequest{ResultCall: call}, dagql.ValueFunc(detached))
				if err != nil {
					b.Fatal(err)
				}
				return res
			}

			all := []any{"**"}
			tool := publish("Tool", map[string]any{
				"version": "1.27", "test": all, "generate": all, "build": all, "mountPath": "/src", "downloads": directory("downloads"),
			})
			goMod := publish("Mod", map[string]any{
				"path": ".", "includeExtraFiles": []any{}, "mountPath": "/src", "tool": tool, "buildFlags": []any{}, "goflags": "",
			})
			inputs := publish("TestInputs", map[string]any{
				"source": directory("source"), "testData": directory("test-data"), "configs": directory("configs"), "version": "1.27",
			})
			environment := publish("ExecutionEnv", map[string]any{"path": ".", "key": "", "bindings": []any{}})
			var paths, entries []any
			for i := range packages {
				path := fmt.Sprintf("./pkg/group%d/package%d", i%20, i)
				var names []any
				for j := range 10 {
					names = append(names, fmt.Sprintf("TestPackage%dDoesThing%d", i, j))
				}
				paths = append(paths, path)
				entries = append(entries, map[string]any{"directory": path, "tests": map[string]any{
					"names": names, "directory": path, "module": goMod, "inputs": inputs, "environment": environment,
				}})
			}
			receiver := publish("Packages", map[string]any{
				"paths": paths, "entries": entries, "mountPath": "/src", "tool": tool, "module": goMod,
			})

			hook := &moduleReadHook{fn: &ModuleFunction{
				mod:      mod,
				objDef:   defs["Packages"],
				metadata: &Function{ReturnType: ref("Mod")},
			}}
			req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{
				Kind:     dagql.ResultCallKindField,
				Field:    "package",
				Receiver: &dagql.ResultCallRef{ResultID: resultID(b, receiver)},
			}}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				planned, err := hook.Prepare(ctx, req)
				if err != nil || planned == nil {
					b.Fatalf("the hook made no plan: %v", err)
				}
			}
		})
	}
}
