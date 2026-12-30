// Package push copies closures to a cache, with the roots file that keeps them (docs/spec.md,
// section 5).
package push

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/lock"
	"github.com/firefly-engineering/nix-cache/internal/narinfo"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// RootsKey says which push a roots file is of.
type RootsKey struct {
	// Repo is <owner>/<repo>.
	Repo string
	// Ref may hold slashes.
	Ref    string
	Commit string
	// Job tells the push from the others of the commit. The same job of the next commit has the same.
	Job string
}

// Key returns the key of the roots file. It refuses parts that would make a key that reads as
// another push's.
func (k RootsKey) Key() (string, error) {
	owner, repo, _ := strings.Cut(k.Repo, "/")
	switch {
	case owner == "" || repo == "" || strings.Contains(repo, "/"):
		return "", fmt.Errorf("not an <owner>/<repo>: %q", k.Repo)
	case k.Ref == "":
		return "", errors.New("the ref is empty")
	// The first dash of the file's name ends the commit.
	case k.Commit == "" || strings.ContainsAny(k.Commit, "/-"):
		return "", fmt.Errorf("not a commit: %q", k.Commit)
	case k.Job == "" || strings.Contains(k.Job, "/"):
		return "", fmt.Errorf("not the name of a job, which has no slash: %q", k.Job)
	}
	key := storage.RootsPrefix + k.Repo + "/" + k.Ref + "/" + k.Commit + "-" + k.Job
	if path.Clean(key) != key || strings.ContainsFunc(key, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("not the key of a roots file: %q", key)
	}
	return key, nil
}

// Options are the parameters of a push.
type Options struct {
	Roots RootsKey
	// ID names the push's lock: see lock.Locks.Push.
	ID string
	// Paths are the roots: see ParsePaths.
	Paths []string
	// Store is the cache as Nix names it, without the signing key.
	Store *url.URL
	// SigningKey is the secret key itself, or empty to sign nothing.
	SigningKey string
	// Nix is the path of the program, and Env the environment it runs in, credentials included. A nil
	// Env would be this process's own.
	Nix string
	Env []string
	// TempDir is where the signing key is written, for as long as the copy runs. It is not empty.
	TempDir string
	// Log receives what Nix prints.
	Log io.Writer
}

// ParsePaths reads store paths, one per line, and returns the distinct ones in order. Blank lines
// are ignored. Anything else is an error: in a roots file, it would stop every sweep.
func ParsePaths(text string) ([]string, error) {
	var paths []string
	seen := map[string]bool{}
	for line := range strings.Lines(text) {
		p := strings.TrimSpace(line)
		if p == "" || seen[p] {
			continue
		}
		if _, err := narinfo.Hash(p); err != nil {
			return nil, err
		}
		if !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsFunc(path.Base(p), notInName) {
			return nil, fmt.Errorf("not a store path: %q", p)
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return paths, nil
}

// notInName says that a store path's name cannot hold r.
func notInName(r rune) bool {
	letter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
	return !letter && !strings.ContainsRune("+-._?=", r)
}

// Push takes a push's lock, writes the roots file, copies the closures of the paths, and releases
// the lock whatever happens. A path whose whole closure the cache holds is only written to the roots
// file: it need not be in the local store. Push fails having written nothing when a sweep outlasts
// the wait. A copy that fails leaves the roots file: what it did copy is kept like the rest.
func Push(ctx context.Context, locks lock.Locks, o Options) (err error) {
	key, err := o.Roots.Key()
	if err != nil {
		return err
	}
	held, err := locks.Push(ctx, o.ID)
	if err != nil {
		return fmt.Errorf("nothing was pushed: %w", err)
	}
	defer func() { err = errors.Join(err, held.Release(ctx)) }()

	roots := strings.Join(o.Paths, "\n") + "\n"
	if err := locks.Storage.Write(ctx, key, []byte(roots)); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	toCopy, err := notCached(ctx, locks.Storage, o.Paths)
	if err != nil {
		return fmt.Errorf("look for the roots in the cache: %w", err)
	}
	if cached := len(o.Paths) - len(toCopy); cached > 0 {
		locks.Note(fmt.Sprintf("the cache holds the closures of %d of %d roots: they are not copied", cached, len(o.Paths)))
	}
	if len(toCopy) == 0 {
		return nil
	}
	return nixCopy(ctx, o, toCopy)
}

// nixCopy runs `nix copy` on the store paths, given on its standard input: there may be more than a
// command line holds. Nix first fetches those that are not in the local store from its substituters,
// and fails naming the ones it cannot get.
func nixCopy(ctx context.Context, o Options, storePaths []string) (err error) {
	store := *o.Store
	if o.SigningKey != "" {
		dir, tempErr := os.MkdirTemp(o.TempDir, "nix-cache-") // only its owner can read it
		if tempErr != nil {
			return tempErr
		}
		defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
		file := filepath.Join(dir, "signing-key")
		if err := os.WriteFile(file, []byte(o.SigningKey), 0o600); err != nil {
			return err
		}
		if store.RawQuery != "" {
			store.RawQuery += "&"
		}
		// Nix does not read a + as a space.
		store.RawQuery += "secret-key=" + strings.ReplaceAll(url.QueryEscape(file), "+", "%20")
	}

	//nolint:gosec // the program is the caller's choice
	cmd := exec.CommandContext(ctx, o.Nix,
		"--extra-experimental-features", "nix-command", "copy", "--to", store.String(), "--stdin",
		// Nix remembers for weeks what a cache has: a sweep may have deleted it since.
		"--narinfo-cache-positive-ttl", "0")
	cmd.Env = o.Env
	cmd.Stdin = strings.NewReader(strings.Join(storePaths, "\n") + "\n")
	cmd.Stdout, cmd.Stderr = o.Log, o.Log
	// GitHub Actions kills a cancelled job after 10 seconds: Nix gets some of them to stop, and the
	// release of the lock the others.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nix copy: %w", err)
	}
	return nil
}
