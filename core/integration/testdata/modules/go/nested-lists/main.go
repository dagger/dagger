package main

import (
	"context"
	"strings"

	"dagger/nested/internal/dagger"
)

type Nested struct{}

// Strs returns a list of lists of strings whose items all differ.
func (m *Nested) Strs() [][]string {
	return [][]string{{"a", "b"}, {"c"}}
}

// Item is one of the module's own objects.
type Item struct {
	Name string `json:"name"`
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

// Pair is one of the module's own objects. It holds a core file, so a list of
// pairs holds results as well as values.
type Pair struct {
	Name string       `json:"name"`
	File *dagger.File `json:"file"`
}

func pair(name string) *Pair {
	file := dag.Directory().WithNewFile(name+".txt", strings.ToUpper(name)).File(name + ".txt")
	return &Pair{Name: name, File: file}
}

// Owner holds a list and a list of lists of pairs in its fields. Its pairs all
// differ.
type Owner struct {
	Pairs []*Pair   `json:"pairs"`
	Grid  [][]*Pair `json:"grid"`
}

// Owner returns an owner with a list and a list of lists of pairs.
func (m *Nested) Owner() *Owner {
	return &Owner{
		Pairs: []*Pair{pair("p"), pair("q")},
		Grid:  [][]*Pair{{pair("a"), pair("b")}, {pair("c")}},
	}
}

// Describe reads the owner's list of lists in the SDK, from the owner the
// engine sends back, and writes each pair as its name and its file's contents.
// The step is part of the call's key and the answer starts with it, so that
// each step of a test reaches the SDK and is not answered from what an earlier
// step stored.
func (o *Owner) Describe(ctx context.Context, step string) (string, error) {
	rows := make([]string, 0, len(o.Grid))
	for _, row := range o.Grid {
		cells := make([]string, 0, len(row))
		for _, p := range row {
			contents, err := p.File.Contents(ctx)
			if err != nil {
				return "", err
			}
			cells = append(cells, p.Name+":"+contents)
		}
		rows = append(rows, strings.Join(cells, ","))
	}
	return step + ": " + strings.Join(rows, "|"), nil
}

// Batches is a collection whose items are read from the collection itself.
// Its stored List is named like the collection's list operation, and holds
// other items than that operation returns.
// +collection
type Batches struct {
	// +keys
	Names []string
	// List is stored state, not the collection's list operation.
	List []*Batch
}

// +get
func (b *Batches) Batch(name string) *Batch { return &Batch{Name: name} }

// Batch is one item of a collection.
type Batch struct{ Name string }

// Joined runs in the SDK, on the collection the engine sends back. It writes
// the collection's keys and the names of its stored list. The step works as it
// does for Describe.
func (b *Batches) Joined(step string) string {
	stored := make([]string, 0, len(b.List))
	for _, batch := range b.List {
		stored = append(stored, batch.Name)
	}
	return step + ": " + strings.Join(b.Names, ",") + " / " + strings.Join(stored, ",")
}

// Colls returns a list of collections whose keys all differ.
func (m *Nested) Colls() []*Batches {
	return []*Batches{
		{Names: []string{"a", "b"}, List: []*Batch{{Name: "stored-ab"}}},
		{Names: []string{"c"}, List: []*Batch{{Name: "stored-c"}}},
	}
}

// Colls2 returns collections of its own, read in the other order than Colls.
func (m *Nested) Colls2() []*Batches {
	return []*Batches{{Names: []string{"x", "y"}, List: []*Batch{{Name: "stored-xy"}}}}
}
