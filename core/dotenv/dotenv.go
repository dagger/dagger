package dotenv

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// GraphEvaluator evaluates dotenv variables with dependency resolution and cycle detection
type GraphEvaluator struct {
	raw          map[string]*parsedEntry // Raw parsed entries (unexpanded)
	expanded     map[string]string       // Memoized expanded values
	expanding    map[string]bool         // Currently expanding (for cycle detection)
	systemLookup func(string) string
	NoUnset      bool
}

// parsedEntry stores the parsed but unexpanded shell words
type parsedEntry struct {
	name  string
	value *syntax.Word   // The parsed shell word, not yet expanded
	args  []*syntax.Word // Additional args (for 'foo=a b c' case)
}

// NewGraphEvaluator creates a new graph-based evaluator
func NewGraphEvaluator(environ []string, systemLookup func(string) string, noUnset bool) (*GraphEvaluator, error) {
	g := &GraphEvaluator{
		raw:          make(map[string]*parsedEntry),
		expanded:     make(map[string]string),
		expanding:    make(map[string]bool),
		systemLookup: systemLookup,
		NoUnset:      noUnset,
	}

	// Parse all entries first (without expansion)
	for _, line := range environ {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		entry, err := g.parseEntry(line)
		if err != nil {
			return nil, err
		}
		if entry != nil && entry.name != "" {
			g.raw[entry.name] = entry
		}
	}

	return g, nil
}

// parseEntry parses a line into a parsedEntry without expanding variables
func (g *GraphEvaluator) parseEntry(line string) (*parsedEntry, error) {
	// Strip an optional leading `export` keyword. This is a widely supported
	// dotenv convention (direnv, `set -a; . ./.env`, shell `source`, and most
	// .env loaders), so we treat `export KEY=value` the same as `KEY=value`.
	line = StripExportPrefix(line)

	// Try fast path first for simple assignments
	if idx := strings.Index(line, "="); idx != -1 {
		key := line[:idx]
		value := line[idx+1:]

		// Check if this is a simple assignment without shell features
		if simpleKeyRegexp.MatchString(key) && !containsShellFeatures(value) {
			// Create a simple word for the value
			return &parsedEntry{
				name: key,
				value: &syntax.Word{
					Parts: []syntax.WordPart{
						&syntax.Lit{Value: value},
					},
				},
			}, nil
		}
	}

	// Use shell parser for complex cases
	parser := syntax.NewParser()
	file, err := parser.Parse(strings.NewReader(line), "")
	if err != nil {
		return nil, fmt.Errorf("parse error in %s%s", lineRef(line), parsePosition(err))
	}
	if len(file.Stmts) == 0 {
		return nil, nil // blank line
	}

	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) == 0 {
		return nil, fmt.Errorf("parse error in %s: not a bare assignment", lineRef(line))
	}

	assigns := call.Assigns
	if len(assigns) != 1 {
		return nil, fmt.Errorf("can't assign multiple variables in %s", lineRef(line))
	}

	assign := assigns[0]
	if assign.Name == nil {
		return nil, fmt.Errorf("missing name in variable assignment in %s", lineRef(line))
	}

	return &parsedEntry{
		name:  assign.Name.Value,
		value: assign.Value,
		args:  call.Args,
	}, nil
}

// lineRef names a line in an error without quoting it: a line can hold a
// secret, and these errors reach the engine's log and the client. It names the
// variable the line assigns, read as the text before its first "=" when that
// is a variable name, and says so when the line has none. The line is given
// without its leading export keyword.
func lineRef(line string) string {
	name, _, _ := strings.Cut(line, "=")
	if !simpleKeyRegexp.MatchString(name) {
		return "a line with no variable name"
	}
	return "the line of " + name
}

// parsePosition says where the shell parser stopped in a line, as " at column
// N" (or " at line L, column N" past the first line), and says nothing else of
// what the parser reports: its message can quote tokens of a value. An error of
// another type than the parser's gives no position.
func parsePosition(err error) string {
	var perr syntax.ParseError
	if !errors.As(err, &perr) || !perr.Pos.IsValid() {
		return ""
	}
	if line := perr.Pos.Line(); line > 1 {
		return fmt.Sprintf(" at line %d, column %d", line, perr.Pos.Col())
	}
	return fmt.Sprintf(" at column %d", perr.Pos.Col())
}

