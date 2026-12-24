package daggercmd

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/changereason"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql/recipediff"
)

// This file decides which checks a change affects, from what each side of the
// change planned, and says why in words. It reads no engine state: the engine
// calls that feed it are in checks_affected.go.

// affectedMode is the kind of change a run is asked about.
type affectedMode string

const (
	affectedNone        affectedMode = ""
	affectedUncommitted affectedMode = "uncommitted"
	affectedSince       affectedMode = "since"
	affectedChanged     affectedMode = "changed"
)

// checkValue is what one side's plan found for one check: the handle of the
// check's object, or why it has none.
type checkValue struct {
	// Item is the handle of the check itself, to ask the engine more of it.
	Item string
	ID   string
	// Reads is the handle of what the check reads, where the side says that
	// apart from the check's identity.
	Reads string
	Error string
	// Unloaded names the module this check stands for, where the side could not
	// load it. It is no check of the module.
	Unloaded string
}

// checkPlan is the checks one side plans, by the key that says which check is
// which on every side: see checkKey.
type checkPlan map[string]checkValue

// unloaded are the modules the side could not load.
func (p checkPlan) unloaded() map[string]bool {
	modules := map[string]bool{}
	for _, value := range p {
		if value.Unloaded != "" {
			modules[value.Unloaded] = true
		}
	}
	return modules
}

// coordinate is the key of a check in one dimension of its collections.
type coordinate = struct{ Dimension, Key string }

// checkKey says which check of one side is which check of another, as the
// engine matches them: see artifact.MatchKey.
func checkKey(module string, path []string, coordinates []coordinate) string {
	return artifact.MatchKey(module, path, coordinates)
}

// keyedCheck is a check as a plan reads it, by what makes its key.
type keyedCheck struct {
	ID          string
	URI         string
	ModuleName  string
	Path        []string
	Coordinates []coordinate
	LoadError   string
	// StartRank is the check's place in the start order for its
	// side's list (see artifactExecutionItem.StartRank).
	StartRank int `json:"-"`
}

func (k keyedCheck) key() string { return checkKey(k.ModuleName, k.Path, k.Coordinates) }

func checkMatrix(uri string) string {
	address, err := dagaddress.Parse(uri)
	if err != nil {
		return ""
	}
	return address.Matrix
}

// byCollections groups the checks by the collections they are in.
func byCollections(verdicts []verdict) [][]verdict {
	groups := map[string][]verdict{}
	for _, v := range verdicts {
		dimensions := []string{checkMatrix(v.Item.URI)}
		for _, filter := range collectionKeys([]verdict{v}) {
			dimensions = append(dimensions, filter.Dimension)
		}
		in := strings.Join(dimensions, "\x00")
		groups[in] = append(groups[in], v)
	}
	grouped := make([][]verdict, 0, len(groups))
	for _, in := range slices.Sorted(maps.Keys(groups)) {
		grouped = append(grouped, groups[in])
	}
	return grouped
}

// collectionKeys are the keys the checks have in each collection they are in,
// in one order for the same checks.
func collectionKeys(verdicts []verdict) []dagaddress.DimensionFilter {
	keys := map[string][]string{}
	for _, v := range verdicts {
		for _, c := range v.Item.Coordinates {
			if !artifact.IsStaticDimension(c.Dimension) {
				keys[c.Dimension] = append(keys[c.Dimension], c.Key)
			}
		}
	}
	filters := make([]dagaddress.DimensionFilter, 0, len(keys))
	for _, dimension := range slices.Sorted(maps.Keys(keys)) {
		slices.Sort(keys[dimension])
		filters = append(filters, dagaddress.DimensionFilter{Dimension: dimension, Keys: slices.Compact(keys[dimension])})
	}
	return filters
}

// liveCheck is a check of the live workspace with its key.
type liveCheck struct {
	Item artifactExecutionItem
	Key  string
}

// liveChecks gives each item of the live workspace its key.
func liveChecks(items []artifactExecutionItem) []liveCheck {
	live := make([]liveCheck, len(items))
	for i, item := range items {
		live[i] = liveCheck{Item: item, Key: checkKey(item.ModuleName, item.Path, item.Coordinates)}
	}
	return live
}

