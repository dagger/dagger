package main

import "crypto/rand"

// Dep is a module the probe calls. Its result changes whenever its body runs.
type Dep struct{}

// Pure reads nothing of the commit its module is loaded from.
func (m *Dep) Pure() string {
	return rand.Text()
}
