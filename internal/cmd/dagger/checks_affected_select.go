package daggercmd

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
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

// checkKey says which check of one side is which check of another: the module
// it belongs to, its path, and its coordinates. The address a check is shown by
// does not say it: the shortest address that tells a check apart is made against
// the other checks of its own side, so a check has another address once a
// change adds a check by the same name, and two checks have one address when
// a change removes one and adds the other.
func checkKey(module string, path []string, coordinates []coordinate) string {
	keys := make([]string, len(coordinates))
	for i, c := range coordinates {
		keys[i] = c.Dimension + "=" + c.Key
	}
	slices.Sort(keys)
	return strings.Join(append([]string{module, strings.Join(path, "/")}, keys...), "\x00")
}

// keyedCheck is a check as a plan reads it, by what makes its key.
type keyedCheck struct {
	ID          string
	ModuleName  string
	Path        []string
	Coordinates []coordinate
	LoadError   string
	// StartRank is the check's place in the engine's start order for its
	// side's list (see artifactExecutionItem.StartRank).
	StartRank int `json:"-"`
}

func (k keyedCheck) key() string { return checkKey(k.ModuleName, k.Path, k.Coordinates) }

// byCollections groups the checks by the collections they are in.
func byCollections(verdicts []verdict) [][]verdict {
	groups := map[string][]verdict{}
	for _, v := range verdicts {
		var dimensions []string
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

// notToldApart is the reason of checks a side cannot tell apart.
const notToldApart = "it cannot be told apart from another check"

// withoutDuplicates starts a side's plan from the checks it has. Checks that
// share a key are not told apart, so none of them is given a value: the plan
// has the reason for them, and the others are left to be built.
func withoutDuplicates(checks []keyedCheck) ([]keyedCheck, checkPlan) {
	count := make(map[string]int, len(checks))
	for _, c := range checks {
		count[c.key()]++
	}
	plan := make(checkPlan, len(checks))
	var unique []keyedCheck
	for _, c := range checks {
		if count[c.key()] > 1 {
			plan[c.key()] = checkValue{Item: c.ID, Error: notToldApart}
			continue
		}
		unique = append(unique, c)
	}
	return unique, plan
}

// handlePair is the objects two sides plan for one check.
type handlePair struct{ before, after string }

// recipeStep is one call on the way from a check's object to an input that
// differs.
type recipeStep struct {
	Call   string `json:"call"`
	Via    string `json:"via"`
	Module string `json:"module"`
}

// recipeDifference is one input where the recipes of two objects part, as
// Query.__recipeDifferences answers it.
type recipeDifference struct {
	Kind  string       `json:"kind"`
	Path  []recipeStep `json:"path"`
	Type  string       `json:"type"`
	A     string       `json:"a"`
	B     string       `json:"b"`
	Lazy  bool         `json:"lazy"`
	Arg   string       `json:"arg"`
	KindA string       `json:"kindA"`
	KindB string       `json:"kindB"`
	// Implicit says that the input is one the engine gives the call.
	Implicit bool `json:"implicit"`
	// Field says that the input is a field of an object of a module, and not
	// an argument of a call.
	Field bool   `json:"field"`
	CallA string `json:"callA"`
	CallB string `json:"callB"`
	Note  string `json:"note"`
}

// recipeAnswer is the answer for one pair.
type recipeAnswer struct {
	Same        bool               `json:"same"`
	Differences []recipeDifference `json:"differences"`
	Truncated   bool               `json:"truncated"`
	Error       string             `json:"error"`
}

// objectFacts is what reading a difference's two objects says.
type objectFacts struct {
	// Paths are the paths that differ between two directories, or the name of a
	// file that differs, as paths of the workspace.
	Paths []string
	// Module is a module's name.
	Module string
	// Sources are the directories of a module's own source and of the sources
	// of the modules it depends on, as paths of the workspace.
	Sources []string
}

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
	count := make(map[string]int, len(live))
	for _, l := range live {
		count[l.Key]++
	}
	verdicts := make([]verdict, len(live))
	for i, l := range live {
		v := verdict{Item: l.Item, Key: l.Key, Affected: true}
		b, inBefore := before[l.Key]
		a, inAfter := after[l.Key]
		switch {
		case count[l.Key] > 1:
			v.Reason = "cannot be compared: " + notToldApart
		case !inBefore && !inAfter:
			v.Reason = "cannot be compared: it is in neither plan"
		case !inBefore:
			v.Reason = onlyAfter
		case !inAfter:
			v.Reason = "cannot be compared: it is only in the base plan"
		case b.Error != "" || a.Error != "":
			v.Reason = "cannot be compared: " + firstLine(cmpOr(a.Error, b.Error))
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
			v.Reason = "cannot be compared: it could not be loaded before the change"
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
	return fmt.Sprintf("The change removes %d %s: %s", total, plural(total, "check", "checks"), listNamed(shown, total))
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// traceSuffix is what the client appends to an error it got from the engine.
var traceSuffix = regexp.MustCompile(`\s*\[traceparent:[0-9a-f-]+\]$`)

// firstLine is the first non-empty line of a message, without its ends and
// without the trace the client adds to an engine's error.
func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(traceSuffix.ReplaceAllString(strings.TrimSpace(line), "")); line != "" {
			return line
		}
	}
	return ""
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
			v.Reason = "cannot be compared: the engine gave no answer"
		case answer.Error != "":
			v.Reason = "cannot be compared: " + firstLine(answer.Error)
		case answer.Same:
			v.Affected = false
		default:
			v.Reason = explain(answer, facts, changed)
		}
	}
}

