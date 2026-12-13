package dagql

// ReadMetadata is what a field declares about how a call of it takes part in
// the reads that a module function's call records, so that the call can be
// answered again at another commit of the module's repository. dagql carries
// it from the field to the request that calls it and never names a field
// itself: the schema that installs the field decides.
type ReadMetadata struct {
	// PinCaller marks a field whose call dispatches module functions inside
	// the resolver, as Check.pass and Generator.changeset do. What it
	// returns depends on those functions' code and reads, which the calling
	// function's own record cannot replay, so the caller stays at the commit
	// it ran at, whether or not the receiver carries anything of its
	// revision.
	PinCaller bool
}
