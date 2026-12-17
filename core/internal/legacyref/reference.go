// Package legacyref accepts beta.32 selectors as single-object references.
// A selector used as a filter is never deprecated here.
package legacyref

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	toml "github.com/pelletier/go-toml"
)

// Reference retains the user's spelling, including old path separators.
type Reference struct {
	raw  string
	addr *dagaddress.Address
}

func From(raw string, addr *dagaddress.Address) *Reference {
	if !addr.HasScheme || addr.Matrix != "" {
		return nil
	}
	return &Reference{raw, addr}
}

// Include narrows discovery for a path. A short path can still require a
// second lookup across the workspace if this one has no match.
func (r *Reference) Include() []string {
	if r == nil || r.addr.Path == "" {
		return nil
	}
	return []string{r.addr.Path}
}

func (r *Reference) fallback() string {
	if r.addr.Absolute {
		return "Run 'dagger list -a -f link --absolute' in the original workspace at the same revision."
	}
	return "Run 'dagger list -a -f link' to find a replacement."
}

// Message checks the canonical link against the schema already loaded for
// resolution. Never load more modules or expand collections for a warning.
func (r *Reference) Message(link string, paths artifact.Paths, complete bool, typeName string) string {
	if r.addr.Absolute || !complete || typeName == "Secret" || strings.ContainsAny(r.addr.Path, "*?[{") {
		return r.fallback()
	}
	ref, err := dagaddress.Parse(link)
	if err != nil || ref.Matrix == "" || len(ref.Query) != 0 {
		return r.fallback()
	}
	// The resolved artifact supplies the link. It must be the only route
	// to this matrix, with no collection keys required.
	found := false
	for _, path := range paths {
		if path.Matrix != ref.Matrix {
			continue
		}
		if found || len(path.Dimensions) != 0 || path.Type != "type:"+typeName {
			return r.fallback()
		}
		found = true
	}
	if !found {
		return r.fallback()
	}
	msg := fmt.Sprintf("Use %q", link)
	if len(r.addr.Query) == 0 {
		msg += fmt.Sprintf(" for %q", r.raw)
	}
	return msg + " once all readers run beta.33 or later."
}

// Each client has its own stderr. A new currentWorkspace call can return
// a new result for the same source file. Deduplicate by source, but reuse
// verified advice only for the exact result that supplied it.
type warnings struct {
	advice  sync.Map // adviceKey -> message
	emitted sync.Map // setting key or explicit Workspace.resolve link -> bool
}

type adviceKey struct {
	resultID uint64
	typeName string
	raw      string
}

func workspaceWarnings(ctx context.Context, address string) *warnings {
	cache, err := dagql.EngineCache(ctx)
	md, mdErr := engine.ClientMetadataFromContext(ctx)
	if err == nil && mdErr == nil && md.SessionID != "" {
		key := hashutil.HashStrings(md.SessionID, md.ClientID, address)
		res, err := cache.GetOrInitArbitrary(ctx, md.SessionID, "dag-link:"+key.String(), dagql.ArbitraryValueFunc(&warnings{}))
		if err == nil {
			return res.Value().(*warnings)
		}
	}
	return &warnings{}
}

type settingKey struct{}

// Resolved records the advice after successful evaluation. An Address.file
// cache hit skips this call. The setting still gets the same verified link.
func (r *Reference) Resolved(ctx context.Context, ws dagql.AnyResult, address, typeName, message string) {
	w := workspaceWarnings(ctx, address)
	if id, err := ws.ID(); err == nil {
		w.advice.Store(adviceKey{id.EngineResultID(), typeName, r.raw}, message)
	}
	if ctx.Value(settingKey{}) == nil {
		if _, seen := w.emitted.LoadOrStore(r.raw, true); !seen {
			slog.GlobalLogger(ctx, "dagger/workspace").Warn("Workspace.resolve: deprecated DAG link. " + message)
		}
	}
}

// Setting collects advice until the whole setting, including every list
// element, has resolved successfully.
type Setting struct {
	path     []string
	value    string
	warnings *warnings
	source   func() Source
	messages []string
}

func WithSetting(ctx context.Context, path []string, value string) (context.Context, *Setting) {
	if len(path) == 0 {
		return ctx, nil
	}
	return context.WithValue(ctx, settingKey{}, true), &Setting{path: path, value: value}
}

func (s *Setting) Add(ctx context.Context, ws dagql.AnyResult, address, raw, typeName string, source func() Source) {
	if !dagaddress.IsAddress(raw) {
		return
	}
	addr, err := dagaddress.Parse(raw)
	if err != nil {
		return
	}
	ref := From(raw, addr)
	if ref == nil {
		return
	}
	if s.warnings == nil {
		s.warnings = workspaceWarnings(ctx, address)
		s.source = source
	}
	msg := ref.fallback()
	if id, err := ws.ID(); err == nil {
		if verified, ok := s.warnings.advice.Load(adviceKey{id.EngineResultID(), typeName, raw}); ok {
			msg = verified.(string)
		}
	}
	if !slices.Contains(s.messages, msg) {
		s.messages = append(s.messages, msg)
	}
}

func (s *Setting) Warn(ctx context.Context) {
	if s == nil || len(s.messages) == 0 {
		return
	}
	if _, seen := s.warnings.emitted.LoadOrStore(workspace.JoinConfigPath(s.path...), true); seen {
		return
	}
	location := s.source().location(s.path, s.value)
	slog.GlobalLogger(ctx, "dagger/workspace").Warn(location + ": deprecated DAG link. " + strings.Join(s.messages, " "))
}

// Source points to the selected environment's override, or to the base
// setting it inherits. An include may supply a value absent from this file.
type Source struct {
	filename, env string
	tree          *toml.Tree
}

func NewSource(filename string, data []byte, env string) Source {
	tree, _ := toml.LoadBytes(data)
	return Source{filename, env, tree}
}

func (s Source) location(path []string, value string) string {
	if s.tree != nil {
		if envPath := append([]string{"env", s.env}, path...); s.env != "" && s.tree.HasPath(envPath) {
			path = envPath
		}
		existing := s.tree.GetPath(path)
		// Object lists are passed to the resolver as JSON.
		if list, ok := existing.([]any); ok {
			if encoded, err := json.Marshal(list); err == nil {
				existing = string(encoded)
			}
		}
		if existing == value {
			return fmt.Sprintf("%s:%d", s.filename, s.tree.GetPositionPath(path).Line)
		}
	}
	return workspace.JoinConfigPath(path...)
}