// showPaths is how many paths a reason names before it counts the rest.
const showPaths = 3

// workspaceDir is the path of the whole workspace in a change, which is a
// directory, as the other directories of a change end with a slash.
const workspaceDir = "./"

// explain says in a few words what a check depends on that changed, from the
// inputs where its objects differ. The words are about the check: they name
// what the change touched, and no object's identity.
func explain(answer recipeAnswer, facts map[handlePair]objectFacts, changed []string) string {
	r := &reasons{changed: changed}
	for _, d := range answer.Differences {
		switch d.Kind {
		case "objects":
			r.objects(d, facts[handlePair{before: d.A, after: d.B}])
		case "value":
			r.add(reasonCause, valueReason(d))
		case "call":
			r.addCall(d)
		}
	}
	reason := r.text()
	if reason == "" {
		reason = "changed, in a way that names no input"
	}
	if answer.Truncated {
		reason += "; and more"
	}
	return reason
}

// reasons are what the differences of one check say it depends on.
type reasons struct {
	changed []string
	// files are the paths that a difference can only be, and either are those
	// that it can be one of, each list for one path.
	files  []string
	either [][]string
	// parts are the reasons that are not about files. A cause is what the
	// engine says differs in a call, which is how a change to a module shows in
	// the checks that call it: it is said only where nothing says more.
	parts []reasonPart
	// others are the paths of directories that differ and that no file of the
	// change is: what the directory was made of from the workspace, such as a
	// file that a module writes, has another name.
	others []string
	// unnamed is what the check reads that differs, when nothing says where it
	// is: "directory" or "file".
	unnamed string
}

func (r *reasons) add(kind reasonKind, text string) {
	if !slices.Contains(r.parts, reasonPart{kind, text}) {
		r.parts = append(r.parts, reasonPart{kind, text})
	}
}

func (r *reasons) addChoices(choices [][]string) {
	for _, candidates := range choices {
		switch {
		case len(candidates) == 1:
			r.files = appendNew(r.files, candidates[0])
		case !slices.ContainsFunc(r.either, func(c []string) bool { return slices.Equal(c, candidates) }):
			r.either = append(r.either, candidates)
		}
	}
}

func (r *reasons) addCall(d recipeDifference) {
	if reason := callReason(d); strings.HasPrefix(reason, cannotCompare) {
		r.add(reasonNamed, reason)
	} else {
		r.add(reasonCause, reason)
	}
}

