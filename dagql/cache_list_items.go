package dagql

// A list whose value holds its items inline is read one position at a time
// (Result.NthValue), and each item read is a call (CallRequest.ListItem): the
// list's call with the position, on the list's entry as receiver. Its key
// holds the list's V, so two entries of one list recipe that hold different
// values give their items different keys.

// listItemRowValue returns the value a new item row holds. An item that
// refers to its own result gets a copy of the list's inline value, so that no
// two rows share the reference (ListItemReference). The reference to return
// is the one the cache sets to the row, or nil when the item holds none.
func listItemRowValue(val Typed) (Typed, HasResultReference) {
	if nullable, ok := val.(DynamicNullable); ok {
		if !nullable.Valid {
			return val, nil
		}
		inner, ref := listItemRowValue(nullable.Value)
		if ref == nil {
			return val, nil
		}
		nullable.Value = inner
		nullable.Elem = inner
		return nullable, ref
	}
	item, ok := val.(ListItemReference)
	if !ok {
		return val, nil
	}
	cp := item.CopyWithoutResultReference()
	ref, ok := cp.(HasResultReference)
	if !ok {
		return val, nil
	}
	return cp, ref
}
