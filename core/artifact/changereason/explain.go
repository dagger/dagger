// Package changereason says in words why an artifact of a selection differs
// from the one in an earlier selection: what the change touched of the inputs on
// which the recipes of their two values part.
//
// It reads no engine state. The engine's artifact comparison and the CLI's own
// comparison, for engines that have none, both word their reasons with it.
package changereason

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql/recipediff"
)

// The reasons of artifacts that could not be compared.
const (
	// CannotCompare starts the reason of an artifact that could not be compared:
	// it says nothing of what changed, and nothing outweighs it.
	CannotCompare = "cannot be compared"
	// NotLoadedBefore is the reason of an artifact the baseline could not load.
	NotLoadedBefore = CannotCompare + ": it could not be loaded before the change"
	// NotLoadedWith is the reason of an artifact that could not be loaded with
	// the change.
	NotLoadedWith = CannotCompare + ": it could not be loaded with the change"
)

// Facts is what reading the two objects of a difference says.
type Facts struct {
	// Paths are the paths that differ between two directories, or the name of a
	// file that differs, as paths of the workspace.
	Paths []string
	// Module is a module's name.
	Module string
	// Sources are the directories of a module's own source and of the sources
	// of the modules it depends on, as paths of the workspace.
	Sources []string
}

// ShowPaths is how many paths a reason names before it counts the rest.
const ShowPaths = 3

// WorkspaceDir is the path of the whole workspace in a change, which is a
// directory, as the other directories of a change end with a slash.
const WorkspaceDir = "./"

