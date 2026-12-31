package dangv2

// For the tests that register a module through the engine's own API. They are
// outside this package, since core/schema, which installs that API, imports it.
var (
	InitDangModule           = initDangModule
	RunDangDirForModuleTypes = runDangDirForModuleTypes
	ContractTestSchema       = contractTestSchema
	WriteDangFiles           = writeDangFiles
)
