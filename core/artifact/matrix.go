package artifact

type Matrix struct {
	Name        string `field:"true" doc:"The full matrix name."`
	Count       int    `field:"true" doc:"The number of selected artifacts in this matrix."`
	Description string `field:"true" doc:"The shared description of the selected items, or an empty string if their descriptions differ."`
}

// AddItem keeps the description shared by all items in the matrix.
func (m *Matrix) AddItem(description string) {
	if m.Count == 0 {
		m.Description = description
	} else if m.Description != description {
		m.Description = ""
	}
	m.Count++
}
