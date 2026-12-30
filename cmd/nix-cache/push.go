package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/firefly-engineering/nix-cache/internal/push"
)

// signingKeyVar is the environment variable that holds the secret key a push signs with.
const signingKeyVar = "NIX_CACHE_SIGNING_KEY"

// runPush is `nix-cache push`. What it pushed goes to out, and all else, Nix's output included, to
// errw.
func runPush(ctx context.Context, args []string, sys system, out, errw io.Writer) int {
	locks := newLocks(sys, errw)
	opts := push.Options{SigningKey: sys.getenv(signingKeyVar), TempDir: sys.tempDir, Log: errw}
	// Nix is given the key as a file.
	opts.Env = slices.DeleteFunc(slices.Clone(sys.environ), func(v string) bool {
		return strings.HasPrefix(v, signingKeyVar+"=")
	})
	var to, nix string
	var requirePaths bool
	flags := flag.NewFlagSet("push", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // fail says it
	required := map[string]*string{
		"to": &to, "repo": &opts.Roots.Repo, "ref": &opts.Roots.Ref, "commit": &opts.Roots.Commit,
		"job": &opts.Roots.Job, "run-id": &opts.ID,
	}
	for name, value := range required {
		flags.StringVar(value, name, "", "")
	}
	flags.StringVar(&nix, "nix", "nix", "")
	flags.BoolVar(&requirePaths, "require-paths", false, "")
	flags.Func("wait", "", ageInto(&locks.Wait))
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return say(out, usage, 0)
	} else if err != nil {
		return fail(errw, err, 2)
	}
	var missing []string
	for name, value := range required {
		if *value == "" {
			missing = append(missing, "--"+name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fail(errw, fmt.Errorf("push needs %s", strings.Join(missing, ", ")), 2)
	}
	rootsKey, err := opts.Roots.Key()
	if err != nil {
		return fail(errw, err, 2)
	}
	where, err := parseCache(to, sys)
	if err != nil {
		return fail(errw, err, 2)
	}
	opts.Store = where.nixURL

	text := strings.Join(flags.Args(), "\n")
	if flags.NArg() == 0 {
		if text, err = readAll(ctx, sys.in); err != nil {
			return fail(errw, fmt.Errorf("read the store paths: %w", err), 1)
		}
	}
	if opts.Paths, err = push.ParsePaths(text); err != nil {
		return fail(errw, err, 2)
	}
	if len(opts.Paths) == 0 {
		if requirePaths {
			return fail(errw, errors.New("no store path to push"), 1)
		}
		return say(errw, "nix-cache: no store path to push\n", 0)
	}

	if opts.Nix, err = findProgram(nix, sys); err != nil {
		return fail(errw, err, 1)
	}
	cache, closeCache, err := where.open()
	if err != nil {
		return fail(errw, err, 1)
	}
	defer closeCache()
	if opts.SigningKey == "" {
		locks.Note(signingKeyVar + " is not set: the paths are pushed with the signatures they have")
	}
	locks.Storage = cache
	if err := push.Push(ctx, locks, opts); err != nil {
		return fail(errw, err, 1)
	}
	return say(out, fmt.Sprintf("pushed: %d roots, in %s\n", len(opts.Paths), rootsKey), 0)
}

// findProgram returns the path of a program: a name is looked up as a shell does, and a path is
// relative to the working directory.
func findProgram(name string, sys system) (string, error) {
	if !strings.Contains(name, "/") {
		return sys.lookPath(name)
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(sys.dir, name)
	}
	return name, nil
}

// readAll reads r to its end, or until ctx is cancelled: a signal no longer ends the process by
// itself, which a person at a terminal would be left waiting for.
func readAll(ctx context.Context, r io.Reader) (string, error) {
	type result struct {
		data []byte
		err  error
	}
	read := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		read <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case got := <-read:
		return string(got.data), got.err
	}
}
