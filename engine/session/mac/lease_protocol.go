package mac

const (
	// SafeReuseHeader indicates that the engine signals a clean completion
	// by closing the send side only after a verified shared action.
	SafeReuseHeader = "dagger-mac-safe-reuse"
	// SharedLeaseHeader identifies an allocation that uses that protocol.
	SharedLeaseHeader = "dagger-mac-shared-lease"
)
