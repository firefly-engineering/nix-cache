package storage_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/storage"
)

func openDir(t *testing.T) (*storage.Dir, string) {
	t.Helper()
	root := t.TempDir()
	dir, err := storage.OpenDir(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	return dir, root
}

func TestDirCreationTimeIsTheFiles(t *testing.T) {
	t.Parallel()
	dir, root := openDir(t)
	if err := dir.Write(t.Context(), "nar/a.nar", nil); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "nar", "a.nar"), created, created); err != nil {
		t.Fatal(err)
	}
	if objects, err := dir.List(t.Context(), ""); err != nil || len(objects) != 1 || !objects[0].Created.Equal(created) {
		t.Errorf("List = %+v, %v, want one object created %v", objects, err, created)
	}
}

func TestDirHeedsItsContext(t *testing.T) {
	t.Parallel()
	dir, _ := openDir(t)
	if err := dir.Write(t.Context(), "a", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, read := dir.Read(ctx, "a")
	_, list := dir.List(ctx, "")
	for name, err := range map[string]error{
		"Read": read, "List": list, "Write": dir.Write(ctx, "a", nil),
		"Create": dir.Create(ctx, "b", nil), "Delete": dir.Delete(ctx, "a"), "Copy": dir.Copy(ctx, "a", "b"),
	} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v, want context.Canceled", name, err)
		}
	}
}

func TestDirStaysInside(t *testing.T) {
	t.Parallel()
	dir, root := openDir(t)
	outside := filepath.Join(filepath.Dir(root), "outside")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dir.Delete(t.Context(), "../outside"); err == nil {
		t.Error("Delete reached outside the directory")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error(err)
	}
}

func TestOpenDirNeedsADirectory(t *testing.T) {
	t.Parallel()
	if _, err := storage.OpenDir(filepath.Join(t.TempDir(), "absent")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenDir = %v, want fs.ErrNotExist", err)
	}
}

func TestDirHidesAnInterruptedWrite(t *testing.T) {
	t.Parallel()
	dir, root := openDir(t)
	const key = "roots/o/r/main/c-job"
	// A directory in the way of the key makes the write stop between its two steps.
	if err := os.MkdirAll(filepath.Join(root, key, "in-the-way"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := dir.Write(t.Context(), key, []byte("x")); err == nil {
		t.Fatal("Write replaced a directory")
	}
	// What a killed write leaves.
	if err := os.WriteFile(filepath.Join(root, ".tmp-killed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if objects, err := dir.List(t.Context(), ""); err != nil || len(objects) != 0 {
		t.Errorf("List = %+v, %v, want nothing", objects, err)
	}
}

func TestDirRefusesASymlink(t *testing.T) {
	t.Parallel()
	dir, root := openDir(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "roots")); err != nil {
		t.Fatal(err)
	}
	if objects, err := dir.List(t.Context(), ""); err == nil {
		t.Errorf("List = %+v, want an error: it cannot see what is behind the link", objects)
	}
}
