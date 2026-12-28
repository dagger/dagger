package protocol

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/hashutil"
)

// Two engines can run the same step and get different results. The names here
// tell such results apart.
//
// A value digest, V, names what an entry holds. The V of a step that follows
// from its inputs is its call key, K: the call hashed with each result that it
// refers to replaced by that result's V. Each run of a step that can differ has
// a V of its own, made from the name of the run.
//
// An entry is unbound while nothing says which run its value is of: its step
// can differ and hasn't run, or it follows from such an entry. Its V then names a
// run that only its engine knows of, so in a lookup it goes by its open name, O:
// its call hashed as K is, with O in place of V for each unbound input.

// RunName names a run by the entry that made it, in the engine cache that ran
// the work: that cache, the entry's number there, and the entry's replacement
// count there. Two names can be of one run, since the cache's ID has the release
// in it that the engine had when it gave the name: Value says whether they are.
type RunName struct {
	// Cache is the cache's ID as Hello.CacheID has it, "<uuid>@<pool>".
	Cache        CacheID `json:"cache"`
	Number       uint64  `json:"number"`
	Replacements uint64  `json:"replacements,omitempty"`
}

// Value is the V of the entries that hold the run. The cache's pool is no part
// of it: a cache keeps its entries and their numbers when its engine is
// upgraded, and their runs stay the same runs.
func (r RunName) Value() digest.Digest {
	cache, _, _ := strings.Cut(string(r.Cache), "@")
	// The numbers are formatted on the stack: a merge names a run for every row.
	var number, replacements [20]byte
	return hashutil.HashStrings("run", cache,
		string(strconv.AppendUint(number[:0], r.Number, 10)),
		string(strconv.AppendUint(replacements[:0], r.Replacements, 10)))
}

// String is the name as a span has it: "cache/number/replacements".
func (r RunName) String() string {
	return string(r.Cache) + "/" + strconv.FormatUint(r.Number, 10) + "/" + strconv.FormatUint(r.Replacements, 10)
}

// ParseRunName is String's inverse. The cache's ID is all that is before the
// last two slashes: it has a release in it, which can have slashes.
func ParseRunName(s string) (RunName, error) {
	rest, replacements, ok := cutLast(s)
	cache, number, ok2 := cutLast(rest)
	if !ok || !ok2 || cache == "" {
		return RunName{}, fmt.Errorf("run name %q is not cache/number/replacements", s)
	}
	run := RunName{Cache: CacheID(cache)}
	var err error
	if run.Number, err = strconv.ParseUint(number, 10, 64); err != nil {
		return RunName{}, fmt.Errorf("run name %q: %w", s, err)
	}
	if run.Replacements, err = strconv.ParseUint(replacements, 10, 64); err != nil {
		return RunName{}, fmt.Errorf("run name %q: %w", s, err)
	}
	return run, nil
}

func cutLast(s string) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

// EntryName is what an engine says that an entry of its own is called.
type EntryName struct {
	// Value is the entry's V. When it can be left out, the field that has the
	// name says.
	Value digest.Digest `json:"value,omitempty"`
	// Was is the V that the entry was made with, if Value is another: it took a
	// run, or follows from an entry that did.
	Was digest.Digest `json:"was,omitempty"`
	// Run is the run whose value the entry holds, if it took one: none for an
	// entry that holds its own, and for a step that follows from its inputs.
	Run *RunName `json:"run,omitempty"`
	// Unbound says that the entry is unbound. Nothing else but Mixed is set then.
	Unbound bool `json:"unbound,omitempty"`
	// Mixed says that the entry is closed for a mixed run, one that holds parts
	// of more than one, or was computed from such an entry. It is no copy of the
	// run that Value names.
	Mixed bool `json:"mixed,omitempty"`
}

// Adoption is an entry that took another's run, or follows from one that did,
// and is told of each time that renames it. An engine names it apart from what
// it says of entries otherwise, because an entry that takes a run and is never
// evaluated is in no span of its own.
type Adoption struct {
	Number       uint64 `json:"number"`
	Replacements uint64 `json:"replacements"`
	// Value is the V that the entry has since.
	Value digest.Digest `json:"value"`
	// Was is the V that it gave up for Value, if the engine knows it.
	Was digest.Digest `json:"was,omitempty"`
	// Run is the run that it took. It is nil for an entry that follows from one
	// that took a run.
	Run *RunName `json:"run,omitempty"`
	// Unbound says that Value names nothing that the entry holds, though calls
	// were asked over it: the entry still stands on a step that hasn't run, or it
	// had Value only until a step below it was named again, or it has gone or
	// been replaced since.
	Unbound bool `json:"unbound,omitempty"`
}

const adoptionUnbound = "/unbound"

// String is the adoption as a span has it: "number/replacements/V", then "/Was"
// if there is one, then "/" and the run's own name if it took a run, and then
// "/unbound" if it is. An unknown Was keeps its place, empty, before a run.
func (a Adoption) String() string {
	s := strconv.FormatUint(a.Number, 10) + "/" + strconv.FormatUint(a.Replacements, 10) + "/" + a.Value.String()
	if a.Was != "" || a.Run != nil {
		s += "/" + a.Was.String()
	}
	if a.Run != nil {
		s += "/" + a.Run.String()
	}
	if a.Unbound {
		s += adoptionUnbound
	}
	return s
}

// ParseAdoption is String's inverse. Only the run's cache can have a slash in it,
// so what is before the run is read from the left, and the rest from the right.
func ParseAdoption(s string) (Adoption, error) {
	rest, unbound := strings.CutSuffix(s, adoptionUnbound)
	a := Adoption{Unbound: unbound}
	number, rest, _ := strings.Cut(rest, "/")
	replacements, rest, _ := strings.Cut(rest, "/")
	value, rest, more := strings.Cut(rest, "/")
	if value == "" {
		return Adoption{}, fmt.Errorf("adoption %q is not number/replacements/V", s)
	}
	a.Value = digest.Digest(value)
	var err error
	if a.Number, err = strconv.ParseUint(number, 10, 64); err != nil {
		return Adoption{}, fmt.Errorf("adoption %q: %w", s, err)
	}
	if a.Replacements, err = strconv.ParseUint(replacements, 10, 64); err != nil {
		return Adoption{}, fmt.Errorf("adoption %q: %w", s, err)
	}
	if !more {
		return a, nil
	}
	was, name, took := strings.Cut(rest, "/")
	if a.Was = digest.Digest(was); !took {
		if was == "" {
			return Adoption{}, fmt.Errorf("adoption %q has a place for a V that it lacks", s)
		}
		return a, nil
	}
	run, err := ParseRunName(name)
	if err != nil {
		return Adoption{}, fmt.Errorf("adoption %q: %w", s, err)
	}
	a.Run = &run
	return a, nil
}