// Lookup gets the expanded value of a variable with memoization
func (g *GraphEvaluator) Lookup(name string) (string, bool, error) {
	// Check if already expanded
	if value, ok := g.expanded[name]; ok {
		return value, true, nil
	}

	// Check if raw entry exists
	entry, ok := g.raw[name]
	if !ok {
		return "", false, nil
	}

	// Check for cycles
	if g.expanding[name] {
		// Build cycle path for better error message
		var cycle []string
		for k := range g.expanding {
			cycle = append(cycle, k)
		}
		return "", false, fmt.Errorf("circular dependency detected: %s -> %s",
			strings.Join(cycle, " -> "), name)
	}

	// Mark as currently expanding
	g.expanding[name] = true
	defer delete(g.expanding, name)

	// Expand the entry
	expanded, err := g.expandEntry(entry)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", name, err)
	}

	// Memoize the result
	g.expanded[name] = expanded
	return expanded, true, nil
}

// expandEntry expands a parsed entry using the shell expansion logic
func (g *GraphEvaluator) expandEntry(entry *parsedEntry) (string, error) {
	var words []string

	// Handle the value part (if present)
	if entry.value != nil {
		expanded, err := g.expandWord(entry.value)
		if err != nil {
			return "", err
		}
		words = append(words, expanded)
	}

	// Handle additional args (for 'foo=a b c' case)
	for _, arg := range entry.args {
		expanded, err := g.expandWord(arg)
		if err != nil {
			return "", err
		}
		words = append(words, expanded)
	}

	return strings.Join(words, " "), nil
}

// expandWord expands a shell word with variable resolution
func (g *GraphEvaluator) expandWord(w *syntax.Word) (string, error) {
	cfg := &expand.Config{
		Env: expand.FuncEnviron(func(name string) string {
			// First try to expand from our own variables
			if _, ok := g.raw[name]; ok {
				value, _, err := g.Lookup(name)
				if err != nil {
					// On error (e.g., cycle), return empty string
					return ""
				}
				return value
			}

			// Fall back to system lookup only when value is not literal
			if g.systemLookup != nil && w.Lit() == "" {
				// Don't apply $IFS from the host system
				if name == "IFS" {
					return " \t\n"
				}
				return g.systemLookup(name)
			}

			return ""
		}),
		NoUnset: g.NoUnset,
	}

	// Perform shell-like expansion
	fields, err := expand.Fields(cfg, w)
	if err != nil {
		return "", err
	}
	if len(fields) == 0 {
		return "", nil
	}
	return strings.Join(fields, " "), nil
}

// All returns all variables, expanded
func (g *GraphEvaluator) All() (map[string]string, error) {
	result := make(map[string]string, len(g.raw))

	for name := range g.raw {
		value, _, err := g.Lookup(name)
		if err != nil {
			return nil, err
		}
		result[name] = value
	}

	return result, nil
}

// All evaluates an array of key=value strings in the dotenv syntax,
// and return a map of evaluated variables
func All(environ []string, systemLookup func(string) string, noUnset bool) (map[string]string, error) {
	g, err := NewGraphEvaluator(environ, systemLookup, noUnset)
	if err != nil {
		return nil, err
	}
	return g.All()
}

// AllWithContext evaluates only the variables defined in own, while making the
// variables in context available for ${...} expansion (they are not returned).
// context entries are only expanded if referenced by an own value, so an
// unrelated unbound context entry never triggers an error. When a name is
// defined in both, the own value wins.
func AllWithContext(own, context []string, systemLookup func(string) string, noUnset bool) (map[string]string, error) {
	g, err := NewGraphEvaluator(mergeEnviron(context, own), systemLookup, noUnset)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string)
	for name := range AllRaw(own) {
		value, _, err := g.Lookup(name)
		if err != nil {
			return nil, err
		}
		result[name] = value
	}
	return result, nil
}

// LookupWithContext evaluates a single own variable, using context for ${...}
// expansion. Returns found=false if name is not defined in own.
func LookupWithContext(own, context []string, name string, systemLookup func(string) string) (string, bool, error) {
	if _, ok := LookupRaw(own, name); !ok {
		return "", false, nil
	}
	g, err := NewGraphEvaluator(mergeEnviron(context, own), systemLookup, true)
	if err != nil {
		return "", false, err
	}
	return g.Lookup(name)
}

// mergeEnviron concatenates environ slices; later entries override earlier ones
// (as the graph evaluator keys raw entries by name), so own wins over context.
func mergeEnviron(context, own []string) []string {
	merged := make([]string, 0, len(context)+len(own))
	merged = append(merged, context...)
	merged = append(merged, own...)
	return merged
}

