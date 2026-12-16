// Package legacyref accepts beta.32 selectors as single-object references.
// A selector used as a filter is never deprecated here.
package legacyref

import (
	"context"
	"fmt"
	"strings"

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
		return "deprecated DAG link. Run 'dagger list -a -f link --absolute' in the original workspace at the same revision."
	}
	return "deprecated DAG link. Run 'dagger list -a -f link' to find a replacement."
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
	msg := "deprecated DAG link"
	if len(r.addr.Query) == 0 {
		msg += fmt.Sprintf(" %q", r.raw)
	}
	return fmt.Sprintf("%s. Use %q once all readers run beta.33 or later.", msg, link)
}

type settingKey struct{}

func WithSetting(ctx context.Context, path []string) context.Context {
	return context.WithValue(ctx, settingKey{}, path)
}

// A cached Address.file or Address.service can serve several settings. The
// resolver supplies detailed advice on a miss. A hit still needs a warning
// at each new setting. Both use the same client and source key.
func WarnCachedSetting(ctx context.Context, raw, workspaceID string) {
	if !dagaddress.IsAddress(raw) {
		return
	}
	addr, err := dagaddress.Parse(raw)
	if err != nil {
		return
	}
	if ref := From(raw, addr); ref != nil {
		ref.Warn(ctx, workspaceID, nil, ref.fallback)
	}
}

// Warn computes the location and advice only for the first use per source.
func (r *Reference) Warn(ctx context.Context, workspaceID string, locate func([]string) string, message func() string) {
	path, _ := ctx.Value(settingKey{}).([]string)
	key := workspace.JoinConfigPath(path...)
	emit := func() {
		location := "Workspace.resolve"
		if len(path) > 0 {
			location = key
			if locate != nil {
				location = locate(path)
			}
		}
		slog.GlobalLogger(ctx, "dagger/workspace").Warn(location + ": " + message())
	}
	cache, err := dagql.EngineCache(ctx)
	md, mdErr := engine.ClientMetadataFromContext(ctx)
	if err != nil || mdErr != nil || md.SessionID == "" {
		emit()
		return
	}
	// Nested CLI invocations share the engine session, but have separate stderr.
	id := hashutil.HashStrings(md.SessionID, md.ClientID, workspaceID, key, r.raw)
	_, _ = cache.GetOrInitArbitrary(ctx, md.SessionID, "dag-link-warning:"+id.String(), func(context.Context) (any, error) {
		emit()
		return true, nil
	})
}

// An overlay or include can supply the setting. Only point to a line when
// the file contains the expected value at that key.
func (r *Reference) Location(filename string, data []byte, path []string) string {
	if tree, err := toml.LoadBytes(data); err == nil && tree.GetPath(path) == r.raw {
		return fmt.Sprintf("%s:%d", filename, tree.GetPositionPath(path).Line)
	}
	return workspace.JoinConfigPath(path...)
}
