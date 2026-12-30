// Package cachetest builds small caches with the real Nix, for tests: `nix copy --to file://…` of
// paths added to a store of the test's own. It builds nothing, needs no daemon and reaches no
// network. NewBucket is for tests of a bucket instead: an S3 server in the test's process.
package cachetest

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/narinfo"
)

// Now is the time the caches are swept at. A cache's objects are created at Now until aged.
var Now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// Cache is a cache in a directory.
type Cache struct {
	Dir string

	t    *testing.T
	home string // holds the test's store and all that Nix keeps for a user
}

// New returns an empty cache.
func New(t *testing.T) *Cache {
	t.Helper()
	// Nix refuses a store under a symlink, which macOS's temporary directory is.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Cache{Dir: t.TempDir(), t: t, home: home}
}

// Add copies to the cache a store path of that name and content, with its closure, and returns it.
// Two paths of the same content and references have the same NAR.
func (c *Cache) Add(name, content string, references ...string) string {
	c.t.Helper()
	before := c.objects()
	storePath := c.Build(name, content, references...)
	c.Nix("copy", "--from", c.store(), "--to", "file://"+c.Dir, storePath)
	for key := range c.objects() {
		if _, ok := before[key]; !ok {
			c.AgeObject(key, 0)
		}
	}
	return storePath
}

// Build adds a store path as Add does, to the test's store and not to the cache.
func (c *Cache) Build(name, content string, references ...string) string {
	c.t.Helper()
	expr := `builtins.toFile "` + name + `" "` + content
	for _, ref := range references {
		expr += ` ${builtins.storePath "` + ref + `"}`
	}
	return c.Nix("eval", "--store", c.store(), "--impure", "--raw", "--expr", expr+`"`)
}

// Forget removes store paths from the test's store, and not from the cache. A path goes before its
// references, or with them.
func (c *Cache) Forget(storePaths ...string) {
	c.t.Helper()
	c.Nix(append([]string{"store", "delete", "--store", c.store()}, storePaths...)...)
}

// Env returns the environment for a Nix whose store is the test's.
func (c *Cache) Env() []string { return append(c.env(), "NIX_REMOTE="+c.store()) }

// Roots writes the roots file roots/<name>, of that age.
func (c *Cache) Roots(name string, age time.Duration, storePaths ...string) {
	c.t.Helper()
	file := filepath.Join(c.Dir, "roots", filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.Join(storePaths, "\n")+"\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	c.AgeObject("roots/"+name, age)
}

// Age sets the age of the narinfo and of the NAR of each store path.
func (c *Cache) Age(age time.Duration, storePaths ...string) {
	c.t.Helper()
	for _, p := range storePaths {
		c.AgeObject(c.Narinfo(p), age)
		c.AgeObject(c.NAR(p), age)
	}
}

// Narinfo returns the key of a store path's narinfo.
func (c *Cache) Narinfo(storePath string) string {
	c.t.Helper()
	key, err := narinfo.Key(storePath)
	if err != nil {
		c.t.Fatal(err)
	}
	return key
}

// NAR returns the key of the NAR a store path's narinfo names.
func (c *Cache) NAR(storePath string) string {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.Dir, c.Narinfo(storePath)))
	if err != nil {
		c.t.Fatal(err)
	}
	info, err := narinfo.Parse(data)
	if err != nil {
		c.t.Fatal(err)
	}
	return info.URL
}

// Remove deletes one object behind the sweep's back.
func (c *Cache) Remove(key string) {
	c.t.Helper()
	if err := os.Remove(filepath.Join(c.Dir, key)); err != nil {
		c.t.Fatal(err)
	}
}

// Has says whether the cache has an object.
func (c *Cache) Has(key string) bool {
	c.t.Helper()
	_, ok := c.objects()[key]
	return ok
}

// Snapshot returns every file with its content and modification time, to compare with another.
func (c *Cache) Snapshot() map[string]string {
	c.t.Helper()
	files := map[string]string{}
	for key, modified := range c.objects() {
		data, err := os.ReadFile(filepath.Join(c.Dir, key))
		if err != nil {
			c.t.Fatal(err)
		}
		files[key] = modified.String() + "\n" + string(data)
	}
	return files
}

// CheckFetches fails the test unless Nix can copy the store path's closure from the cache to an
// empty store.
func (c *Cache) CheckFetches(storePath string) {
	c.t.Helper()
	store, err := os.MkdirTemp(c.home, "fetched")
	if err != nil {
		c.t.Fatal(err)
	}
	c.Nix("copy", "--no-check-sigs", "--from", "file://"+c.Dir, "--to", store, storePath)
}

func (c *Cache) store() string { return filepath.Join(c.home, "store") }

// Nix runs Nix with none of the user's configuration, and returns its output.
func (c *Cache) Nix(args ...string) string {
	c.t.Helper()
	// A missing nix fails the test: a skip would pass CI having tested nothing.
	cmd := exec.CommandContext(c.t.Context(), "nix", args...)
	cmd.Dir = c.home
	cmd.Env = c.env()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		c.t.Fatalf("nix %q: %v\n%s", args, err, stderr.String())
	}
	return string(out)
}

// env has none of the user's configuration.
func (c *Cache) env() []string {
	return []string{
		"HOME=" + c.home,
		"TMPDIR=" + c.home,
		"NIX_CONF_DIR=" + c.home,
		"NIX_CONFIG=experimental-features = nix-command\nsubstituters =",
	}
}

// AgeObject sets the age of one object.
func (c *Cache) AgeObject(key string, age time.Duration) {
	c.t.Helper()
	created := Now.Add(-age)
	if err := os.Chtimes(filepath.Join(c.Dir, key), created, created); err != nil {
		c.t.Fatal(err)
	}
}

// objects returns the modification time of every file of the cache by its key.
func (c *Cache) objects() map[string]time.Time {
	c.t.Helper()
	objects := map[string]time.Time{}
	err := fs.WalkDir(os.DirFS(c.Dir), ".", func(key string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // vanished since the directory was read: a write's temporary file, for one
		}
		if err != nil {
			return err
		}
		objects[key] = info.ModTime()
		return nil
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return objects
}