// ReferencedContext returns the lines of context that own's values name: the
// lines of every name written in a line of own, or in a line it returns,
// anywhere in its value (in an expansion, a branch, arithmetic or quotes, or
// as the target an indirect ${!NAME} reads), and of the names expansion
// reads without their being written (implicitReads). Lines of names own
// defines are left out, since own's lines win. Every word that could be a
// name counts, so a line may be returned that expansion won't read. A name
// expansion builds from parts of values, or takes from the host, reads only
// the lines returned. A line that doesn't parse is returned only when its
// name is written, so that expansion fails as it did with the whole of
// context.
func ReferencedContext(own, context []string) []string {
	if len(context) == 0 {
		return nil
	}
	defined := map[string]bool{}
	names := slices.Clone(implicitReads)
	for _, line := range own {
		name, ok := entryName(line)
		if !ok {
			// Expansion fails whatever context holds.
			return nil
		}
		defined[name] = true
		names = append(names, nameRegexp.FindAllString(line, -1)...)
	}
	byName := map[string][]string{}
	for _, line := range context {
		name, _ := entryName(line)
		byName[name] = append(byName[name], line)
	}
	used := map[string]bool{}
	for len(names) > 0 {
		name := names[len(names)-1]
		names = names[:len(names)-1]
		if used[name] || defined[name] || byName[name] == nil {
			continue
		}
		used[name] = true
		for _, line := range byName[name] {
			names = append(names, nameRegexp.FindAllString(line, -1)...)
		}
	}
	var kept []string
	for _, line := range context {
		if name, _ := entryName(line); used[name] {
			kept = append(kept, line)
		}
	}
	return kept
}

// implicitReads are the variables expansion reads without their names being
// written: IFS to split fields, and HOME, USERPROFILE and PWD for a tilde
// and paths.
var implicitReads = []string{"IFS", "HOME", "USERPROFILE", "PWD"}

// entryName is the name a line assigns as the evaluator reads it, and true,
// or, for a line it can't parse, the text before its "=", and false.
func entryName(line string) (string, bool) {
	line = strings.TrimSpace(line)
	entry, err := (&GraphEvaluator{}).parseEntry(line)
	if err != nil {
		name, _, _ := strings.Cut(StripExportPrefix(line), "=")
		return name, false
	}
	if entry == nil {
		return "", true
	}
	return entry.name, true
}

// Evaluate an array of key=value strings in the dotenv syntax,
// in raw mode: values are left unprocessed.
func AllRaw(environ []string) map[string]string {
	vars := make(map[string]string, len(environ))
	for _, kv := range environ {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue // skip empty lines
		}
		kv = StripExportPrefix(kv)
		name, value, _ := strings.Cut(kv, "=")
		vars[name] = value
	}
	return vars
}

// Evaluate an array of key=value strings in the dotenv syntax,
// and return the value of the specified variable
func Lookup(environ []string, name string, systemLookup func(string) string) (string, bool, error) {
	g, err := NewGraphEvaluator(environ, systemLookup, true)
	if err != nil {
		return "", false, err
	}
	return g.Lookup(name)
}

// Evaluate an array of key=value strings in the dotenv syntax,
// and return the value of the specified variable in raw mode
func LookupRaw(environ []string, name string) (string, bool) {
	vars := AllRaw(environ)
	value, ok := vars[name]
	return value, ok
}

func Exists(environ []string, name string) bool {
	for _, kv := range environ {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue // skip empty lines
		}
		kv = StripExportPrefix(kv)
		k, _, _ := strings.Cut(kv, "=")
		if k == name {
			return true
		}
	}
	return false
}

// nameRegexp matches every word that could name a variable.
var nameRegexp = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// simpleKeyRegexp checks if a key is a valid environment variable name
var simpleKeyRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// exportPrefixRegexp matches a leading `export` keyword (with trailing
// whitespace), as commonly used in .env files.
var exportPrefixRegexp = regexp.MustCompile(`^export\s+`)

// StripExportPrefix removes an optional leading `export` keyword from a dotenv
// line. This is a widely supported convention (direnv, `set -a; . ./.env`,
// shell `source`, and most .env loaders), so `export KEY=value` is treated the
// same as `KEY=value`.
func StripExportPrefix(line string) string {
	return exportPrefixRegexp.ReplaceAllString(line, "")
}

// containsShellFeatures checks if a value contains shell features that require parsing
func containsShellFeatures(value string) bool {
	for i, ch := range value {
		switch ch {
		// Quotes require shell parser
		case '`', '"', '\'':
			return true
		// Escaping requires shell parser
		case '\\':
			return true
		// Variable expansion requires shell parser
		case '$':
			if i+1 < len(value) {
				next := value[i+1]
				// Check for ${VAR}, $VAR, or $(command)
				if (next >= 'A' && next <= 'Z') ||
					(next >= 'a' && next <= 'z') ||
					next == '_' || next == '{' || next == '(' {
					return true
				}
			}
		}
	}
	return false
}
