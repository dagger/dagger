package dagql

import "context"

// DescribePersistedParts describes the value's one part from its live value,
// as a File, a Directory and a Container do, unless cant is set, as when a
// transfer is pending.
func (v *completeBenchValue) DescribePersistedParts(_ context.Context, enc *PersistEncodeContext) (PersistedPartsDescription, bool, error) {
	if v.cant {
		return PersistedPartsDescription{}, false, nil
	}
	return PersistedPartsDescription{Complete: []PartDescriptor{{
		Address:    PersistedPartAddress{OutputPath: enc.path, Part: "snapshot"},
		Value:      &SnapshotValue{Kind: "directory"},
		SnapshotID: v.snapshot,
	}}}, true, nil
}
