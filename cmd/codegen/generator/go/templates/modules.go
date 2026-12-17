package templates

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/dagger/dagger/cmd/codegen/generator"
	"github.com/dagger/dagger/cmd/codegen/introspection"
	. "github.com/dave/jennifer/jen" //nolint:staticcheck
	"github.com/iancoleman/strcase"
	"golang.org/x/tools/go/packages"
)

const (
	daggerGenFilename     = "dagger.gen.go"
	contextTypename       = "context.Context"
	constructorFuncName   = "New"
	daggerObjectIfaceName = "DaggerObject"
)

func (funcs goTemplateFuncs) isModuleCode() bool {
	return funcs.cfg.ModuleConfig != nil && funcs.cfg.ModuleConfig.ModuleName != ""
}

func (funcs goTemplateFuncs) isStandaloneClient() bool {
	return funcs.cfg.ClientConfig != nil
}

// isCoreLibrary is true when generating the dagger.io/dagger library itself
// (sdk/go), as opposed to module code or a standalone client. In this mode,
// the generated API bindings live in their own "core" package rather than
// alongside the hand-written Client/Connect (see sdk/go/core), to avoid an
// import cycle between the two.
func (funcs goTemplateFuncs) isCoreLibrary() bool {
	return !funcs.isModuleCode() && !funcs.isStandaloneClient()
}

// coreConstructorName returns the Go function name for a top-level Query
// field in the core library package. Query field names frequently match
// their own return type's name (e.g. "container" -> Container, returning
// *Container), which works fine as a free function in a separate package
// (see sdk/go/dag), but would redeclare the type if placed in the same
// package as the generated types. In that case, prefix the function with
// "New" instead.
func (funcs goTemplateFuncs) coreConstructorName(f introspection.Field) string {
	name := funcs.formatName(f.Name)
	if funcs.schema.Types.Get(name) != nil {
		return "New" + name
	}
	return name
}

// isCoreType reports whether name belongs to the core (non-dependency)
// schema — the base engine API, plus this module's own types. Used when
// generating dependency-contributed bindings: a dependency's schema slice
// can incidentally include core types it merely references (e.g. as a
// return type), which are already aliased by dagger.gen.go and must not be
// aliased again.
func (funcs goTemplateFuncs) isCoreType(name string) bool {
	depNames := funcs.fullSchema.DependencyNames()
	coreSchema := funcs.fullSchema.Exclude(depNames...)
	return coreSchema.Types.Get(name) != nil
}

// hasNonCoreTypes reports whether a dependency alias file would have
// anything to alias: either a brand new type of its own, or (via Query,
// always a core type) an options struct for one of the top-level functions
// it contributes. Used to skip generating an empty file, which would
// otherwise leave an unused "core" import, for dependencies that only add
// methods to existing core types without contributing anything callers
// reference by name.
func (funcs goTemplateFuncs) hasNonCoreTypes(types []*introspection.Type) bool {
	for _, t := range types {
		if !funcs.isCoreType(t.Name) {
			return true
		}
		if t.Name == "Query" {
			for _, f := range t.Fields {
				if funcs.hasOptionals(f.Args) {
					return true
				}
			}
		}
	}
	return false
}

func (funcs goTemplateFuncs) Dependencies() []generator.ModuleSourceDependency {
	return funcs.cfg.ClientConfig.ModuleDependencies
}

func (funcs goTemplateFuncs) HasLocalDependencies() bool {
	for _, dep := range funcs.cfg.ClientConfig.ModuleDependencies {
		if dep.Kind == "LOCAL_SOURCE" {
			return true
		}
	}

	return false
}

func (funcs goTemplateFuncs) moduleRelPath(path string) string {
	return ModuleRelPath(funcs.cfg, "internal/dagger")(path)
}

// ModuleRelPath returns the ModuleRelPath template function for a file
// generated into fileDir, a directory relative to the module root. Source
// map paths are relative to the module's context directory, so the result
// climbs out of fileDir, then from the module root to the context directory.
func ModuleRelPath(cfg generator.Config, fileDir string) func(string) string {
	toModuleRoot, err := filepath.Rel(fileDir, ".")
	if err != nil {
		panic(fmt.Sprintf("generated file directory %q must be relative to the module root: %v", fileDir, err))
	}

	moduleParentPath := ""
	if cfg.ModuleConfig != nil {
		moduleParentPath = cfg.ModuleConfig.ModuleParentPath
	}

	return func(path string) string {
		if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
			return path
		}
		return filepath.Join(
			// path from the generated file's directory to the module root
			toModuleRoot,
			// path from the module root to the context directory
			moduleParentPath,
			// path from the context directory to the desired path
			path,
		)
	}
}

