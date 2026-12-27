package dagql

// entryHolders are what an engine knows of other caches' copies of an entry: the
// Cloud's and its image's (cache_cloud_holding.go). An entry has one only once
// there is something to say of it. Guarded by egraphMu.
type entryHolders struct {
	cloud, image *holding
}

// holdersLocked returns res's holders, to change. Requires egraphMu for
// writing.
func (res *sharedResult) holdersLocked() *entryHolders {
	if res.holders == nil {
		res.holders = &entryHolders{}
	}
	return res.holders
}