// objects adds what a pair of objects that differ says, from what reading the
// two of them found.
func (r *reasons) objects(d recipeDifference, fact objectFacts) {
	if d.CallA == failedCheckCall || d.CallB == failedCheckCall {
		// A check that could not be loaded is a check of the same type as one
		// that could, made by another field.
		r.add(reasonNamed, callReason(d))
		return
	}
	if involvesType(d.Type, "Secret") {
		// A pair of other types can differ by a secret on one side, and no handle
		// to it is given out to read the other with.
		r.add(reasonNamed, "a secret it uses changed")
		return
	}
	switch baseType(d.Type) {
	case "Directory":
		choices := workspacePaths(fact.Paths, r.changed)
		if len(choices) == 0 {
			r.unnamed = cmpOr(r.unnamed, "directory")
		}
		matched, unmatched := splitUnmatched(choices, r.changed)
		r.addChoices(matched)
		r.others = appendNew(r.others, unmatched...)
	case "File":
		name, choices := fileInWorkspace(fact.Paths, r.changed)
		switch {
		case name == "":
			r.unnamed = cmpOr(r.unnamed, "file")
		case choices == nil:
			r.add(reasonCause, fmt.Sprintf("depends on file `%s`, which changed", name))
		default:
			r.addChoices(choices)
		}
	case "Module":
		r.add(reasonModule, moduleReason(fact, r.changed))
	case "Workspace":
		r.add(reasonNamed, "takes the whole workspace")
	case "GitRepository", "GitRef", "GitCommit":
		// What a check reads of Git is the commit: it differs whenever HEAD does.
		r.add(reasonNamed, "takes the commit")
	default:
		r.add(reasonNamed, fmt.Sprintf("depends on a changed %s", baseType(d.Type)))
	}
}

// text joins the reasons: the files first, as they are what the reader can act
// on. A module that changed is the reason for what differs in the calls to it.
// What no name is known for says less than any reason that has one.
func (r *reasons) text() string {
	var lead []string
	if len(r.files) > 0 {
		lead = append(lead, "depends on "+listPaths(r.files))
	}
	for _, candidates := range r.either {
		lead = append(lead, "depends on "+orList(candidates))
	}
	if len(r.others) > 0 {
		lead = append(lead, "depends on a directory whose "+listPaths(r.others)+" changed")
	}
	changedModule := slices.ContainsFunc(r.parts, func(p reasonPart) bool { return p.kind == reasonModule })
	specific := len(lead) > 0 || slices.ContainsFunc(r.parts, func(p reasonPart) bool {
		return p.kind != reasonCause || !strings.HasPrefix(p.text, somethingChangedReason)
	})
	var texts []string
	for _, p := range r.parts {
		if p.kind == reasonCause && (changedModule || specific && strings.HasPrefix(p.text, somethingChangedReason)) {
			continue
		}
		texts = append(texts, p.text)
	}
	switch {
	case len(lead) > 0:
		texts = append(lead, texts...)
	case r.unnamed != "":
		texts = append([]string{fmt.Sprintf("depends on a %s that changed", r.unnamed)}, texts...)
	}
	return strings.Join(texts, "; ")
}

// reasonKind says what a reason is about.
type reasonKind int

const (
	// reasonNamed names what the check depends on.
	reasonNamed reasonKind = iota
	// reasonModule is a change to a module's code or settings.
	reasonModule
	// reasonCause is what differs in a call, as the engine says it.
	reasonCause
)

type reasonPart struct {
	kind reasonKind
	text string
}

// cannotCompare starts the reason of a check that could not be planned on a
// side: it says nothing of what changed, and nothing outweighs it.
const cannotCompare = "cannot be compared"