func (funcs goTemplateFuncs) getTypes(ps *parseState, strict bool) ([]types.Type, error) {
	ps.objs = []types.Object{}

	pkgScope := funcs.modulePkg.Types.Scope()

	for _, name := range pkgScope.Names() {
		obj := pkgScope.Lookup(name)
		if obj == nil {
			return nil, fmt.Errorf("%q should exist in scope, but doesn't", name)
		}
		ps.objs = append(ps.objs, obj)
	}

	tps := []types.Type{}
	for _, obj := range ps.objs {
		// ignore any private definitions, they may be part of the runtime itself
		// e.g. marshalCtx
		if !obj.Exported() {
			continue
		}

		// check if this is the constructor func, save it for later if so
		if ok := ps.checkConstructor(obj); ok {
			continue
		}

		// check if this is the DaggerObject interface
		if ok, err := ps.checkDaggerObjectIface(obj); err != nil {
			return nil, err
		} else if ok {
			continue
		}

		if ps.checkMainModuleObject(obj) || ps.isDaggerGenerated(obj) {
			tps = append(tps, obj.Type())
		}
	}

	if ps.daggerObjectIfaceType == nil && strict {
		return nil, fmt.Errorf("cannot find default codegen %s interface in:\n[%s]", daggerObjectIfaceName, strings.Join(pkgScope.Names(), ", "))
	}

	return tps, nil
}

/*
moduleMainSrc generates the source code of the main func for Dagger Module code using the Go SDK.

The overall idea is that users just need to create a struct with the same name as their Module and then
add methods to that struct to implement their Module. Methods on that struct become Functions.

They are also free to return custom objects from Functions, which themselves may have methods that become
Functions too. However, only the "top-level" Module struct's Functions will be directly invocable.

This is essentially just the GraphQL execution model.

The implementation works by parsing the user's code and generating a main func that reads function call inputs
from the Engine, calls the relevant function and returns the result. The generated code is mostly a giant switch/case
on the object+function name, with each case doing json deserialization of the input arguments and calling the actual
Go function.
*/
func (funcs goTemplateFuncs) moduleMainSrc() (string, error) {
	objFunctionCases := map[string][]Code{}

	createMod := Qual("dag", "Module").Call()
	implementationCode := Empty()

	err := funcs.visitTypes(
		true,
		&visitorFuncs{
			RootVisitor: func(pkgDoc string) error {
				if pkgDoc != "" {
					createMod = dotLine(createMod, "WithDescription").Call(Lit(pkgDoc))
				}
				return nil
			},
			StructVisitor: func(ps *parseState, named *types.Named, obj *types.TypeName, objTypeSpec *parsedObjectType, strct *types.Struct) error {
				if err := ps.fillObjectFunctionCases(named, objFunctionCases); err != nil {
					// errors indicate an internal problem rather than something w/ user code, so error instead
					return fmt.Errorf("failed to generate function cases for %s: %w", obj.Name(), err)
				}

				// Add the object to the module
				implCode, err := objTypeSpec.ImplementationCode()
				if err != nil {
					return fmt.Errorf("failed to generate json method code for %s: %w", obj.Name(), err)
				}
				implementationCode.Add(implCode).Line()

				objTypeDefCode, err := objTypeSpec.TypeDefCode()
				if err != nil {
					return fmt.Errorf("failed to generate type def code for %s: %w", obj.Name(), err)
				}
				createMod = dotLine(createMod, "WithObject").Call(Add(Line(), objTypeDefCode))

				return nil
			},
			IfaceVisitor: func(ps *parseState, named *types.Named, obj *types.TypeName, ifaceTypeSpec *parsedIfaceType, iface *types.Interface) error {
				// Add the iface to the module
				implCode, err := ifaceTypeSpec.ImplementationCode()
				if err != nil {
					return fmt.Errorf("failed to generate concrete struct code for %s: %w", obj.Name(), err)
				}
				implementationCode.Add(implCode).Line()

				ifaceTypeDefCode, err := ifaceTypeSpec.TypeDefCode()
				if err != nil {
					return fmt.Errorf("failed to generate type def code for %s: %w", obj.Name(), err)
				}
				createMod = dotLine(createMod, "WithInterface").Call(Add(Line(), ifaceTypeDefCode))

				return nil
			},
			EnumVisitor: func(ps *parseState, named *types.Named, obj *types.TypeName, enumTypeSpec *parsedEnumType, enum *types.Basic) error {
				// Add the enum to the module
				implCode, err := enumTypeSpec.ImplementationCode()
				if err != nil {
					return fmt.Errorf("failed to generate enum code for %s: %w", obj.Name(), err)
				}
				implementationCode.Add(implCode).Line()

				enumTypeDefCode, err := enumTypeSpec.TypeDefCode()
				if err != nil {
					return fmt.Errorf("failed to generate type def code for %s: %w", obj.Name(), err)
				}
				createMod = dotLine(createMod, "WithEnum").Call(Add(Line(), enumTypeDefCode))

				return nil
			},
		},
	)
	if err != nil {
		if errors.Is(err, errEmptyCode) {
			return `func main() { panic("no code yet") }`, nil
		}
		return "", err
	}

	var out []string
	out = append(out,
		fmt.Sprintf("%#v", implementationCode),
		mainSrc(funcs.CheckVersionCompatibility),
		invokeSrc(objFunctionCases, createMod),
	)
	return strings.Join(out, "\n"), nil
}

const (
	parentJSONVar  = "parentJSON"
	parentNameVar  = "parentName"
	fnNameVar      = "fnName"
	inputArgsVar   = "inputArgs"
	invokeFuncName = "invoke"
)

