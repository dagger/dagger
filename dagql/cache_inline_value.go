package dagql

import (
	"context"
	"fmt"
)

// walkInlineValues reads only held values and declared list/nullable structure.
// Separately attached items are ownership boundaries, not inline values. The
// items of a list of plain values are not visited (plainValueList).
func walkInlineValues(res AnyResult, frame *ResultCall, path PersistedRefPath, root bool, visit func(AnyResult, PersistedRefPath) error) error {
	if res == nil {
		return nil
	}
	if row := res.cacheSharedResult(); !root && row != nil && row.id != 0 {
		return nil
	}
	value, present := res.DerefValue()
	if !present || value == nil || value.Unwrap() == nil {
		return nil
	}
	if list, ok := value.Unwrap().(Enumerable); ok {
		if frame == nil || frame.Type == nil || frame.Type.Elem == nil {
			return fmt.Errorf("inline list: missing authoritative list call")
		}
		if plainValueList(list) {
			// No item of it has anything to visit.
			return nil
		}
		for i := 1; i <= list.Len(); i++ {
			item, err := list.NthValue(i, frame)
			if err != nil {
				return err
			}
			if err := walkInlineValues(item, persistedListItemCall(frame, i), path.Field("items").Index(i-1), false, visit); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(value, path)
}

// inlineValueAt never creates an identity or crosses an attached child row.
func inlineValueAt(res AnyResult, frame *ResultCall, path PersistedRefPath) (AnyResult, error) {
	if _, err := canonicalPath(path); err != nil {
		return nil, err
	}
	for len(path) > 0 {
		value, present := res.DerefValue()
		if !present || value == nil {
			return nil, fmt.Errorf("inline path enters absent value")
		}
		list, ok := value.Unwrap().(Enumerable)
		if !ok || frame == nil || frame.Type == nil || frame.Type.Elem == nil || len(path) < 2 || path[0].IsIndex || path[0].Field != "items" || !path[1].IsIndex {
			return nil, fmt.Errorf("invalid inline item path")
		}
		i := path[1].Index
		var err error
		res, err = list.NthValue(i+1, frame)
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, fmt.Errorf("inline path names null")
		}
		if row := res.cacheSharedResult(); row != nil && row.id != 0 {
			return nil, fmt.Errorf("inline path crosses result_ref")
		}
		frame = persistedListItemCall(frame, i+1)
		path = path[2:]
	}
	return res, nil
}

// The sync mode is only used outside graph locks. Capture, boot and import
// use the nonblocking mode.
func collectSnapshotOwnerLinks(ctx context.Context, self Typed, frame *ResultCall, forSync bool) ([]PersistedSnapshotRefLink, error) {
	if self == nil {
		return nil, nil
	}
	var links []PersistedSnapshotRefLink
	var versions capturedOutputVersions
	err := walkInlineValues(newDetachedResult(frame, self), frame, nil, true, func(value AnyResult, path PersistedRefPath) error {
		self := value.Unwrap()
		if reader, ok := self.(SnapshotOwnerReader); forSync && ok {
			_, local, err := reader.ReadSnapshotOwner(ctx)
			if err != nil {
				return err
			}
			// The reader collected these links under one publication guard.
			// Comparing with a later read would reject a coherent snapshot if
			// another writer published in between. That writer reconciles its
			// own links after this sync releases the row's leaseSyncMu.
			links = append(links, prefixSnapshotLinks(local, path)...)
			return nil
		}
		if version, ok := self.(PersistedOutputVersion); ok {
			if err := versions.record(version); err != nil {
				return err
			}
		}
		if provider, ok := self.(interface {
			PersistedSnapshotRefLinksChecked() ([]PersistedSnapshotRefLink, error)
		}); ok {
			local, err := provider.PersistedSnapshotRefLinksChecked()
			if err != nil {
				return err
			}
			links = append(links, prefixSnapshotLinks(local, path)...)
		} else if provider, ok := self.(PersistedSnapshotRefLinkProvider); ok {
			links = append(links, prefixSnapshotLinks(provider.PersistedSnapshotRefLinks(), path)...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := versions.check(); err != nil {
		return nil, err
	}
	seen := map[snapshotOwnerKey]bool{}
	for _, link := range links {
		key, err := snapshotLinkKey(link)
		if err != nil {
			return nil, err
		}
		if link.RefKey == "" || seen[key] {
			return nil, fmt.Errorf("invalid or duplicate scoped snapshot role")
		}
		seen[key] = true
	}
	return links, nil
}