// splitUnmatched tells the paths of a directory that name a file or a directory
// of the change from those that name none, which workspacePaths leaves as they
// were named.
func splitUnmatched(choices [][]string, changed []string) (matched [][]string, unmatched []string) {
	if len(changed) == 0 {
		// Without the files of the change, nothing is known to match or not.
		return choices, nil
	}
	for _, candidates := range choices {
		if len(candidates) == 1 && !slices.Contains(changed, candidates[0]) {
			unmatched = append(unmatched, candidates[0])
			continue
		}
		matched = append(matched, candidates)
	}
	return matched, unmatched
}

// appendNew appends the values that the list does not hold yet.
func appendNew(list []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

// fileInWorkspace says where a file that differs is in the workspace. A file
// knows its name and not where it was read from, so the name goes through
// workspacePaths like the paths of a directory. It returns the name, and the
// choices of paths of the workspace it can be, which are none when nothing in
// the change is the file.
func fileInWorkspace(names []string, changed []string) (string, [][]string) {
	if len(names) != 1 {
		return "", nil
	}
	name := strings.TrimPrefix(path.Clean(names[0]), "./")
	choices := workspacePaths([]string{name}, changed)
	if len(choices) == 1 && len(choices[0]) == 1 && choices[0][0] == name && !slices.Contains(changed, name) {
		return name, nil
	}
	return name, choices
}

// moduleReason says what changed in a module. A changed module can mean its
// code, a module it depends on, or the settings it is given. The files that
// changed tell them apart: those under the module's own source or a
// dependency's name the code; otherwise the workspace's config file among the
// changed ones names the settings; otherwise there is only the module.
func moduleReason(fact objectFacts, changed []string) string {
	if fact.Module == "" {
		return "a module it uses changed"
	}
	if files := filesUnder(changed, fact.Sources); len(files) > 0 {
		return fmt.Sprintf("module `%s` changed in %s", fact.Module, listPaths(files))
	}
	if configs := configFiles(changed); len(configs) > 0 {
		return fmt.Sprintf("settings of module `%s` in %s", fact.Module, listPaths(configs))
	}
	return fmt.Sprintf("module `%s` changed", fact.Module)
}

// filesUnder lists the changed paths that are, or are in, one of the
// directories. A changed path that is a directory (it ends with a slash) counts
// when it holds one of them.
func filesUnder(changed, dirs []string) []string {
	var out []string
	for _, c := range changed {
		if c == workspaceDir {
			// The whole workspace changed: every directory has changed files in it.
			out = append(out, c)
			continue
		}
		for _, dir := range dirs {
			dir = strings.Trim(path.Clean(dir), "/")
			// A module at the root of the workspace holds every file: its code
			// cannot be told from the rest by where it is.
			if dir == "" || dir == "." {
				continue
			}
			if c == dir || strings.HasPrefix(c, dir+"/") || strings.HasSuffix(c, "/") && strings.HasPrefix(dir+"/", c) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// configFiles lists the changed paths that are a workspace's config file.
func configFiles(changed []string) []string {
	var out []string
	for _, c := range changed {
		if path.Base(c) == workspace.ConfigFileName {
			out = append(out, c)
		}
	}
	return out
}

// listPaths names the first few paths and counts the rest.
func listPaths(paths []string) string {
	shown := paths
	if len(shown) > showPaths {
		shown = shown[:showPaths]
	}
	return listNamed(shown, len(paths))
}

// listNamed names the paths that are shown, and counts the others of the total.
func listNamed(shown []string, total int) string {
	quoted := make([]string, len(shown))
	for i, p := range shown {
		quoted[i] = "`" + p + "`"
	}
	out := strings.Join(quoted, ", ")
	if total > len(shown) {
		out += fmt.Sprintf(" and %d more", total-len(shown))
	}
	return out
}

// orList names the first few paths as alternatives, and counts the rest.
func orList(paths []string) string {
	shown := paths
	if len(shown) > showPaths {
		shown = shown[:showPaths]
	}
	quoted := make([]string, len(shown))
	for i, p := range shown {
		quoted[i] = "`" + p + "`"
	}
	if len(paths) > len(shown) {
		return fmt.Sprintf("%s or %d more", strings.Join(quoted, ", "), len(paths)-len(shown))
	}
	if len(quoted) == 1 {
		return quoted[0]
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}

func valueReason(d recipeDifference) string {
	call, ok := holder(d)
	if d.Implicit || !ok || call.Module == "" {
		// An argument of a call of the engine's API is not something the reader
		// gave a check.
		return somethingChanged(d)
	}
	authored, ok := authoredCall(call.Call)
	if !ok {
		return somethingChanged(d)
	}
	name := "`" + authored + "`"
	switch {
	case d.Field && (d.KindA == "secret" || d.KindB == "secret"):
		return fmt.Sprintf("a secret field `%s` of %s changed", d.Arg, name)
	case d.Field:
		// What an object holds is not given to its function by the check: it is
		// said to change, and not to be taken or no longer taken.
		return fmt.Sprintf("field `%s` of %s changed", d.Arg, name)
	case d.KindA == "absent":
		return fmt.Sprintf("%s now takes `%s`", name, d.Arg)
	case d.KindB == "absent":
		return fmt.Sprintf("%s no longer takes `%s`", name, d.Arg)
	case d.KindA == "secret" || d.KindB == "secret":
		return fmt.Sprintf("a secret `%s` of %s changed", d.Arg, name)
	default:
		return fmt.Sprintf("`%s` of %s changed", d.Arg, name)
	}
}

// failedCheckCall is the call that stands for a check that could not be loaded.
const failedCheckCall = "Artifact.__failedCheck"

func callReason(d recipeDifference) string {
	switch {
	case d.CallA == failedCheckCall && d.CallB != failedCheckCall:
		return "cannot be compared: it could not be loaded before the change"
	case d.CallB == failedCheckCall && d.CallA != failedCheckCall:
		return "cannot be compared: it could not be loaded with the change"
	case d.CallA == d.CallB:
		return "changed, in a way that names no input"
	}
	// The calls are those of the engine's API, and the position of an item among
	// those it lists: nothing the reader can act on.
	return somethingChanged(d)
}

// holder is the call that holds a difference, the last of its path.
func holder(d recipeDifference) (recipeStep, bool) {
	if len(d.Path) == 0 {
		return recipeStep{}, false
	}
	return d.Path[len(d.Path)-1], true
}

// somethingChangedReason is the start of the reason for a difference that has
// no name the reader knows.
const somethingChangedReason = "depends on something that changed"

// somethingChanged is the reason for a difference that has no name the reader
// knows. It adds the function of a module that the difference was reached
// through, the nearest one, if the path names one.
func somethingChanged(d recipeDifference) string {
	for i := len(d.Path) - 1; i >= 0; i-- {
		if d.Path[i].Module == "" {
			continue
		}
		if authored, ok := authoredCall(d.Path[i].Call); ok {
			return fmt.Sprintf("%s, reached through `%s`", somethingChangedReason, authored)
		}
	}
	return somethingChangedReason
}

// generatorField is the start of the name of the hidden field that plans the
// generation function of a module: core.GeneratorFieldName.
const generatorField = "__generator_"

// authoredCall is the call a module's author wrote, as Type.function. A hidden
// field of the engine is never named: the one that plans a generation function
// is said as that function, and any other has no name.
func authoredCall(call string) (string, bool) {
	typeName, field, found := strings.Cut(call, ".")
	if !found {
		return call, true
	}
	if rest, ok := strings.CutPrefix(field, generatorField); ok && rest != "" {
		return typeName + "." + rest, true
	}
	if strings.HasPrefix(field, "__") {
		return "", false
	}
	return call, true
}

// involvesType reports whether either type of a pair of objects, as a
// difference names them, is the named one.
func involvesType(t, name string) bool {
	for _, half := range strings.Split(t, " / ") {
		if strings.Trim(half, "[]!") == name {
			return true
		}
	}
	return false
}

// baseType is a type's name without its list and non-null marks.
func baseType(t string) string {
	t, _, _ = strings.Cut(t, " / ")
	return strings.Trim(t, "[]!")
}

// workspacePaths gives, for each path a directory's difference names, the
// paths of the workspace it can be. A directory knows the paths inside itself
// and not where it was read from, so each path is matched against the files of
// the change: it is a changed file whose whole path ends in it. A path fits one
// file or several, and several are alternatives, as nothing says which of them
// the directory held. One fit is taken as the file. The reason then names a
// file the change really touched whose whole relative path fits; a directory
// that was transformed on its way, so that a file has another name in it, can
// fit a file by accident, which makes the wording wrong and never the selection,
// as the check is selected either way.
//
// The paths that fit a changed file hang off one base, possibly the root: the
// base is the one for which every one of them, put under it, is a changed file.
// Where several bases fit, a path is each of them put under it. A path that fits
// no changed file, such as a file the module derived from the others, is not
// held to a base: it cannot hide the ones that fit. It is a path under a
// directory the change names, if it is (a directory of the change ends with a
// slash), and when the change names only one directory, whatever differs is
// under it. A path nothing matches stays as it was named.
func workspacePaths(rel []string, changed []string) [][]string {
	var cleaned []string
	for _, p := range rel {
		p = strings.TrimPrefix(path.Clean(p), "./")
		if !slices.Contains(cleaned, p) {
			cleaned = append(cleaned, p)
		}
	}
	var choices [][]string
	add := func(candidates []string) {
		slices.Sort(candidates)
		candidates = slices.Compact(candidates)
		if !slices.ContainsFunc(choices, func(c []string) bool { return slices.Equal(c, candidates) }) {
			choices = append(choices, candidates)
		}
	}
	var dirs []string
	for _, c := range changed {
		if strings.HasSuffix(c, "/") {
			dirs = append(dirs, c)
		}
	}
	// underDirectories is what a path is when no changed file is it: the
	// directories of the change it is under, or the path itself.
	underDirectories := func(p string) []string {
		var matches []string
		for _, dir := range dirs {
			if dir == workspaceDir || strings.HasPrefix(p, dir) {
				matches = append(matches, dir)
			}
		}
		if len(matches) == 0 && len(changed) == 1 && len(dirs) == 1 {
			matches = dirs
		}
		if len(matches) == 0 {
			matches = []string{p}
		}
		return matches
	}
	var fitting, others []string
	for _, p := range cleaned {
		if fitsChangedFile(p, changed) {
			fitting = append(fitting, p)
		} else {
			others = append(others, p)
		}
	}
	if bases := changedBases(fitting, changed); len(bases) > 0 {
		for _, p := range fitting {
			candidates := make([]string, len(bases))
			for i, base := range bases {
				candidates[i] = path.Join(base, p)
			}
			add(candidates)
		}
	} else {
		others = cleaned
	}
	for _, p := range others {
		add(underDirectories(p))
	}
	slices.SortFunc(choices, slices.Compare)
	return choices
}

// fitsChangedFile reports whether a changed file is the path, or has it for the
// end of its path.
func fitsChangedFile(p string, changed []string) bool {
	return slices.ContainsFunc(changed, func(c string) bool {
		return c == p || strings.HasSuffix(c, "/"+p)
	})
}

// changedBases lists the bases under which every path is a changed file, for
// paths that each fit one. The
// base of a path that is a changed file as it is, is the root, which is the
// empty base.
func changedBases(paths []string, changed []string) []string {
	if len(paths) == 0 {
		return nil
	}
	isChanged := make(map[string]bool, len(changed))
	for _, c := range changed {
		isChanged[c] = true
	}
	var bases []string
	for _, c := range changed {
		var base string
		switch {
		case c == paths[0]:
		case strings.HasSuffix(c, "/"+paths[0]):
			base = strings.TrimSuffix(c, "/"+paths[0])
		default:
			continue
		}
		fits := !slices.Contains(bases, base)
		for _, p := range paths {
			fits = fits && isChanged[path.Join(base, p)]
		}
		if fits {
			bases = append(bases, base)
		}
	}
	slices.Sort(bases)
	return bases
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
