// Package workspace transfers ordinary files between Linux and a Windows VM.
// Neither side follows links supplied by the other.
package workspace

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const MaxBytes int64 = 512 << 20

// Slash-separated paths are relative to the workspace on both platforms.
func Path(base, name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || path.IsAbs(name) {
		return "", fmt.Errorf("expected a relative Windows workspace path, got %q", name)
	}
	name = path.Join(base, name)
	if !valid(name) {
		return "", fmt.Errorf("invalid Windows workspace path %q", name)
	}
	return name, nil
}

func valid(name string) bool {
	if name == "." {
		return true
	}
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00<>\"|?*") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return false
		}
	}
	return true
}

// Windows normally treats names that differ only in case as the same entry.
type names map[string]string

func (seen names) add(name string) error {
	for name != "." {
		key := strings.ToUpper(name)
		if prev, ok := seen[key]; ok {
			if prev != name {
				return fmt.Errorf("the Windows path collision between %q and %q", prev, name)
			}
			return nil
		}
		seen[key] = name
		name = path.Dir(name)
	}
	return nil
}

func Pack(ctx context.Context, dir string, w io.Writer) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	out := tar.NewWriter(w)
	var total int64
	seen := names{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if !valid(name) || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return fmt.Errorf("cannot transfer %q to or from Windows", name)
		}
		if err := seen.add(name); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header := &tar.Header{Name: name, Mode: 0644, Size: info.Size()}
		if entry.IsDir() {
			header.Typeflag = tar.TypeDir
			header.Size = 0
			header.Mode = 0755
		}
		total += header.Size + 512
		if total > MaxBytes {
			return errors.New("the Windows workspace exceeds 512 MiB")
		}
		if err := out.WriteHeader(header); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		file, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.CopyN(out, file, info.Size())
		return err
	})
	if err != nil {
		return err
	}
	return out.Close()
}

func Extract(ctx context.Context, dir string, r io.Reader) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(io.LimitReader(r, MaxBytes))
	var total int64
	seen := names{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !valid(h.Name) || h.Name == "." || h.Size > MaxBytes-total {
			return errors.New("invalid Windows workspace archive")
		}
		if err := seen.add(h.Name); err != nil {
			return err
		}
		total += h.Size
		name, err := filepath.Localize(h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			// Replace the directory entry, never truncate the target of a link.
			if _, err := root.Lstat(name); err == nil {
				if err := root.Remove(name); err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			dst, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
			if err != nil {
				return err
			}
			_, err = io.CopyN(dst, tr, h.Size)
			if err = errors.Join(err, dst.Close()); err != nil {
				return err
			}
		default:
			return errors.New("workspaces on Windows only support files and directories")
		}
	}
}
