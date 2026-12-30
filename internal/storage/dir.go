package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// Dir is a directory: the cache Nix knows as file://<directory>. It touches nothing outside it,
// whatever the key.
type Dir struct {
	root *os.Root
}

var _ Storage = (*Dir)(nil)

// OpenDir opens an existing directory. The caller closes it.
func OpenDir(dir string) (*Dir, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Dir{root: root}, nil
}

// Close releases the directory.
func (d *Dir) Close() error { return d.root.Close() }

// tempPrefix starts the names, at the top of the directory, of the files not yet written whole.
const tempPrefix = ".tmp-"

// List implements Storage. It fails on anything but files and directories where it looks, a
// symlink for one: to leave it out would hide objects from the caller. A file's creation time is its
// modification time: the files of a cache are written once.
func (d *Dir) List(ctx context.Context, prefix string) ([]Object, error) {
	return d.list(ctx, prefix, true)
}

// ListTop implements Storage. It is as strict as List, about the top of the directory alone.
func (d *Dir) ListTop(ctx context.Context) ([]Object, error) { return d.list(ctx, "", false) }

// list walks what of the directory may hold the prefix, or only its top unless deep.
func (d *Dir) list(ctx context.Context, prefix string, deep bool) ([]Object, error) {
	var objects []Object
	err := fs.WalkDir(d.root.FS(), ".", func(key string, entry fs.DirEntry, err error) error {
		if err := errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		if entry.IsDir() {
			under := key + "/"
			if key != "." && (!deep || !strings.HasPrefix(under, prefix) && !strings.HasPrefix(prefix, under)) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is neither a file nor a directory", key)
		}
		if strings.HasPrefix(key, tempPrefix) || !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted since the walk saw it: another command's lock, for one
		}
		if err != nil {
			return err
		}
		objects = append(objects, Object{Key: key, Size: info.Size(), Created: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The walk sorts names within a directory, which is not the order of whole keys.
	slices.SortFunc(objects, func(a, b Object) int { return strings.Compare(a.Key, b.Key) })
	return objects, nil
}

// Read implements Storage.
func (d *Dir) Read(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.root.ReadFile(key)
}

// Write implements Storage.
func (d *Dir) Write(ctx context.Context, key string, data []byte) error {
	return d.writeThen(ctx, key, bytes.NewReader(data), d.root.Rename)
}

// Create implements Storage.
func (d *Dir) Create(ctx context.Context, key string, data []byte) error {
	// Unlike a rename, a link never replaces a file.
	return d.writeThen(ctx, key, bytes.NewReader(data), func(temp, key string) error {
		if err := d.root.Link(temp, key); err != nil {
			return err
		}
		return d.root.Remove(temp)
	})
}

// Copy implements Storage. A rename would keep the time of the source.
func (d *Dir) Copy(ctx context.Context, from, to string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := d.root.Open(from)
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // it is only read
	return d.writeThen(ctx, to, source, d.root.Rename)
}

// writeThen writes data to a temporary file and has move give it its key.
func (d *Dir) writeThen(ctx context.Context, key string, data io.Reader, move func(temp, key string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.root.MkdirAll(path.Dir(key), 0o755); err != nil {
		return err
	}
	temp := tempPrefix + rand.Text()
	if err := d.writeFile(temp, data); err != nil {
		return errors.Join(err, d.root.RemoveAll(temp))
	}
	if err := move(temp, key); err != nil {
		return errors.Join(err, d.root.RemoveAll(temp))
	}
	return nil
}

func (d *Dir) writeFile(name string, data io.Reader) (err error) {
	file, err := d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	_, err = io.Copy(file, data)
	return err
}

// Delete implements Storage.
func (d *Dir) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.root.Remove(key); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
