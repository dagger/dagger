package dagql

// SentBundle is what applying an engine's merged reply reads of the bundle the
// Cloud sent it: each row's Cloud entry, by ordinal, and the run its
// record named when the bundle was built. A sender keeps it in place of the
// bundle until the reply comes: a built bundle's row is about a kilobyte, and
// its record's compressed JSON is the store's own, which a replacement or a
// prune lets go of only once nothing else holds it.
type SentBundle struct {
	// entries are the rows' Cloud entries (TransferredValue.SenderNumber),
	// and runs the runs their records named (TransferredValue.served), nil
	// when none did, each in the rows' order.
	entries []uint64
	runs    []ServedRun
	// at is each row's place by its ordinal, for a bundle whose rows aren't
	// in ordinal order from 1; nil for one whose are.
	at map[TransferOrdinal]int
}

// Sent returns what applying a merged reply to the bundle reads of it
// (SentBundle).
func (b ValueBundle) Sent() SentBundle {
	sent := SentBundle{entries: make([]uint64, len(b.Values))}
	for i, value := range b.Values {
		sent.entries[i] = value.SenderNumber
		if value.served != nil {
			if sent.runs == nil {
				sent.runs = make([]ServedRun, len(b.Values))
			}
			sent.runs[i] = *value.served
		}
		if value.Ordinal != TransferOrdinal(i+1) && sent.at == nil {
			sent.at = make(map[TransferOrdinal]int, len(b.Values))
			for j, earlier := range b.Values[:i] {
				sent.at[earlier.Ordinal] = j
			}
		}
		if sent.at != nil {
			sent.at[value.Ordinal] = i
		}
	}
	return sent
}

// Len returns how many rows the bundle sent.
func (s SentBundle) Len() int {
	return len(s.entries)
}

// place returns the place of the sent row of ordinal, and whether the
// bundle sent one.
func (s SentBundle) place(ordinal TransferOrdinal) (int, bool) {
	if s.at != nil {
		i, ok := s.at[ordinal]
		return i, ok
	}
	i := int(ordinal) - 1
	return i, ordinal > 0 && i < len(s.entries)
}

// SenderNumber returns the Cloud entry of the sent row of ordinal (its
// TransferredValue.SenderNumber), and whether the bundle sent one.
func (s SentBundle) SenderNumber(ordinal TransferOrdinal) (uint64, bool) {
	i, ok := s.place(ordinal)
	if !ok {
		return 0, false
	}
	return s.entries[i], true
}

// Served returns the run that the record of the sent row of ordinal named when
// the bundle was built, for the caller to keep on the copy that the recipient
// stored from the row.
func (s SentBundle) Served(ordinal TransferOrdinal) ServedRun {
	i, ok := s.place(ordinal)
	if !ok || s.runs == nil {
		return ServedRun{}
	}
	return s.runs[i]
}