// mainSrc returns the static part of the generated code. It calls out to the
// "invoke" func, which is the mostly dynamically generated code that actually
// calls the user's functions.
func mainSrc(checkVersionCompatibility func(string) bool) string {
	// Ensure compatibility with modules that predate Void return value handling
	voidRet := `err`
	if !checkVersionCompatibility("v0.12.0") {
		voidRet = `_, err`
	}

	dispatch := `func dispatch(ctx context.Context) (rerr error) {
	ctx = telemetry.InitEmbedded(ctx, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceNameKey.String("dagger-go-sdk"),
		// TODO version?
	))
	defer telemetry.Close()

	// A lot of the "work" actually happens when we're marshalling the return
	// value, which entails getting object IDs, which happens in MarshalJSON,
	// which has no ctx argument, so we use this lovely global variable.
	setMarshalContext(ctx)

	fnCall := dag.CurrentFunctionCall()
	defer func() {
		if rerr != nil {
			if ` + voidRet + ` := fnCall.ReturnError(ctx, convertError(rerr)); err != nil {
				fmt.Println("failed to return error:", err, "\noriginal error:", rerr)
			}
		}
	}()

	parentName, fnName, parentJson, inputArgs, err := fnCall.DispatchInputs(ctx)
	if err != nil {
		return fmt.Errorf("get fn call: %w", err)
	}

	result, err := invoke(ctx, parentJson, parentName, fnName, inputArgs)
	if err != nil {
		return err
	}
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	if ` + voidRet + ` := fnCall.ReturnValue(ctx, dagger.JSON(resultBytes)); err != nil {
		return fmt.Errorf("store return value: %w", err)
	}
	return nil
}`

	return `func main() {
	ctx := context.Background()

	// Direct slog to the new stderr. This is only for dev time debugging, and
	// runtime errors/warnings.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))

	if err := dispatch(ctx); err != nil {
		os.Exit(2)
	}
}

func convertError(rerr error) *dagger.Error {
	if gqlErr := findSingleGQLError(rerr); gqlErr != nil {
		dagErr := dag.Error(gqlErr.Message)
		if gqlErr.Extensions != nil {
			keys := make([]string, 0, len(gqlErr.Extensions))
			for k := range gqlErr.Extensions {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				val, err := json.Marshal(gqlErr.Extensions[k])
				if err != nil {
					fmt.Println("failed to marshal error value:", err)
				}
				dagErr = dagErr.WithValue(k, dagger.JSON(val))
			}
		}
		return dagErr
	}
	return dag.Error(rerr.Error())
}

func findSingleGQLError(rerr error) *gqlerror.Error {
	switch x := rerr.(type) {
	case *gqlerror.Error:
		return x
	case interface{ Unwrap() []error }:
		return nil
	case interface{ Unwrap() error }:
		return findSingleGQLError(x.Unwrap())
	default:
		return nil
	}
}
` + dispatch
}

func dotLine(a *Statement, id string) *Statement {
	return a.Op(".").Line().Id(id)
}

// the source code of the invoke func, which is the mostly dynamically generated code that actually calls the user's functions
func invokeSrc(objFunctionCases map[string][]Code, createMod Code) string {
	// each `case` statement for every object name, which makes up the body of the invoke func
	objNames := []string{}
	for objName := range objFunctionCases {
		objNames = append(objNames, objName)
	}
	slices.Sort(objNames)
	objCases := []Code{}
	for _, objName := range objNames {
		functionCases := objFunctionCases[objName]
		objCases = append(objCases, Case(Lit(objName)).Block(Switch(Id(fnNameVar)).Block(functionCases...)))
	}
	// when the object name is empty, return the module definition
	objCases = append(objCases, Case(Lit("")).Block(
		Return(createMod, Nil()),
	))
	// default case (return error)
	objCases = append(objCases, Default().Block(
		Return(Nil(), Qual("fmt", "Errorf").Call(Lit("unknown object %s"), Id(parentNameVar))),
	))
	objSwitch := Switch(Id(parentNameVar)).Block(objCases...)

	// func invoke(
	invokeFunc := Func().Id(invokeFuncName).Params(
		// ctx context.Context,
		Id("ctx").Qual("context", "Context"),
		// parentJSON []byte,
		Id(parentJSONVar).Index().Byte(),
		// parentName string,
		Id(parentNameVar).String(),
		// fnName string,
		Id(fnNameVar).String(),
		// inputArgs map[string][]byte,
		Id(inputArgsVar).Map(String()).Index().Byte(),
	).Params(
		// ) (_ any,
		Id("_").Id("any"),
		// err error)
		Id("err").Error(),
	).Block(
		// suppress warning if `inputArgs` is unused
		Id("_").Op("=").Id(inputArgsVar),
		objSwitch,
	)

	return fmt.Sprintf("%#v", invokeFunc)
}

