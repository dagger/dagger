package main

import "dagger/nested/internal/dagger"

type Nested struct{}

// Item is one of the module's own objects.
type Item struct {
	Name string `json:"name"`
}

// Strs returns a list of lists of strings whose items all differ.
func (m *Nested) Strs() [][]string {
	return [][]string{{"a", "b"}, {"c"}}
}

// Objs returns a list of lists of the module's own objects whose items all
// differ.
func (m *Nested) Objs() [][]*Item {
	return [][]*Item{{{Name: "a"}, {Name: "b"}}, {{Name: "c"}}}
}

// Files returns a list of lists of core files whose items all differ.
func (m *Nested) Files() [][]*dagger.File {
	file := func(name string) *dagger.File {
		return dag.Directory().WithNewFile(name+".txt", name).File(name + ".txt")
	}
	return [][]*dagger.File{{file("a"), file("b")}, {file("c")}}
}
