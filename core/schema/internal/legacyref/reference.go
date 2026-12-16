// Package legacyref accepts beta.32 selectors where an input expects one
// artifact. Selectors remain valid filters, even when they match one item.
package legacyref

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	toml "github.com/pelletier/go-toml"
)

type lookupFunc func(*dagaddress.Address, []string) (*core.Artifact, error)

// Resolve preserves path-based module discovery. A short path can also
// name an artifact outside the module that the path appears to select.
func Resolve(addr *dagaddress.Address, lookup lookupFunc) (*core.Artifact, error) {
	if addr.Path != "" {
		item, err := lookup(addr, []string{addr.Path})
		if !errors.Is(err, core.ErrNoArtifactMatch) {
			return item, err
		}
	}
	return lookup(addr, nil)
}

// Warn runs only after successful resolution. Keep the original spelling for
// diagnostics. Parsing normalizes old path separators and escaped keys.
func Warn(ctx context.Context, input *core.Address, addr *dagaddress.Address, item *core.Artifact,
	lookup lookupFunc, readConfig func(context.Context, *core.Workspace) ([]byte, error),
) {
	ws := input.BoundWorkspace.Self()
	path := core.AddressSettingPath(ctx)
	emit := func() {
		location := "Workspace.resolve"
		if len(path) != 0 {
			data, _ := readConfig(ctx, ws)
			location = settingLocation(ws.ConfigFile, data, path, input.Value)
		}
		slog.GlobalLogger(ctx, "dagger/workspace").Warn(location + ": " + message(input.Value, addr, item, lookup))
	}

	// Many checks can read one setting. Use the session's lifetime, never
	// a process-wide list of addresses. Keep values out of cache keys.
	cache, err := dagql.EngineCache(ctx)
	md, mdErr := engine.ClientMetadataFromContext(ctx)
	if err != nil || mdErr != nil || md.SessionID == "" {
		emit()
		return
	}
	key := hashutil.HashStrings(md.SessionID, ws.Address, ws.ConfigFile, workspace.JoinConfigPath(path...), input.Value)
	_, _ = cache.GetOrInitArbitrary(ctx, md.SessionID, "dag-link-warning:"+key.String(), func(context.Context) (any, error) {
		emit()
		return true, nil
	})
}

func settingLocation(filename string, data []byte, path []string, value string) string {
	// An overlay or include can supply the setting. Only point to a line
	// when the file actually contains that value at the expected key.
	if tree, err := toml.LoadBytes(data); err == nil && tree.GetPath(path) == value {
		return fmt.Sprintf("%s:%d", filename, tree.GetPositionPath(path).Line)
	}
	return workspace.JoinConfigPath(path...)
}

func message(raw string, addr *dagaddress.Address, item *core.Artifact, lookup lookupFunc) string {
	const fallback = "deprecated DAG link. Run 'dagger list -f link' to find a replacement."
	// Never log repository URLs, secrets or arbitrary query values. Do not
	// expand a collection or freeze a pattern just to suggest a replacement.
	if addr.Absolute || item.TypeName == "Secret" || item.IsCollectionItem() || strings.ContainsAny(addr.Path, "*?[{") {
		return fallback
	}

	// A path can narrow discovery to one module. Verify a suggestion in the
	// full workspace, without evaluating the artifact a second time.
	candidate, err := item.URI(false)
	if err != nil {
		return fallback
	}
	ref, err := dagaddress.Parse(candidate)
	if err != nil || ref.Matrix == "" || len(ref.Query) != 0 {
		return fallback
	}
	match, err := lookup(ref, nil)
	if err != nil || match.ModuleName != item.ModuleName || match.TypeName != item.TypeName || !slices.Equal(match.Path, item.Path) {
		return fallback
	}
	msg := "deprecated DAG link"
	if len(addr.Query) == 0 {
		msg += fmt.Sprintf(" %q", raw)
	}
	return fmt.Sprintf("%s. Use %q once all readers run beta.33 or later.", msg, candidate)
}