// TODO: use jennifer for generating this magical typedef
func (ps *parseState) renderNameOrStruct(t types.Type) string {
	if alias, ok := t.(*types.Alias); ok {
		return ps.renderNameOrStruct(alias.Rhs())
	}
	if ptr, ok := t.(*types.Pointer); ok {
		return "*" + ps.renderNameOrStruct(ptr.Elem())
	}
	if sl, ok := t.(*types.Slice); ok {
		return "[]" + ps.renderNameOrStruct(sl.Elem())
	}
	if st, ok := t.(*types.Struct); ok {
		result := "struct {\n"
		for i := range st.NumFields() {
			if !st.Field(i).Embedded() {
				result += st.Field(i).Name() + " "
			}
			result += ps.renderNameOrStruct(st.Field(i).Type())
			if tag := st.Tag(i); tag != "" {
				result += " `" + tag + "`"
			}
			result += "\n"
		}
		result += "}"
		return result
	}
	if named, ok := t.(*types.Named); ok {
		if isClientObject(named.Obj()) {
			return "daggercore." + named.Obj().Name()
		}
		if _, ok := named.Underlying().(*types.Interface); ok {
			if ps.isDaggerGenerated(named.Obj()) {
				// Generated types are always referenced through the
				// internal/dagger package alias ("dagger"), regardless of
				// which file (dagger.gen.go or, for the real bindings,
				// internal/dagger/core/core.gen.go) actually declares them.
				return "*dagger." + named.Obj().Name() + "Client"
			}
			return "*" + formatIfaceImplName(named.Obj().Name())
		}

		// Assume local
		//
		// TODO: this isn't always true - we likely want to support returning
		// types from other packages as well. However, this is tricky - how
		// should we handle returning *time.Time? We should probably convert
		// this to a graphql type that all langs can convert to their native
		// representation.
		base := named.Obj().Name()
		if ps.isDaggerGenerated(named.Obj()) {
			base = "dagger." + base
		}
		if typeArgs := named.TypeArgs(); typeArgs.Len() > 0 {
			base += "["
			for i := range typeArgs.Len() {
				if i > 0 {
					base += ", "
				}
				base += ps.renderNameOrStruct(typeArgs.At(i))
			}
			base += "]"
		}
		return base
	}
	if basic, ok := t.(*types.Basic); ok {
		if basic.Kind() == types.Invalid {
			return "any"
		}
	}
	// HACK(vito): this is passed to Id(), which is a bit weird, but works
	return t.String()
}

func checkErrStatement(label string) *Statement {
	return If(Err().Op("!=").Nil()).Block(
		// panic(fmt.Errorf("%s: %w", label, Err())
		Id("panic").Call(Qual("fmt", "Errorf").Call(Lit("%s: %w"), Lit(label), Err())),
	)
}

func (ps *parseState) checkMainModuleObject(obj types.Object) bool {
	if !ps.isMainModuleObject(obj.Name()) {
		return false
	}
	ps.mainModuleObject = obj
	return true
}

func (ps *parseState) checkConstructor(obj types.Object) bool {
	fn, isFn := obj.(*types.Func)
	if !isFn {
		return false
	}
	if fn.Name() != constructorFuncName {
		return false
	}

	ps.constructor = fn
	return true
}

func (ps *parseState) checkDaggerObjectIface(obj types.Object) (bool, error) {
	if obj.Name() != daggerObjectIfaceName {
		return false, nil
	}

	objType := dealias(obj.Type())
	named, isNamed := objType.(*types.Named)
	if !isNamed {
		return false, fmt.Errorf("expected %s to be a named interface, but got %T (%s)", daggerObjectIfaceName, obj.Type(), obj.Type().String())
	}
	iface, isIface := named.Underlying().(*types.Interface)
	if !isIface {
		return false, fmt.Errorf("expected %s to be %T, but got %T (%s)", daggerObjectIfaceName, &types.Interface{}, named.Underlying(), named.Underlying().String())
	}

	ps.daggerObjectIfaceType = iface
	return true, nil
}

// fillObjectFunctionCases recursively fills out the `cases` map with entries for object name -> `case` statement blocks
// for each function in that object
func (ps *parseState) fillObjectFunctionCases(type_ types.Type, cases map[string][]Code) error {
	var objName string
	switch x := type_.(type) {
	case *types.Pointer:
		return ps.fillObjectFunctionCases(x.Elem(), cases)
	case *types.Named:
		objName = x.Obj().Name()
	default:
		return nil
	}

	if existingCases := cases[objName]; len(existingCases) > 0 {
		// handles recursive types, e.g. objects with chainable methods that return themselves
		return nil
	}

	hasConstructor := ps.isMainModuleObject(objName) && ps.constructor != nil

	methods := ps.methods[objName]
	if len(methods) == 0 && !hasConstructor {
		return nil
	}

	// Sort methods alphabetically to ensure deterministic codegen output
	sort.Slice(methods, func(i, j int) bool {
		return methods[i].fn.Name() < methods[j].fn.Name()
	})

	for _, method := range methods {
		fnName, sig := method.fn.Name(), method.fn.Type().(*types.Signature)
		if err := ps.fillObjectFunctionCase(objName, fnName, fnName, sig, method.paramSpecs, cases); err != nil {
			return err
		}
	}

	// main module object constructor case
	if hasConstructor {
		sig, ok := ps.constructor.Type().(*types.Signature)
		if !ok {
			return fmt.Errorf("expected %s to be a function, got %T", constructorFuncName, ps.constructor.Type())
		}
		paramSpecs, err := ps.parseParamSpecs(nil, ps.constructor)
		if err != nil {
			return fmt.Errorf("failed to parse %s function: %w", constructorFuncName, err)
		}

		// Validate the constructor returns the main module object (further general validation happens in fillObjectFunctionCase)
		results := sig.Results()
		if results.Len() == 0 {
			return fmt.Errorf("%s must return a value", constructorFuncName)
		}
		resultType := results.At(0).Type()
		if ptrType, ok := resultType.(*types.Pointer); ok {
			resultType = ptrType.Elem()
		}
		resultType = dealias(resultType)
		namedType, ok := resultType.(*types.Named)
		if !ok {
			return fmt.Errorf("%s must return the main module object %q", constructorFuncName, objName)
		}
		if namedType.Obj().Name() != objName {
			return fmt.Errorf("%s must return the main module object %q", constructorFuncName, objName)
		}

		if err := ps.fillObjectFunctionCase(objName, ps.constructor.Name(), "", sig, paramSpecs, cases); err != nil {
			return err
		}
	}

	// default case (return error)
	cases[objName] = append(cases[objName], Default().Block(
		Return(Nil(), Qual("fmt", "Errorf").Call(Lit("unknown function %s"), Id(fnNameVar))),
	))

	return nil
}