// Explain says in a few words what an artifact depends on that changed, from
// the inputs where the recipes of its two values differ. The words are about the
// artifact: they name what the change touched, and no object's identity.
//
// facts reads what the two objects of a difference of kind "objects" say, and
// changed lists the paths of the workspace the change touches, where known: a
// path of a directory ends with a slash. truncated says that there were more
// differences than are given.
func Explain(differences []recipediff.Difference, truncated bool, facts func(recipediff.Difference) Facts, changed []string) string {
	r := &reasons{changed: changed}
	for _, d := range differences {
		switch d.Kind {
		case recipediff.Objects:
			r.objects(d, facts(d))
		case recipediff.Value:
			r.add(reasonCause, valueReason(d))
		case recipediff.Call:
			r.addCall(d)
		}
	}
	reason := r.text()
	if reason == "" {
		reason = "changed, in a way that names no input"
	}
	if truncated {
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

func (r *reasons) addCall(d recipediff.Difference) {
	if reason := callReason(d); strings.HasPrefix(reason, CannotCompare) {
		r.add(reasonNamed, reason)
	} else {
		r.add(reasonCause, reason)
	}
}

// objects adds what a pair of objects that differ says, from what reading the
// two of them found.
func (r *reasons) objects(d recipediff.Difference, fact Facts) {
	if d.CallA == failedCheckCall || d.CallB == failedCheckCall {
		// A check that could not be loaded is a check of the same type as one
		// that could, made by another field.
		r.add(reasonNamed, callReason(d))
		return
	}
	switch BaseType(d.Type) {
	case "ObservedDirectory":
		if d.Unread {
			r.add(reasonNamed, unreadReason)
			return
		}
		// A client can't read one, so the engine says what differs.
		fact.Paths = d.Paths
		fallthrough
	case "Directory":
		choices := workspacePaths(fact.Paths, r.changed)
		if len(choices) == 0 {
			r.unnamed = cmp.Or(r.unnamed, "directory")
		}
		matched, unmatched := splitUnmatched(choices, r.changed)
		r.addChoices(matched)
		r.others = appendNew(r.others, unmatched...)
	case "File":
		name, choices := fileInWorkspace(fact.Paths, r.changed)
		switch {
		case name == "":
			r.unnamed = cmp.Or(r.unnamed, "file")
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
		r.add(reasonNamed, fmt.Sprintf("depends on a changed %s", BaseType(d.Type)))
	}
}

// text joins the reasons: the files first, as they are what the reader can act
// on. A module that changed is the reason for what differs in the calls to it.
// What no name is known for says less than any reason that has one.
func (r *reasons) text() string {
	var lead []string
	if len(r.files) > 0 {
		lead = append(lead, "depends on "+ListPaths(r.files))
	}
	for _, candidates := range r.either {
		lead = append(lead, "depends on "+orList(candidates))
	}
	if len(r.others) > 0 {
		lead = append(lead, "depends on a directory whose "+ListPaths(r.others)+" changed")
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
func moduleReason(fact Facts, changed []string) string {
	if fact.Module == "" {
		return "a module it uses changed"
	}
	if files := filesUnder(changed, fact.Sources); len(files) > 0 {
		return fmt.Sprintf("module `%s` changed in %s", fact.Module, ListPaths(files))
	}
	if configs := configFiles(changed); len(configs) > 0 {
		return fmt.Sprintf("settings of module `%s` in %s", fact.Module, ListPaths(configs))
	}
	return fmt.Sprintf("module `%s` changed", fact.Module)
}

// filesUnder lists the changed paths that are, or are in, one of the
// directories. A changed path that is a directory (it ends with a slash) counts
// when it holds one of them.
func filesUnder(changed, dirs []string) []string {
	var out []string
	for _, c := range changed {
		if c == WorkspaceDir {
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

// ListPaths names the first few paths and counts the rest.
func ListPaths(paths []string) string {
	shown := paths
	if len(shown) > ShowPaths {
		shown = shown[:ShowPaths]
	}
	return ListNamed(shown, len(paths))
}

// ListNamed names the paths that are shown, and counts the others of the total.
func ListNamed(shown []string, total int) string {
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
	if len(shown) > ShowPaths {
		shown = shown[:ShowPaths]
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

func valueReason(d recipediff.Difference) string {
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
	case d.Field:
		// What an object holds is not given to its function by the check: it is
		// said to change, and not to be taken or no longer taken.
		return fmt.Sprintf("field `%s` of %s changed", d.Arg, name)
	case d.KindA == "absent":
		return fmt.Sprintf("%s now takes `%s`", name, d.Arg)
	case d.KindB == "absent":
		return fmt.Sprintf("%s no longer takes `%s`", name, d.Arg)
	default:
		return fmt.Sprintf("`%s` of %s changed", d.Arg, name)
	}
}

// failedCheckCall is the call that stands for a check that could not be loaded.
const failedCheckCall = "Artifact.__failedCheck"

func callReason(d recipediff.Difference) string {
	switch {
	case d.CallA == failedCheckCall && d.CallB != failedCheckCall:
		return NotLoadedBefore
	case d.CallB == failedCheckCall && d.CallA != failedCheckCall:
		return NotLoadedWith
	case d.CallA == d.CallB:
		return "changed, in a way that names no input"
	}
	// The calls are those of the engine's API, and the position of an item among
	// those it lists: nothing the reader can act on.
	return somethingChanged(d)
}

// holder is the call that holds a difference, the last of its path.
func holder(d recipediff.Difference) (recipediff.Step, bool) {
	if len(d.Path) == 0 {
		return recipediff.Step{}, false
	}
	return d.Path[len(d.Path)-1], true
}

// unreadReason is the reason for a check whose observed directory differs when
// the engine has no recorded reads of the check to compare: what the check
// reads of the files that changed is not known, and the reason does not say
// that it reads them.
const unreadReason = "no recorded reads are available for this comparison"

// somethingChangedReason is the start of the reason for a difference that has
// no name the reader knows.
const somethingChangedReason = "depends on something that changed"

// somethingChanged is the reason for a difference that has no name the reader
// knows. It adds the function of a module that the difference was reached
// through, the nearest one, if the path names one.
func somethingChanged(d recipediff.Difference) string {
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

// BaseType is a type's name without its list and non-null marks.
func BaseType(t string) string {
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
			if dir == WorkspaceDir || strings.HasPrefix(p, dir) {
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

// traceSuffix is what the client appends to an error it got from the engine.
var traceSuffix = regexp.MustCompile(`\s*\[traceparent:[0-9a-f-]+\]$`)

// FirstLine is the first non-empty line of a message, without its ends and
// without the trace the client adds to an engine's error.
func FirstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(traceSuffix.ReplaceAllString(strings.TrimSpace(line), "")); line != "" {
			return line
		}
	}
	return ""
}
