package contenthash

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"slices"
	"strings"

	cache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/layercopy"
	digest "github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
)

// ChecksumFiltered returns the digest that Checksum gives the root of the
// directory a copy of the directory root of ref makes when it applies filter,
// into an empty directory, without making the copy. The copy takes the files
// and directories the filter selects, with their attributes and content, and
// the digest of a directory is made of its entries' digests, which ref has
// already, so the selection is all that has to be worked out: by the copy's own
// matcher (layercopy.PathTree). rootHeader is the digest of the header of the
// empty directory the copy is made in (RootHeaderDigest), which the copy
// leaves as it is.
//
// A filter that reads files, as one with .gitignore rules does, is an error.
func ChecksumFiltered(ctx context.Context, ref cache.ImmutableRef, root string, filter layercopy.Filter, rootHeader digest.Digest) (digest.Digest, error) {
	if ref == nil {
		return "", errors.New("checksum filtered: nil snapshot")
	}
	md, ok := any(ref).(cache.RefMetadata)
	if !ok {
		return "", errors.Errorf("checksum metadata: unexpected ref type %T", ref)
	}
	cci, err := getDefaultManager().GetCacheContext(ctx, ensureOriginMetadata(md))
	if err != nil {
		return "", err
	}
	cc, ok := cci.(*cacheContext)
	if !ok {
		return "", errors.Errorf("checksum filtered: unexpected cache context %T", cci)
	}
	return cc.checksumFiltered(ctx, ref, root, filter, rootHeader)
}

// RootHeaderDigest returns the digest of the header of the root directory of
// m: its mode, owner and extended attributes.
func RootHeaderDigest(ctx context.Context, m cache.Mountable) (digest.Digest, error) {
	mnt := &mount{mountable: m}
	defer mnt.clean()
	mp, err := mnt.mount(ctx)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(mp)
	if err != nil {
		return "", err
	}
	return prepareDigest(mp, "", fi)
}

// filteredEntry is a file or directory of the tree a filter selects.
type filteredEntry struct {
	dir      bool
	children map[string]*filteredEntry
}

func (cc *cacheContext) checksumFiltered(ctx context.Context, mountable cache.Mountable, root string, filter layercopy.Filter, rootHeader digest.Digest) (digest.Digest, error) {
	if filter.Gitignore {
		return "", errors.New("checksum filtered: a .gitignore filter reads files")
	}
	m := &mount{mountable: mountable}
	defer m.clean()

	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.txn != nil {
		cc.commitActiveTransaction()
	}
	defer cc.saveInBackground()

	prefix, err := cc.scannedDirectory(ctx, m, root)
	if err != nil {
		return "", err
	}
	selected, err := cc.selection(prefix, filter)
	if err != nil {
		return "", err
	}

	txn := cc.tree.Txn()
	tree := txn.Root()
	var updated bool
	record := func(k []byte) (digest.Digest, error) {
		cr, upt, err := cc.checksum(ctx, tree, txn, m, k, false)
		if err != nil {
			return "", err
		}
		if upt {
			updated = true
		}
		return cr.Digest, nil
	}
	dgst, err := selected.digest(slices.Clone(prefix), rootHeader, record)
	if err != nil {
		return "", err
	}
	cc.tree = txn.Commit()
	cc.dirty = cc.dirty || updated
	return dgst, nil
}

// scannedDirectory scans the directory at root, if it was not scanned yet, and
// returns its key. The lock is held.
func (cc *cacheContext) scannedDirectory(ctx context.Context, m *mount, root string) ([]byte, error) {
	p := keyPath(root)
	scan, err := cc.needsScan(cc.tree.Root(), p, false)
	if err != nil {
		return nil, err
	}
	if scan {
		if err := cc.scanPath(ctx, m, p, false); err != nil {
			return nil, err
		}
	}
	prefix := convertPathToKey(p)
	if cr, ok := cc.tree.Root().Get(prefix); !ok || cr.Type != CacheRecordTypeDir {
		return nil, errors.Errorf("checksum filtered: %q is not a directory", root)
	}
	return prefix, nil
}

// selection returns what the filter selects of the scanned directory at
// prefix, by the copy's own matcher. The lock is held.
func (cc *cacheContext) selection(prefix []byte, filter layercopy.Filter) (*filteredEntry, error) {
	// What the directory holds, as the copy sees it: its files and links by
	// path, and its directories by path with a slash after it.
	var entries []string
	iter := cc.tree.Root().Iterator()
	if len(prefix) > 0 {
		iter.SeekPrefix(prefix)
	}
	below := append(slices.Clone(prefix), 0)
	for k, cr, ok := iter.Next(); ok; k, cr, ok = iter.Next() {
		if !bytes.Equal(k, prefix) && !bytes.HasPrefix(k, below) {
			continue
		}
		if len(k) > 0 && k[len(k)-1] == 0 {
			// The header of a directory.
			continue
		}
		rel := strings.TrimPrefix(convertKeyToPath(k[len(prefix):]), "/")
		if rel == "" {
			continue
		}
		if cr.Type == CacheRecordTypeDir {
			rel += "/"
		}
		entries = append(entries, rel)
	}
	files, dirs, err := layercopy.NewPathTree(entries).SelectedPaths("", filter)
	if err != nil {
		return nil, err
	}

	selected := &filteredEntry{dir: true, children: map[string]*filteredEntry{}}
	for _, f := range files {
		selected.add(f, false)
	}
	for _, d := range dirs {
		selected.add(d, true)
	}
	return selected, nil
}

// add puts the file or directory at rel in the tree, with the directories above it.
func (e *filteredEntry) add(rel string, dir bool) {
	node := e
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		isDir := dir || i < len(parts)-1
		child := node.children[part]
		if child == nil {
			child = &filteredEntry{dir: isDir}
			if isDir {
				child.children = map[string]*filteredEntry{}
			}
			node.children[part] = child
		}
		node = child
	}
}

// digest is what Checksum gives the entry at key, when the tree has only the
// entries of e: a file's is its record's, and a directory's is that of its
// header followed by its entries, each by its name and digest, in the order of
// their names. header is the digest of the directory's header, which is read
// from the tree when it is empty.
func (e *filteredEntry) digest(key []byte, header digest.Digest, record func(key []byte) (digest.Digest, error)) (digest.Digest, error) {
	if !e.dir {
		return record(key)
	}
	if header == "" {
		var err error
		header, err = record(append(slices.Clone(key), 0))
		if err != nil {
			return "", err
		}
	}
	h := sha256.New()
	h.Write([]byte{0})
	h.Write([]byte(header))
	names := make([]string, 0, len(e.children))
	for name := range e.children {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		childKey := append(slices.Clone(key), 0)
		childKey = append(childKey, name...)
		dgst, err := e.children[name].digest(childKey, "", record)
		if err != nil {
			return "", err
		}
		h.Write([]byte{0})
		h.Write([]byte(name))
		h.Write([]byte(dgst))
	}
	return digest.NewDigest(digest.SHA256, h), nil
}