func (ps *parseState) fillObjectFunctionCase(
	objName string,
	fnName string,
	caseName string, // separate from fnName to handle constructor where the caseName is empty string
	sig *types.Signature,
	paramSpecs []paramSpec,
	cases map[string][]Code,
) error {
	statements := []Code{}

	parentVarName := "parent"
	statements = append(statements,
		Var().Id(parentVarName).Id(objName),
		Err().Op("=").Qual("json", "Unmarshal").Call(Id(parentJSONVar), Op("&").Id(parentVarName)),
		checkErrStatement("failed to unmarshal parent object"),
	)

	var fnCallArgs []Code
	if sig.Recv() != nil {
		fnCallArgs = []Code{Op("&").Id(parentVarName)}
	}

	vars := map[string]struct{}{}
	for _, spec := range paramSpecs {
		if spec.isContext {
			fnCallArgs = append(fnCallArgs, Id("ctx"))
			continue
		}

		var varName string
		var varType types.Type
		var target *Statement
		if spec.parent == nil {
			varName = strcase.ToLowerCamel(spec.name)
			varType = spec.paramType
			target = Id(varName)
		} else {
			// create only one declaration for option structs
			varName = spec.parent.name
			varType = spec.parent.paramType
			target = Id(spec.parent.name).Dot(spec.name)
		}

		if _, ok := vars[varName]; !ok {
			vars[varName] = struct{}{}

			tp := varType
			fnCallArgCode := Id(varName)
			tp2, fnCallArgCode2, ok, err := ps.functionCallArgCode(tp, Id(varName))
			if err != nil {
				return fmt.Errorf("failed to get function call arg code for %s: %w", varName, err)
			}
			if ok {
				tp = tp2
				fnCallArgCode = fnCallArgCode2
			}

			statements = append(statements, Var().Id(varName).Id(ps.renderNameOrStruct(tp)))
			if spec.variadic {
				fnCallArgs = append(fnCallArgs, fnCallArgCode.Op("..."))
			} else {
				fnCallArgs = append(fnCallArgs, fnCallArgCode)
			}
		}

		statements = append(statements,
			If(Id(inputArgsVar).Index(Lit(spec.name)).Op("!=").Nil()).Block(
				Err().Op("=").Qual("json", "Unmarshal").Call(
					Index().Byte().Parens(Id(inputArgsVar).Index(Lit(spec.name))),
					Op("&").Add(target),
				),
				checkErrStatement("failed to unmarshal input arg "+spec.name),
			))
	}

	results := sig.Results()

	var callStatement *Statement
	if sig.Recv() != nil {
		callStatement = Parens(Op("*").Id(objName)).Dot(fnName).Call(fnCallArgs...)
	} else {
		callStatement = Id(fnName).Call(fnCallArgs...)
	}

	switch results.Len() {
	case 2:
		// assume second value is error

		if results.At(1).Type().String() != errorTypeName {
			// sanity check
			return fmt.Errorf("second return value must be error, have %s", results.At(1).Type().String())
		}

		statements = append(statements, Return(callStatement))
		cases[objName] = append(cases[objName], Case(Lit(caseName)).Block(statements...))

		if err := ps.fillObjectFunctionCases(results.At(0).Type(), cases); err != nil {
			return err
		}

		return nil

	case 1:
		if results.At(0).Type().String() == errorTypeName {
			// void error return

			statements = append(statements, Return(Nil(), callStatement))
			cases[objName] = append(cases[objName], Case(Lit(caseName)).Block(statements...))
		} else {
			// non-error return

			statements = append(statements, Return(callStatement, Nil()))
			cases[objName] = append(cases[objName], Case(Lit(caseName)).Block(statements...))

			if err := ps.fillObjectFunctionCases(results.At(0).Type(), cases); err != nil {
				return err
			}
		}

		return nil

	case 0:
		// void return
		//
		// NB(vito): it's really weird to have a fully void return (not even
		// error), but we should still support it for completeness.

		statements = append(statements,
			callStatement,
			Return(Nil(), Nil()))
		cases[objName] = append(cases[objName], Case(Lit(caseName)).Block(statements...))

		return nil

	default:
		return fmt.Errorf("unexpected number of results from function %s: %d", fnName, results.Len())
	}
}

