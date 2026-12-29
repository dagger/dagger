package dagql

import "unique"

// The strings that many entries repeat, such as type names, descriptions and part
// address keys, are held as unique handles: one copy of the bytes, and eight
// bytes for each that has it.

// internString returns s's handle; the zero handle stands for "".
func internString(s string) unique.Handle[string] {
	if s == "" {
		return unique.Handle[string]{}
	}
	return unique.Make(s)
}

// handleString returns the string h stands for.
func handleString(h unique.Handle[string]) string {
	if h == (unique.Handle[string]{}) {
		return ""
	}
	return h.Value()
}