// affectedRows are the rows of a listing that are those of the affected checks,
// each with why its check is. A check has the row with its key.
func affectedRows(listed []listedArtifact, affected []verdict) ([]listedArtifact, error) {
	byKey := make(map[string]listedArtifact, len(listed))
	for _, item := range listed {
		byKey[checkKey(item.ModuleName, item.Path, item.Coordinates)] = item
	}
	var rows []listedArtifact
	for _, v := range affected {
		row, ok := byKey[v.Key]
		if !ok {
			return nil, fmt.Errorf("check %q is not in this workspace", strings.Join(v.Item.Path, "/"))
		}
		row.Reason = v.Reason
		rows = append(rows, row)
	}
	return rows, nil
}

// handlePair is the objects two sides plan for one check.
type handlePair struct{ before, after string }

// recipeDifference is one input where the recipes of two objects part, as
// Query.__recipeDifferences answers it.
type recipeDifference = recipediff.Difference

// recipeAnswer is the answer for one pair.
type recipeAnswer struct {
	Same        bool               `json:"same"`
	Differences []recipeDifference `json:"differences"`
	Truncated   bool               `json:"truncated"`
	Error       string             `json:"error"`
}

// objectFacts is what reading a difference's two objects says.
type objectFacts = changereason.Facts

// verdict is what the change does to one check.
type verdict struct {
	Item artifactExecutionItem
	// Key is the check's key in the plans.
	Key      string
	Affected bool
	// Reason says why an affected check is. It is empty until it is known.
	Reason string
	// pair is the two objects the engine has yet to compare. It is set only
	// while the engine's answer is awaited.
	pair *handlePair
}

// compared are the two objects that say whether a check is the same on both
// sides: what each side says the check reads, where both say it, and otherwise
// the two checks.
func compared(before, after checkValue) handlePair {
	if before.Reads != "" && after.Reads != "" {
		return handlePair{before: before.Reads, after: after.Reads}
	}
	return handlePair{before: before.ID, after: after.ID}
}

// decide says what the change does to each of the checks of the live
// workspace, as far as the two sides' plans tell. A check whose two objects to
// compare are one object is not affected. One whose objects differ is left for
// the engine to compare, as a pair the engine holds equal is not affected
// either. Any other check is affected: no check is skipped for lack of
// information.
//
// onlyAfter is the reason of a check that only the after side has.
func decide(live []liveCheck, before, after checkPlan, onlyAfter string) []verdict {
	verdicts := make([]verdict, len(live))
	for i, l := range live {
		v := verdict{Item: l.Item, Key: l.Key, Affected: true}
		b, inBefore := before[l.Key]
		a, inAfter := after[l.Key]
		switch {
		case !inBefore && !inAfter:
			v.Reason = changereason.CannotCompare + ": it is in neither plan"
		case !inBefore:
			v.Reason = onlyAfter
		case !inAfter:
			v.Reason = changereason.CannotCompare + ": it is only in the base plan"
		case b.Error != "" || a.Error != "":
			v.Reason = changereason.CannotCompare + ": " + changereason.FirstLine(cmp.Or(a.Error, b.Error))
		default:
			if pair := compared(b, a); pair.before == pair.after {
				v.Affected = false
			} else {
				v.pair = &pair
			}
		}
		verdicts[i] = v
	}
	return verdicts
}

// notAdded gives the checks of a module the base could not load their reason.
// The base has none of them, and that does not say the change adds them.
func notAdded(verdicts []verdict, before checkPlan) {
	unloaded := before.unloaded()
	for i := range verdicts {
		v := &verdicts[i]
		if _, ok := before[v.Key]; !ok && unloaded[v.Item.ModuleName] {
			v.Reason = changereason.NotLoadedBefore
		}
	}
}