type parseState struct {
	schema *introspection.Schema

	pkg               *packages.Package
	fset              *token.FileSet
	moduleName        string
	legacyGoSDKCompat bool
	objs              []types.Object

	methods map[string][]method

	// If it exists, constructor is the New func that returns the main module object
	constructor *types.Func

	// the main module object struct
	mainModuleObject types.Object

	// the DaggerObject interface type, used to check that user defined interfaces embed it
	daggerObjectIfaceType *types.Interface
}

func (ps *parseState) isMainModuleObject(name string) bool {
	return strcase.ToCamel(ps.moduleName) == strcase.ToCamel(name)
}

// pkgDoc returns the package level documentation comment, if any,
// in the file that contains the main module object struct.
func (ps *parseState) pkgDoc() string {
	if ps.mainModuleObject == nil {
		// just ignore, will fail elsewhere
		return ""
	}
	tokenFile := ps.fset.File(ps.mainModuleObject.Pos())
	for _, syntax := range ps.pkg.Syntax {
		for _, comment := range syntax.Comments {
			// Skip comments that are below the package declaration.
			if comment.Pos() > syntax.Package {
				continue
			}
			if ps.fset.File(comment.Pos()) == tokenFile {
				return comment.Text()
			}
		}
	}
	return ""
}

type method struct {
	fn *types.Func

	paramSpecs []paramSpec
}

// astSpecForObj returns the *ast* type spec for the given object. This is
// needed because the object does not have the comments associated with the
// type, which we want to parse.
func (ps *parseState) astSpecForObj(obj types.Object) (ast.Spec, error) {
	tokenFile := ps.fset.File(obj.Pos())
	if tokenFile == nil {
		return nil, fmt.Errorf("no file for %s", obj.Name())
	}

	for _, f := range ps.pkg.Syntax {
		if ps.fset.File(f.Pos()) != tokenFile {
			continue
		}
		for _, decl := range f.Decls {
			genDecl, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range genDecl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.Name == obj.Name() {
						if spec.Doc == nil {
							spec.Doc = genDecl.Doc
						}
						return spec, nil
					}
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.Name == obj.Name() {
							if spec.Doc == nil {
								spec.Doc = genDecl.Doc
							}
							return spec, nil
						}
					}
				}
			}
		}
	}
	return nil, fmt.Errorf("no decl for %s", obj.Name())
}

func docForAstSpec(spec ast.Spec) *ast.CommentGroup {
	if spec == nil {
		return nil
	}
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		return spec.Doc
	case *ast.ValueSpec:
		return spec.Doc
	case *ast.ImportSpec:
		return spec.Doc
	default:
		return nil
	}
}

// declForFunc returns the *ast* func decl for the given Func type. This is needed
// because the types.Func object does not have the comments associated with the type, which
// we want to parse.
func (ps *parseState) declForFunc(parentType *types.Named, fnType *types.Func) (*ast.FuncDecl, error) {
	var recv *types.Named
	if signature, ok := fnType.Type().(*types.Signature); ok && signature.Recv() != nil {
		tp := signature.Recv().Type()
		for {
			if p, ok := tp.(*types.Pointer); ok {
				tp = p.Elem()
				continue
			}
			break
		}
		recv, _ = tp.(*types.Named)
	}

	var underlying types.Type
	if parentType != nil {
		underlying = parentType.Underlying()
	}

	tokenFile := ps.fset.File(fnType.Pos())
	if tokenFile == nil {
		return nil, fmt.Errorf("no file for %s", fnType.Name())
	}

	for _, f := range ps.pkg.Syntax {
		if ps.fset.File(f.Pos()) != tokenFile {
			continue
		}
		for _, decl := range f.Decls {
			switch underlying.(type) {
			case *types.Struct, nil:
				// top-level func or method on object case
				for _, decl := range f.Decls {
					fnDecl, ok := decl.(*ast.FuncDecl)
					if !ok {
						continue
					}
					if fnDecl.Name.Name != fnType.Name() {
						continue
					}
					if recv != nil {
						if len(fnDecl.Recv.List) != 1 {
							continue
						}

						tp := fnDecl.Recv.List[0].Type
						for {
							if star, ok := tp.(*ast.StarExpr); ok {
								tp = star.X
								continue
							}
							break
						}
						ident, ok := tp.(*ast.Ident)
						if !ok {
							continue
						}
						if ident.Name != recv.Obj().Name() {
							continue
						}
					}
					return fnDecl, nil
				}

			case *types.Interface:
				// interface method case
				genDecl, ok := decl.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, spec := range genDecl.Specs {
					typeSpec, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					if typeSpec.Name.Name != parentType.Obj().Name() {
						continue
					}
					iface, ok := typeSpec.Type.(*ast.InterfaceType)
					if !ok {
						continue
					}
					for _, ifaceField := range iface.Methods.List {
						ifaceFieldFunc, ok := ifaceField.Type.(*ast.FuncType)
						if !ok {
							continue
						}
						ifaceFieldFuncName := ifaceField.Names[0].Name
						if ifaceFieldFuncName != fnType.Name() {
							continue
						}
						return &ast.FuncDecl{
							Doc:  ifaceField.Doc,
							Type: ifaceFieldFunc,
						}, nil
					}
				}
			}
		}
	}

	return nil, fmt.Errorf("no decl for %s", fnType.Name())
}

