package macexec

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/bazelbuild/remote-apis-sdks/go/pkg/filemetadata"
	"go.opentelemetry.io/otel/attribute"
)

const (
	workspaceInputHeaders = "input-headers"
	workspaceInputDigests = "input-digests"
	workspaceInputBlobs   = "input-blobs"
)

// PrepareWorkspaceTree describes an immutable directory as native REAPI
// files. The caller must keep the source mounted until execution completes.
func PrepareWorkspaceTree(ctx context.Context, src string) (*WorkspaceInput, error) {
	return prepareWorkspaceTree(ctx, func(ctx context.Context, add func(*tar.Header, digest.Digest, string) error) error {
		return visitWorkspaceInputs(ctx, src, func(h *tar.Header, name string) error {
			var dg digest.Digest
			if h.Typeflag == tar.TypeReg {
				file, err := os.Open(name)
				if err != nil {
					return err
				}
				dg, err = digest.NewFromReader(workspaceReader{ctx, file})
				if err := errors.Join(err, file.Close()); err != nil {
					return err
				}
			}
			return add(h, dg, name)
		})
	})
}

// PrepareInput reuses the digests and metadata of a captured workspace.
// The caller must keep the result mounted until execution completes.
func (t *WorkspaceTree) PrepareInput(ctx context.Context) (*WorkspaceInput, error) {
	return prepareWorkspaceTree(ctx, func(ctx context.Context, add func(*tar.Header, digest.Digest, string) error) error {
		type entry struct {
			record *workspaceRecord
			parts  []string
		}
		entries := make([]entry, 0, len(t.records))
		for i := range t.records {
			record := &t.records[i]
			var parts []string
			if record.Header.Name != "." {
				parts = strings.Split(record.Header.Name, "/")
			}
			entries = append(entries, entry{record, parts})
		}
		// Use the same order as the directory walk, including the choice of
		// which path holds the body when a file has multiple hard links.
		slices.SortFunc(entries, func(a, b entry) int { return slices.Compare(a.parts, b.parts) })
		links := make(map[string]string)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			h := entry.record.Header
			var dg digest.Digest
			var name string
			if h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeLink {
				file := t.fileRecord(entry.record)
				local := h.Name
				h = file.Header
				h.Name = local
				if first, ok := links[file.Header.Name]; ok {
					h.Typeflag, h.Linkname, h.Size = tar.TypeLink, first, 0
				} else {
					links[file.Header.Name] = local
					dg = digest.Digest{Hash: file.Hash, Size: h.Size}
					name = filepath.Join(t.root, workspaceBlobs, file.Hash)
				}
			}
			var attrs map[string]string
			for key, value := range h.PAXRecords {
				if _, ok := workspaceAttributeName(key); ok {
					if attrs == nil {
						attrs = make(map[string]string)
					}
					attrs[key] = value
				}
			}
			h.PAXRecords = attrs
			h.Xattrs = nil //nolint:staticcheck // Clear legacy attributes so tar cannot reintroduce filtered PAX entries.
			normalizeWorkspaceInputHeader(&h)
			if err := add(&h, dg, name); err != nil {
				return err
			}
		}
		return nil
	})
}

