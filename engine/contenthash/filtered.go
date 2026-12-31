package contenthash

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"slices"
	"strings"

	cache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/layercopy"
	iradix "github.com/hashicorp/go-immutable-radix/v2"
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
// It answers only where the copy is known to have the digests ref has for what
// it selects, and is an error otherwise, for the caller to make the copy and
// hash it. That is the case for
//   - a filter that reads files, as one with .gitignore rules does;
//   - a selected entry with an extended attribute the digest counts, which the
//     copy may not keep: it leaves out the opaque markers of overlay layers, and
//     ignores an attribute it can't set;
//   - a selected name with a byte 0xff, which the checksum of a directory
//     mishandles when it skips what is below a directory;
//   - a selected entry whose digest is not a SHA-256, as a snapshot saved before
//     the engine's digests were so has them, which the copy would hash again;
//   - a selected file or symlink whose record does not say its digest covers
//     its content (CacheRecord.ContentHashed): the digest of a hard link whose
//     source a sync did not find is of its attributes alone, and the records an
//     older engine saved do not say.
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

	// The selection is most of the work, and it needs no lock: what it reads is
	// the tree as it was when the directory was scanned, which is not changed,
	// only replaced.
	tree, prefix, err := cc.scannedDirectory(ctx, m, root)
	if err != nil {
		return "", err
	}
	selected, err := selection(tree, prefix, filter)
	if err != nil {
		return "", err
	}

	cc.mu.Lock()
	defer cc.mu.Unlock()
	defer cc.saveInBackground()

	txn := cc.tree.Txn()
	records := txn.Root()
	var updated bool
	record := func(key []byte) (digest.Digest, error) {
		cr, upt, err := cc.checksum(ctx, records, txn, m, key, false)
		if err != nil {
			return "", err
		}
		if upt {
			updated = true
		}
		if cr.Digest.Algorithm() != digest.SHA256 {
			return "", errors.Errorf("checksum filtered: the digest of %q is a %s", convertKeyToPath(key), cr.Digest.Algorithm())
		}
		if (cr.Type == CacheRecordTypeFile || cr.Type == CacheRecordTypeSymlink) && !cr.ContentHashed {
			return "", errors.Errorf("checksum filtered: the digest of %q is not known to cover its content", convertKeyToPath(key))
		}
		return cr.Digest, nil
	}
	check := func(key []byte) error {
		path := convertKeyToPath(key)
		counted, err := cc.hasCountedXattr(ctx, m, path)
		if err != nil {
			return err
		}
		if counted {
			return errors.Errorf("checksum filtered: %q has an extended attribute the digest counts", path)
		}
		return nil
	}
	dgst, err := selected.digest(slices.Clone(prefix), rootHeader, record, check)
	if err != nil {
		return "", err
	}
	cc.tree = txn.Commit()
	cc.dirty = cc.dirty || updated
	return dgst, nil
}

// scannedDirectory scans the directory at root, if it was not scanned yet, and
// returns the tree of records, and the key of the directory in it.
func (cc *cacheContext) scannedDirectory(ctx context.Context, m *mount, root string) (*iradix.Node[*CacheRecord], []byte, error) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.txn != nil {
		cc.commitActiveTransaction()
	}
	defer cc.saveInBackground()

	p := keyPath(root)
	scan, err := cc.needsScan(cc.tree.Root(), p, false)
	if err != nil {
		return nil, nil, err
	}
	if scan {
		if err := cc.scanPath(ctx, m, p, false); err != nil {
			return nil, nil, err
		}
	}
	prefix := convertPathToKey(p)
	if cr, ok := cc.tree.Root().Get(prefix); !ok || cr.Type != CacheRecordTypeDir {
		return nil, nil, errors.Errorf("checksum filtered: %q is not a directory", root)
	}
	return cc.tree.Root(), prefix, nil
}

// selection returns what the filter selects of the directory at prefix in
// tree, by the copy's own matcher.
func selection(tree *iradix.Node[*CacheRecord], prefix []byte, filter layercopy.Filter) (*filteredEntry, error) {
	// What the directory holds, as the copy sees it: its files and links by
	// path, and its directories by path with a slash after it.
	var entries []string
	iter := tree.Iterator()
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
		if err := selected.add(f, false); err != nil {
			return nil, err
		}
	}
	for _, d := range dirs {
		if err := selected.add(d, true); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

// add puts the file or directory at rel in the tree, with the directories above it.
func (e *filteredEntry) add(rel string, dir bool) error {
	if strings.IndexByte(rel, 0xff) >= 0 {
		// The checksum of a directory skips what is below it by seeking past
		// the keys it starts with, up to the first with an 0xff after them,
		// which a name that starts with that byte is one of.
		return errors.Errorf("checksum filtered: %q has a byte 0xff", rel)
	}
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
	return nil
}

// digest is what Checksum gives the entry at key, when the tree has only the
// entries of e: a file's is its record's, and a directory's is that of its
// header followed by its entries, each by its name and digest, in the order of
// their names. header is the digest of the directory's header, which is read
// from the tree when it is empty. check is asked about each entry below the
// first, and its error is returned.
func (e *filteredEntry) digest(key []byte, header digest.Digest, record func(key []byte) (digest.Digest, error), check func(key []byte) error) (digest.Digest, error) {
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
		if err := check(childKey); err != nil {
			return "", err
		}
		dgst, err := e.children[name].digest(childKey, "", record, check)
		if err != nil {
			return "", err
		}
		h.Write([]byte{0})
		h.Write([]byte(name))
		h.Write([]byte(dgst))
	}
	return digest.NewDigest(digest.SHA256, h), nil
}

// hasCountedXattr reports whether the entry at path, from the root of the
// snapshot, has an extended attribute the digest of its header counts. It is
// answered once for each path, until the tree changes.
func (cc *cacheContext) hasCountedXattr(ctx context.Context, m *mount, path string) (bool, error) {
	if counted, ok := cc.xattrs[path]; ok {
		return counted, nil
	}
	mp, err := m.mount(ctx)
	if err != nil {
		return false, err
	}
	counted, err := pathHasCountedXattr(filepath.Join(mp, filepath.FromSlash(path)))
	if err != nil {
		return false, err
	}
	if cc.xattrs == nil {
		cc.xattrs = map[string]bool{}
	}
	cc.xattrs[path] = counted
	return counted, nil
}
