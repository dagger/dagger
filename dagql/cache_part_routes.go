package dagql

// LazyOperationRoute is data-only. NeedsMetadata means a caller must finish
// metadata before asking for the concrete positional write set.
type LazyOperationRoute struct {
	Group            LazyGroupAddress
	WriteSet         []PersistedPartAddress
	HasLazyOperation bool
	NeedsMetadata    bool
	Delegation       *PartDelegation
	// Copies marks a group that runs none of the value's step, as a body
	// PartHost.RunCopy runs does: it copies parts the value has from
	// elsewhere.
	Copies bool
}

// PartDelegation authorizes one unchanged part from the exact recorded parent.
// It is runtime routing data, never a saved operation or an equivalence claim.
type PartDelegation struct {
	ParentResultID uint64
	Address        PersistedPartAddress
}

type PersistedPartRouter interface {
	RouteParts(PersistedPayloadVisit, PartKey) (LazyOperationRoute, error)
}

// PersistedPartDelegator says, from a result's call alone, that each part the
// result holds is its receiver's, unchanged, but own, its own parts: the
// calls whose parts its routes delegate (PartDelegation) once a record is
// captured. Such a result's own operation is its own parts' (Cache.Sync).
// every says that it holds every part of its receiver. It is false of a call
// that drops or covers one, as a Container's withoutMount does.
type PersistedPartDelegator interface {
	DelegatedParts(call *ResultCall) (receiver uint64, own []PartKey, every, ok bool)
}

// PersistedPartsRouter routes several parts of one payload, decoding the
// payload once: what RouteParts gives for each part, in order, with each
// part's error, but without its write set. A family routing a payload's
// parts one RouteParts at a time decodes the payload once per part.
type PersistedPartsRouter interface {
	RouteEachPart(PersistedPayloadVisit, []PartKey) ([]LazyOperationRoute, []error)
}

// routeEachPart routes parts of the payload v with router, without their
// write sets, decoding the payload once when the router can.
func routeEachPart(router PersistedPartRouter, v PersistedPayloadVisit, parts []PartKey) ([]LazyOperationRoute, []error) {
	if batch, ok := router.(PersistedPartsRouter); ok {
		return batch.RouteEachPart(v, parts)
	}
	routes, errs := make([]LazyOperationRoute, len(parts)), make([]error, len(parts))
	for i, part := range parts {
		routes[i], errs[i] = router.RouteParts(v, part)
		routes[i].WriteSet = nil
	}
	return routes, errs
}