// commentForFuncField returns the *ast* comment group for the given position. This
// is needed because function args (despite being fields) don't have comments
// associated with them, so this is a neat little hack to get them out.
func (ps *parseState) commentForFuncField(fnDecl *ast.FuncDecl, unpackedParams []*ast.Field, i int) (docComment *ast.CommentGroup, lineComment *ast.CommentGroup) {
	pos := unpackedParams[i].Pos()
	tokenFile := ps.fset.File(pos)
	if tokenFile == nil {
		return nil, nil
	}
	line := tokenFile.Line(pos)

	allowDocComment := true
	allowLineComment := true
	if i == 0 {
		fieldStartLine := tokenFile.Line(fnDecl.Type.Params.Pos())
		if fieldStartLine == line || fieldStartLine == line-1 {
			// the argument is on the same (or next) line as the function
			// declaration, so there is no doc comment to find
			allowDocComment = false
		}
	} else {
		prevArgLine := tokenFile.Line(unpackedParams[i-1].Pos())
		if prevArgLine == line || prevArgLine == line-1 {
			// the argument is on the same (or next) line as the previous
			// argument, so again there is no doc comment to find
			allowDocComment = false
		}
	}
	if i+1 < len(fnDecl.Type.Params.List) {
		nextArgLine := tokenFile.Line(unpackedParams[i+1].Pos())
		if nextArgLine == line {
			// the argument is on the same line as the next argument, so there is
			// no line comment to find
			allowLineComment = false
		}
	} else {
		fieldEndLine := tokenFile.Line(fnDecl.Type.Params.End())
		if fieldEndLine == line {
			// the argument is on the same line as the end of the field list, so there
			// is no line comment to find
			allowLineComment = false
		}
	}

	for _, f := range ps.pkg.Syntax {
		if ps.fset.File(f.Pos()) != tokenFile {
			continue
		}

		if allowDocComment {
			// find the line that ends the last comment, and check that
			// it's right before the declaration
			for _, commentGroup := range f.Comments {
				comment := commentGroup.List[len(commentGroup.List)-1]

				// we do this little line-counting dance since comment.End()
				// returns nonsense when we have carriage returns
				lastLine := tokenFile.Line(comment.Pos()) + strings.Count(comment.Text, "\n")
				if lastLine == line || lastLine == line-1 {
					docComment = commentGroup
					break
				}
			}
		}

		if allowLineComment {
			// find the line that starts the comment and check that's on
			// the same line as the declaration
			for _, commentGroup := range f.Comments {
				comment := commentGroup.List[0]

				if tokenFile.Line(comment.Pos()) == line {
					lineComment = commentGroup
					break
				}
			}
		}
	}
	return docComment, lineComment
}

// A module can import a client library object directly. Its type is
// distinct from the module's internal/dagger binding for the same schema
// object. Only generated GraphQL objects are valid here, not SDK helpers
// or option structs.
func isClientObject(obj types.Object) bool {
	if obj.Pkg() == nil || obj.Pkg().Path() != "dagger.io/dagger/core" {
		return false
	}
	if fn, ok := obj.(*types.Func); ok {
		recv := fn.Signature().Recv()
		if recv == nil {
			return false
		}
		obj = recv
	}
	t := obj.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if _, ok := t.Underlying().(*types.Struct); !ok {
		return false
	}
	method, _, _ := types.LookupFieldOrMethod(t, true, nil, "XXX_GraphQLID")
	_, ok := method.(*types.Func)
	return ok
}

func (ps *parseState) isDaggerGenerated(obj types.Object) bool {
	if isClientObject(obj) {
		return true
	}
	tokenFile := ps.fset.File(obj.Pos())
	filename := tokenFile.Name()

	// Match any *.gen.go file inside internal/dagger/ — dependency types are
	// split into per-dep files (e.g. dep.gen.go) alongside dagger.gen.go, and
	// the core bindings live one level deeper in internal/dagger/core/.
	dir := filepath.Dir(filename)
	if strings.HasSuffix(filename, ".gen.go") &&
		(filepath.Base(dir) == "dagger" ||
			(filepath.Base(dir) == "core" && filepath.Base(filepath.Dir(dir)) == "dagger")) {
		return true
	}

	return filepath.Base(filename) == daggerGenFilename
}