func prepareWorkspaceTree(ctx context.Context, visit func(context.Context, func(*tar.Header, digest.Digest, string) error) error) (_ *WorkspaceInput, rerr error) {
	ctx, span := startMacSpan(ctx, "Prepare Mac input tree")
	defer endMacSpan(span, &rerr)
	w, err := newWorkspaceInput()
	if err != nil {
		return nil, err
	}
	w.nativePayloads = make(map[digest.Digest]string)
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, w.Close())
		}
	}()
	pathsFile, err := os.Create(filepath.Join(w.dir, "input.paths"))
	if err != nil {
		return nil, err
	}
	defer func() { rerr = errors.Join(rerr, pathsFile.Close()) }()
	headersFile, err := os.Create(filepath.Join(w.dir, workspaceInputHeaders))
	if err != nil {
		return nil, err
	}
	defer func() { rerr = errors.Join(rerr, headersFile.Close()) }()
	digestsFile, err := os.Create(filepath.Join(w.dir, workspaceInputDigests))
	if err != nil {
		return nil, err
	}
	defer func() { rerr = errors.Join(rerr, digestsFile.Close()) }()
	paths := bufio.NewWriter(pathsFile)
	headersHash, digestsHash := sha256.New(), sha256.New()
	headers := bufio.NewWriter(io.MultiWriter(headersFile, headersHash))
	digests := bufio.NewWriter(io.MultiWriter(digestsFile, digestsHash))
	var entries int
	var payloadBytes int64
	err = visit(ctx, func(h *tar.Header, dg digest.Digest, name string) error {
		if err := writeWorkspacePath(paths, h); err != nil {
			return err
		}
		// A fresh writer writes the header and any PAX records, leaving the
		// file body and its padding for the worker to supply from CAS.
		if err := tar.NewWriter(headers).WriteHeader(h); err != nil {
			return err
		}
		entries++
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		if err := dg.Validate(); err != nil || dg.Size != h.Size {
			return fmt.Errorf("invalid digest for Mac input file %q: %s", h.Name, dg)
		}
		var raw [sha256.Size]byte
		if _, err := hex.Decode(raw[:], []byte(dg.Hash)); err != nil {
			return err
		}
		if _, err := digests.Write(raw[:]); err != nil {
			return err
		}
		if _, exists := w.nativePayloads[dg]; !exists {
			source, err := filepath.Abs(name)
			if err != nil {
				return err
			}
			alias := filepath.Join(w.dir, inputBlobPath(dg))
			if err := os.MkdirAll(filepath.Dir(alias), 0700); err != nil {
				return err
			}
			// These local aliases let the SDK upload directly from mounted
			// snapshots. The REAPI nodes themselves are regular files.
			if err := os.Symlink(source, alias); err != nil {
				return err
			}
			w.nativePayloads[dg] = source
		}
		payloadBytes += dg.Size
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := tar.NewWriter(headers).Close(); err != nil {
		return nil, err
	}
	if err := errors.Join(paths.Flush(), headers.Flush(), digests.Flush()); err != nil {
		return nil, err
	}
	hash := sha256.New()
	hash.Write([]byte("dagger-mac-workspace-tree-v1\x00"))
	scriptHash, simulatorHash := sha256.Sum256(workspaceScript), sha256.Sum256(simulatorScript)
	hash.Write(scriptHash[:])
	hash.Write(simulatorHash[:])
	hash.Write(headersHash.Sum(nil))
	hash.Write(digestsHash.Sum(nil))
	w.Digest = fmt.Sprintf("sha256:%x", hash.Sum(nil))
	span.SetAttributes(
		attribute.Int("dagger.io/mac.input.entries", entries),
		attribute.Int64("dagger.io/mac.input.payload.bytes", payloadBytes),
	)
	return w, nil
}

func inputBlobPath(dg digest.Digest) string {
	return filepath.Join(workspaceInputBlobs, dg.Hash[:2], dg.Hash)
}

type workspaceInputMetadata struct {
	filemetadata.Cache
	payloads map[string]*filemetadata.Metadata
}

func (c workspaceInputMetadata) Get(path string) *filemetadata.Metadata {
	if md, ok := c.payloads[path]; ok {
		return md
	}
	return c.Cache.Get(path)
}

func (w *WorkspaceInput) reapiInputs() ([]string, filemetadata.Cache) {
	inputs := []string{"input.paths", "workspace.pl", "simulator.pl"}
	if w.nativePayloads == nil {
		return append(inputs, "input.tar"), filemetadata.NewSingleFlightCache()
	}
	cache := workspaceInputMetadata{filemetadata.NewNoopCache(), make(map[string]*filemetadata.Metadata, len(w.nativePayloads))}
	inputs = append(inputs, workspaceInputHeaders, workspaceInputDigests)
	for dg := range w.nativePayloads {
		name := inputBlobPath(dg)
		cache.payloads[filepath.Join(w.dir, name)] = &filemetadata.Metadata{Digest: dg}
		inputs = append(inputs, name)
	}
	return inputs, cache
}
