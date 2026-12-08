package artifact

type Matrix struct {
	Name        string   `field:"true" doc:"The full matrix name."`
	Description string   `field:"true" doc:"The shared description of the selected schema fields, or an empty string if their descriptions differ."`
	Dimensions  []string `field:"true" doc:"The sorted dimension identifiers for this matrix, including dimensions of empty collections."`
}