/*
functionCallArgCode takes a type and code for providing an arg of that type (just
the name of the arg variable as a base) and returns the type that should be used
to declare the arg as well as the code that should be used to provide the arg
variable to a function call

This is needed to handle various special cases:
* Function args that are various degrees of pointeriness (i.e. *string, **int, etc.)
* Concrete structs implementing an interface that will be provided as an arg
* Slices wrappers of the above
*/
func (ps *parseState) functionCallArgCode(t types.Type, access *Statement) (types.Type, *Statement, bool, error) {
	switch t := t.(type) {
	case *types.Alias:
		return ps.functionCallArgCode(t.Rhs(), access)
	case *types.Pointer:
		// taking the address of an address isn't allowed - so we use a ptr
		// helper function
		t2, access2, ok, err := ps.functionCallArgCode(t.Elem(), access)
		if err != nil {
			return nil, nil, false, err
		}
		if ok {
			/*
				Taking the address of an address isn't allowed - so we use a ptr helper
				function. e.g.:
					ptr(access)
			*/
			return t2, Id("ptr").Call(access2), true, nil
		}
		return nil, nil, false, nil
	case *types.Named:
		if _, ok := t.Underlying().(*types.Interface); ok {
			if ps.isDaggerGenerated(t.Obj()) {
				// See renderNameOrStruct: generated types are always
				// referenced through the internal/dagger package alias.
				clientType := Op("*").Id("dagger").Dot(t.Obj().Name() + "Client")
				ifaceType := Id("dagger").Dot(t.Obj().Name())
				return t, Func().Params(Id("v").Add(clientType)).Params(ifaceType).Block(
					If(Id("v").Op("==").Nil()).Block(Return(Nil())),
					Return(Id("v")),
				).Call(access), true, nil
			}

			/*
				Need to convert concrete impl struct interface. e.g.:
					access.toIface
			*/
			return t, access.Dot("toIface").Call(), true, nil
		}
		return nil, nil, false, nil
	case *types.Slice:
		elem := dealias(t.Elem())
		elemNamed, ok := elem.(*types.Named)
		if !ok {
			return nil, nil, false, nil
		}
		_, ok = elemNamed.Underlying().(*types.Interface)
		if !ok {
			return nil, nil, false, nil
		}

		/*
			Need to convert slice of concrete impl structs to slice of interface e.g.:
				convertSlice(access, (*ifaceImpl).toIface)
		*/
		if ps.isDaggerGenerated(elemNamed.Obj()) {
			clientType := Op("*").Id("dagger").Dot(elemNamed.Obj().Name() + "Client")
			ifaceType := Id("dagger").Dot(elemNamed.Obj().Name())
			return t, Id("convertSlice").Call(
				access,
				Func().Params(Id("v").Add(clientType)).Params(ifaceType).Block(
					If(Id("v").Op("==").Nil()).Block(Return(Nil())),
					Return(Id("v")),
				),
			), true, nil
		}
		return t, Id("convertSlice").Call(
			access,
			Parens(Op("*").Id(formatIfaceImplName(elemNamed.Obj().Name()))).Dot("toIface"),
		), true, nil
	case *types.Struct:
		// inline struct case
		return t, access, true, nil
	default:
		return nil, nil, false, nil
	}
}

var pragmaCommentRegexp = regexp.MustCompile(`[ \t]*\+[ \t]*(\S+?)(?:(=[ \t]*)|(?:\r?\n|$))`)

// parsePragmaComment parses a dagger "pragma", that is used to define additional metadata about a parameter.
func parsePragmaComment(comment string) (data map[string]any, rest string) {
	data = map[string]any{}
	lastEnd := 0
	for _, v := range pragmaCommentRegexp.FindAllStringSubmatchIndex(comment, -1) {
		// Skip matches that start before we've finished processing
		if v[0] < lastEnd {
			continue
		}

		var key string
		if v[2] != -1 {
			key = comment[v[2]:v[3]]
		}

		var value any
		end := v[1]
		if v[4] != -1 {
			dec := json.NewDecoder(strings.NewReader(comment[v[5]:]))
			if err := dec.Decode(&value); err == nil {
				// attempt to parse as json (this can span multiple-lines)
				end = v[5] + int(dec.InputOffset())
				idx := strings.IndexAny(comment[end:], "\n")
				if idx == -1 {
					end = len(comment)
				} else {
					end += idx + 1
				}
			} else {
				// otherwise, just read till the end of the line
				idx := strings.IndexAny(comment[v[5]:], "\n")
				var valueStr string
				if idx == -1 {
					valueStr = comment[v[5]:]
					end = len(comment)
				} else {
					idx += v[5]
					valueStr = strings.TrimSuffix(comment[v[5]:idx], "\r")
					end = idx + 1
				}
				if len(valueStr) == 0 {
					value = nil
				} else {
					value = valueStr
				}
			}
		}

		data[key] = value
		rest += comment[lastEnd:v[0]]
		lastEnd = end
	}
	rest += comment[lastEnd:]

	return data, rest
}

func asInlineStruct(t types.Type) (*types.Struct, bool) {
	switch t := t.(type) {
	case *types.Pointer:
		return asInlineStruct(t.Elem())
	case *types.Struct:
		return t, true
	default:
		return nil, false
	}
}

func asInlineStructAst(t ast.Node) (*ast.StructType, bool) {
	switch t := t.(type) {
	case *ast.StarExpr:
		return asInlineStructAst(t.X)
	case *ast.StructType:
		return t, true
	default:
		return nil, false
	}
}

func unpackASTFields(fields *ast.FieldList) []*ast.Field {
	var unpacked []*ast.Field
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			unpacked = append(unpacked, field)
			continue
		}
		for i, name := range field.Names {
			field := *field
			field.Names = []*ast.Ident{name}
			if i != 0 {
				field.Doc = nil
				field.Comment = nil
			}
			unpacked = append(unpacked, &field)
		}
	}
	return unpacked
}

func dealias(t types.Type) types.Type {
	for {
		alias, isAlias := t.(*types.Alias)
		if !isAlias {
			return t
		}
		t = alias.Rhs()
	}
}