// removedChecks lists the keys of the checks the base plan has, and neither
// the changed plan nor the live workspace do: the checks the change removes.
// A check that stands for a module the base could not load is none, and the
// checks of a module the changed side cannot load are not known to be gone.
func removedChecks(before, after checkPlan, live []liveCheck) []string {
	unloaded := after.unloaded()
	var removed []string
	for key, value := range before {
		if _, ok := after[key]; ok {
			continue
		}
		module, _, _ := strings.Cut(key, "\x00")
		if value.Unloaded != "" || unloaded[module] {
			continue
		}
		if slices.ContainsFunc(live, func(l liveCheck) bool { return l.Key == key }) {
			continue
		}
		removed = append(removed, key)
	}
	slices.Sort(removed)
	return removed
}

// removedNote says how many checks the change removes, and names the first
// few: shown are their addresses, and total how many there are.
func removedNote(total int, shown []string) string {
	return fmt.Sprintf("The change removes %d %s: %s", total, plural(total, "check", "checks"), changereason.ListNamed(shown, total))
}

// pendingPairs lists, once each and in order, the pairs of objects the engine
// has to compare.
func pendingPairs(verdicts []verdict) []handlePair {
	var pairs []handlePair
	seen := map[handlePair]bool{}
	for _, v := range verdicts {
		if v.pair != nil && !seen[*v.pair] {
			seen[*v.pair] = true
			pairs = append(pairs, *v.pair)
		}
	}
	return pairs
}

// objectPairs lists the pairs of objects of the differences that say what
// changed in them, once each.
func objectPairs(answers map[handlePair]recipeAnswer) []handlePair {
	var pairs []handlePair
	seen := map[handlePair]bool{}
	for _, answer := range answers {
		for _, d := range answer.Differences {
			if d.Kind != "objects" || d.Lazy || d.A == "" || d.B == "" {
				continue
			}
			pair := handlePair{before: d.A, after: d.B}
			if !seen[pair] {
				seen[pair] = true
				pairs = append(pairs, pair)
			}
		}
	}
	slices.SortFunc(pairs, func(a, b handlePair) int {
		return strings.Compare(a.before+" "+a.after, b.before+" "+b.after)
	})
	return pairs
}

// resolve settles the checks that were left to the engine, with its answers and
// what was read from the objects they name.
func resolve(verdicts []verdict, answers map[handlePair]recipeAnswer, facts map[handlePair]objectFacts, changed []string) {
	for i := range verdicts {
		v := &verdicts[i]
		if v.pair == nil {
			continue
		}
		answer, ok := answers[*v.pair]
		v.pair = nil
		switch {
		case !ok:
			v.Reason = changereason.CannotCompare + ": the engine gave no answer"
		case answer.Error != "":
			v.Reason = changereason.CannotCompare + ": " + changereason.FirstLine(answer.Error)
		case answer.Same:
			v.Affected = false
		default:
			v.Reason = changereason.Explain(answer.Differences, answer.Truncated, func(d recipeDifference) objectFacts {
				return facts[handlePair{before: d.A, after: d.B}]
			}, changed)
		}
	}
}

// summary is the first line of the listing and of a run: how many checks the
// change affects.
func summary(affected, total int, change string) string {
	return fmt.Sprintf("%s of %s %s affected by %s", thousands(affected), thousands(total),
		plural(total, "check is", "checks are"), change)
}

// changeDescription names what changed, for the summary.
func changeDescription(mode affectedMode, paths []string) string {
	if mode == affectedChanged {
		return fmt.Sprintf("%d named %s", len(paths), plural(len(paths), "path", "paths"))
	}
	files := countFiles(paths)
	return fmt.Sprintf("%d changed %s", files, plural(files, "file", "files"))
}

// countFiles counts the files of a change. A change lists a directory that
// was added or removed as a whole by its own path, which ends with a slash: it
// is not counted where the files under it are listed too.
func countFiles(paths []string) int {
	n := 0
	for _, p := range paths {
		if strings.HasSuffix(p, "/") && slices.ContainsFunc(paths, func(other string) bool {
			return other != p && strings.HasPrefix(other, p)
		}) {
			continue
		}
		n++
	}
	return n
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// thousands writes n with a comma between each three digits.
func thousands(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + thousands(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
