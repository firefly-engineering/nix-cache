package cachetest_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

func TestHasToleratesConcurrentWrites(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dir, err := storage.OpenDir(c.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close() //nolint:errcheck // a temporary directory

	stop := make(chan struct{})
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(done)
		for range 200 {
			select {
			case <-stop:
				return
			default:
			}
			if err := dir.Write(t.Context(), "locks/sweep", []byte("holder\n")); err != nil {
				t.Errorf("Write: %v", err)
				return
			}
		}
	})
	defer func() {
		close(stop)
		wg.Wait()
	}()

	for {
		c.Has("locks/sweep")
		select {
		case <-done:
			if !c.Has("locks/sweep") {
				t.Error("locks/sweep is absent after writes")
			}
			return
		default:
		}
	}
}

func TestLeakedTempFileStaysVisible(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	const leaked = ".tmp-leaked"
	if err := os.WriteFile(filepath.Join(c.Dir, leaked), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !c.Has(leaked) {
		t.Errorf("Has(%q) = false, want true", leaked)
	}
	if _, ok := c.Snapshot()[leaked]; !ok {
		t.Errorf("Snapshot lacks %q", leaked)
	}
}
