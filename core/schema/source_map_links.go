package schema

import (
	"fmt"

	"github.com/vektah/gqlparser/v2/ast"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core"
)

// parseSourceMapGitBases reads the bases of the __schemaJSONFile call's
// sourceMapGitBases argument. A malformed base, or two for one module, is an
// error: a link that came out of an entry read as another would point to the
// wrong file.
func parseSourceMapGitBases(raw []string) ([]core.SourceMapGitBase, error) {
	bases := make([]core.SourceMapGitBase, 0, len(raw))
	modules := make(map[string]bool, len(raw))
	for _, entry := range raw {
		base, err := core.ParseSourceMapGitBase(entry)
		if err != nil {
			return nil, err
		}
		if modules[base.Module] {
			return nil, fmt.Errorf("two source map git bases for module %q", base.Module)
		}
		modules[base.Module] = true
		bases = append(bases, base)
	}
	return bases, nil
}

// addSourceMapLinks gives the @sourceMap directives that point into a module
// of bases the url argument, as it was written before a source map stopped
// carrying one. A directive of a module with no base, and one that points into
// no file (the engine made it up), are left as they are.
//
// It changes the directives of schema, which the caller built for this call
// alone. The directives of the server's own schema are shared by every call
// and session and are never changed.
func addSourceMapLinks(schema *codegenintrospection.Schema, bases []core.SourceMapGitBase) error {
	if len(bases) == 0 {
		return nil
	}
	byModule := make(map[string]core.SourceMapGitBase, len(bases))
	for _, base := range bases {
		byModule[base.Module] = base
	}
	link := func(directives codegenintrospection.Directives) error {
		for _, directive := range directives {
			if directive.Name != "sourceMap" {
				continue
			}
			parsed := codegenintrospection.Directives{directive}
			sourceMap := parsed.SourceMap()
			base, ok := byModule[sourceMap.Module]
			if !ok || sourceMap.Filename == "" {
				continue
			}
			href, err := base.Link(sourceMap.Filename, sourceMap.Line, sourceMap.Column)
			if err != nil {
				return fmt.Errorf("link to %s of module %q: %w", sourceMap.Filename, sourceMap.Module, err)
			}
			// The value is written as the other arguments of a directive are
			// (core.DagqlToCodegenDirectiveArg): as GraphQL text, quoted.
			value := (&ast.Value{Kind: ast.StringValue, Raw: href}).String()
			directive.Args = append(directive.Args, &codegenintrospection.DirectiveArg{Name: "url", Value: &value})
		}
		return nil
	}
	for _, typ := range schema.Types {
		if err := link(typ.Directives); err != nil {
			return err
		}
		for _, field := range typ.Fields {
			if err := link(field.Directives); err != nil {
				return err
			}
			for _, arg := range field.Args {
				if err := link(arg.Directives); err != nil {
					return err
				}
			}
		}
		for _, field := range typ.InputFields {
			if err := link(field.Directives); err != nil {
				return err
			}
		}
		for _, value := range typ.EnumValues {
			if err := link(value.Directives); err != nil {
				return err
			}
		}
	}
	return nil
}
