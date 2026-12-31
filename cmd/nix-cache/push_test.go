package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
	"github.com/firefly-engineering/nix-cache/internal/narinfo"
	"github.com/firefly-engineering/nix-cache/internal/push"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// pushSystem is the surroundings of a push to c, whose Nix has the test's store.
func pushSystem(t *testing.T, c *cachetest.Cache, stdin string) system {
	t.Helper()
	sys := testSystem(filepath.Dir(c.Dir))
	sys.environ = append(c.Env(), "PATH="+os.Getenv("PATH"))
	sys.lookPath = exec.LookPath
	sys.tempDir = t.TempDir()
	sys.in = strings.NewReader(stdin)
	return sys
}

// withVar adds a variable to the environment.
func withVar(sys system, name, value string) system {
	getenv := sys.getenv
	sys.getenv = func(n string) string {
		if n == name {
			return value
		}
		return getenv(n)
	}
	sys.environ = append(slices.Clone(sys.environ), name+"="+value)
	return sys
}

// pushArgs are the arguments of a push of commit to the cache to.
func pushArgs(to, commit string, more ...string) []string {
	return append([]string{
		"push", "--to", to, "--repo", "o/r", "--ref", "refs/heads/main",
		"--commit", commit, "--job", "job", "--run-id", "run-" + commit,
	}, more...)
}

func runIn(t *testing.T, sys system, args []string) (status int, out, errw string) {
	t.Helper()
	var o, e bytes.Buffer
	status = run(t.Context(), args, sys, &o, &e)
	return status, o.String(), e.String()
}

// fakeNix returns a program that runs script in place of Nix.
func fakeNix(t *testing.T, script string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "nix")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	return file
}

const rootsOf1 = "roots/o/r/refs/heads/main/1-job"

func readObject(t *testing.T, c *cachetest.Cache, key string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.Dir, key))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// checkEmpty fails the test if dir, which holds the signing key during a copy, holds anything.
func checkEmpty(t *testing.T, dir string) {
	t.Helper()
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("the temporary directory holds %v (%v)", left, err)
	}
}

func TestPush(t *testing.T) {
	t.Parallel()
	for _, stdin := range []bool{false, true} {
		c := cachetest.New(t)
		dep := c.Build("dep", "dep")
		a, b := c.Build("a", "a", dep), c.Build("b", "b")
		args, in := pushArgs("file://"+c.Dir, "1", a, b, a), ""
		if stdin {
			args, in = pushArgs(c.Dir, "1"), a+"\n\n"+b+"\n"+a
		}
		status, out, errw := runIn(t, pushSystem(t, c, in), args)
		if status != 0 || !strings.Contains(out, "pushed: 2 roots, in "+rootsOf1) {
			t.Fatalf("status %d, stdout %q, stderr %q", status, out, errw)
		}
		if got := readObject(t, c, rootsOf1); got != a+"\n"+b+"\n" {
			t.Errorf("the roots file holds %q", got)
		}
		for _, p := range []string{a, b, dep} {
			c.CheckFetches(p)
		}
		if c.Has("locks/push/run-1") {
			t.Error("the push left its lock")
		}
	}
}

func TestPushSigns(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	p := c.Build("signed", "signed")
	secret := strings.TrimSpace(c.Nix("key", "generate-secret", "--key-name", "test-1"))
	sys := withVar(pushSystem(t, c, p), signingKeyVar, secret)
	if status, _, errw := runIn(t, sys, pushArgs(c.Dir, "1")); status != 0 || strings.Contains(errw, "not set") {
		t.Fatalf("status %d, stderr %q", status, errw)
	}
	if info := readObject(t, c, c.Narinfo(p)); !strings.Contains(info, "\nSig: test-1:") {
		t.Errorf("the narinfo is not signed:\n%s", info)
	}
	checkEmpty(t, sys.tempDir)
}

func TestPushGivesNixTheRootsAndNoSecret(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	p := c.Build("p", "p")
	// The roots file and the lock are there when the copy starts, and the key only in a file.
	nix := fakeNix(t, `
test "$(cat "$CACHE/`+rootsOf1+`")" = "`+p+`" || { echo no roots file; exit 1; }
test -e "$CACHE/locks/push/run-1" || { echo no lock; exit 1; }
test "$(cat)" = "`+p+`" || { echo no path on stdin; exit 1; }
test "$AWS_SECRET_ACCESS_KEY" = "bucket secret" || { echo no credentials; exit 1; }
if env | grep "signing secret"; then exit 1; fi
echo "args: $*"
for arg; do case $arg in *secret-key=*) cat "$(echo "${arg#*secret-key=}" | sed s,%2F,/,g)";; esac; done | grep -q "signing secret" || exit 1
`)
	sys := withVar(pushSystem(t, c, p), signingKeyVar, "signing secret")
	sys = withVar(sys, "AWS_SECRET_ACCESS_KEY", "bucket secret")
	sys.environ = append(sys.environ, "CACHE="+c.Dir)
	status, _, errw := runIn(t, sys, pushArgs(c.Dir, "1", "--nix", nix))
	if status != 0 || !strings.Contains(errw, "copy --to file://"+c.Dir+"?secret-key=") {
		t.Errorf("status %d, stderr %q", status, errw)
	}
	if strings.Contains(errw, "bucket secret") || strings.Contains(errw, "signing secret") {
		t.Errorf("a secret is on the command line: %q", errw)
	}
	checkEmpty(t, sys.tempDir)
}

func TestFailedCopyLeavesNoLock(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	sys := withVar(pushSystem(t, c, c.Build("p", "p")), signingKeyVar, "key")
	status, out, errw := runIn(t, sys, pushArgs(c.Dir, "1", "--nix", fakeNix(t, "echo broken >&2; exit 3")))
	if status != 1 || out != "" || !strings.Contains(errw, "broken") || !strings.Contains(errw, "nix copy") {
		t.Errorf("status %d, stdout %q, stderr %q", status, out, errw)
	}
	if c.Has("locks/push/run-1") || !c.Has(rootsOf1) {
		t.Error("the push left its lock, or no roots file")
	}
	checkEmpty(t, sys.tempDir)
}

func TestPushGivesUpOnASweep(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	addLock(t, c, "locks/sweep", "someone", time.Minute)
	before := c.Snapshot()
	start := time.Now()
	status, _, errw := runIn(t, pushSystem(t, c, c.Build("p", "p")), pushArgs(c.Dir, "1", "--wait=200ms"))
	if status != 1 || !strings.Contains(errw, "nothing was pushed") || !strings.Contains(errw, "someone") {
		t.Errorf("status %d, stderr %q", status, errw)
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Error("the push did not wait")
	}
	if after := c.Snapshot(); len(after) != len(before) {
		t.Errorf("the push wrote: %v", after)
	}
}

func TestSignalledPushLeavesNoLock(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	p := c.Build("p", "p")
	temp := t.TempDir()
	started := filepath.Join(t.TempDir(), "started")
	nix := fakeNix(t, "touch "+started+"; exec sleep 60")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, pushArgs(c.Dir, "1", "--nix", nix, p)...) //nolint:gosec // the test itself
	cmd.Env = []string{asProgram + "=1", "TMPDIR=" + temp, signingKeyVar + "=key", "PATH=" + os.Getenv("PATH")}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			cmd.Process.Kill() //nolint:errcheck // the test has failed
			t.Fatal("the push did not start its copy")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("the push ended with %v, want status 1", err)
	}
	if c.Has("locks/push/run-1") {
		t.Error("the push left its lock")
	}
	checkEmpty(t, temp)
}

func TestSweepAfterTwoPushes(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	shared := c.Build("shared", "shared")
	older, newer := c.Build("older", "older", shared), c.Build("newer", "newer", shared)
	for commit, p := range map[string]string{"1": older, "2": newer} {
		if status, _, errw := runIn(t, pushSystem(t, c, p), pushArgs(c.Dir, commit)); status != 0 {
			t.Fatalf("push of %s: status %d, stderr %q", commit, status, errw)
		}
	}
	c.AgeObject(rootsOf1, 60*day)
	c.AgeObject(rootsOf2, 50*day)
	c.Age(50*day, shared, older, newer)
	gone := []string{c.Narinfo(older), c.NAR(older), rootsOf1}

	if status, _, errw := sweepCache(t, c, "--wait=0s", c.Dir); status != 0 {
		t.Fatalf("sweep: status %d, stderr %q", status, errw)
	}
	for _, key := range gone {
		if c.Has(key) {
			t.Errorf("%s is still there", key)
		}
	}
	if !c.Has(rootsOf2) {
		t.Error("the newer roots file is gone")
	}
	c.CheckFetches(newer)
}

const rootsOf2 = "roots/o/r/refs/heads/main/2-job"

func TestPushOfACachedRootNeedsNoLocalPath(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dep := c.Build("dep", "dep")
	cached, built := c.Build("cached", "cached", dep), c.Build("built", "built")
	if status, _, errw := runIn(t, pushSystem(t, c, cached), pushArgs(c.Dir, "1")); status != 0 {
		t.Fatalf("first push: status %d, stderr %q", status, errw)
	}
	c.Forget(cached, dep)
	roots := cached + "\n" + built + "\n"
	status, out, errw := runIn(t, pushSystem(t, c, roots), pushArgs(c.Dir, "2"))
	if status != 0 || !strings.Contains(out, "pushed: 2 roots") || !strings.Contains(errw, "1 of 2 roots") {
		t.Fatalf("status %d, stdout %q, stderr %q", status, out, errw)
	}
	if got := readObject(t, c, rootsOf2); got != roots {
		t.Errorf("the roots file holds %q, want %q", got, roots)
	}
	c.CheckFetches(built)

	// The second roots file alone keeps the closure that was not copied.
	c.Remove(rootsOf1)
	c.AgeObject(rootsOf2, 50*day)
	c.Age(50*day, dep, cached, built)
	if status, _, errw := sweepCache(t, c, "--wait=0s", c.Dir); status != 0 {
		t.Fatalf("sweep: status %d, stderr %q", status, errw)
	}
	c.CheckFetches(cached)
}

func TestPushCopiesARootWhoseClosureHasAHole(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	deep := c.Build("deep", "deep")
	dep := c.Build("dep", "dep", deep)
	root := c.Build("root", "root", dep)
	if status, _, errw := runIn(t, pushSystem(t, c, root), pushArgs(c.Dir, "1")); status != 0 {
		t.Fatalf("first push: status %d, stderr %q", status, errw)
	}
	c.Remove(c.Narinfo(deep)) // as a sweep that stopped partway does
	if status, _, errw := runIn(t, pushSystem(t, c, root), pushArgs(c.Dir, "2")); status != 0 {
		t.Fatalf("second push: status %d, stderr %q", status, errw)
	}
	c.CheckFetches(root)
}

func TestPushFetchesARootFromASubstituter(t *testing.T) {
	t.Parallel()
	c, substituter := cachetest.New(t), cachetest.New(t)
	root := substituter.Add("root", "root", substituter.Add("dep", "dep"))
	sys := pushSystem(t, c, root)
	sys.environ = append(sys.environ,
		"NIX_CONFIG=experimental-features = nix-command\nsubstituters = file://"+substituter.Dir+"?trusted=1")
	if status, _, errw := runIn(t, sys, pushArgs(c.Dir, "1")); status != 0 {
		t.Fatalf("status %d, stderr %q", status, errw)
	}
	c.CheckFetches(root)
}

func TestPushOfARootThatIsNowhere(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	root := c.Build("root", "root")
	c.Forget(root)
	status, out, errw := runIn(t, pushSystem(t, c, root), pushArgs(c.Dir, "1"))
	if status != 1 || out != "" || !strings.Contains(errw, root) {
		t.Errorf("status %d, stdout %q, stderr %q", status, out, errw)
	}
	if c.Has("locks/push/run-1") || !c.Has(rootsOf1) {
		t.Error("the push left its lock, or no roots file")
	}
}

func TestPushStopsAtANarinfoItCannotRead(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(file string) error{
		"cut short": func(file string) error { return os.WriteFile(file, []byte("StorePath: "), 0o600) },
		"unreadable": func(file string) error {
			return errors.Join(os.Remove(file), os.Mkdir(file, 0o700))
		},
		"of another path": func(file string) error {
			data, err := os.ReadFile(file) //nolint:gosec // the test's own file
			return errors.Join(err, os.WriteFile(file, bytes.Replace(data, []byte("-dep\n"), []byte("-other\n"), 1), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := cachetest.New(t)
			dep := c.Add("dep", "dep")
			root, narinfo := c.Add("root", "root", dep), c.Narinfo(dep)
			if err := spoil(filepath.Join(c.Dir, narinfo)); err != nil {
				t.Fatal(err)
			}
			nix := fakeNix(t, "echo Nix ran")
			status, out, errw := runIn(t, pushSystem(t, c, root), pushArgs(c.Dir, "1", "--nix", nix))
			if status != 1 || out != "" || !strings.Contains(errw, narinfo) || strings.Contains(errw, "Nix ran") {
				t.Errorf("status %d, stdout %q, stderr %q", status, out, errw)
			}
			if c.Has("locks/push/run-1") {
				t.Error("the push left its lock")
			}
		})
	}
}

func TestPushLooksInTheCacheUnderItsLock(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []string
	bucket := cachetest.NewBucket(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests = append(requests, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/cache/"))
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	})
	c := cachetest.New(t)
	root := c.Add("root", "root")
	st := storage.NewS3(bucket.Config)
	if err := st.Write(t.Context(), c.Narinfo(root), []byte(readObject(t, c, c.Narinfo(root)))); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	requests = nil
	mu.Unlock()

	sys := withVar(withVar(pushSystem(t, c, root), "AWS_ACCESS_KEY_ID", "id"), "AWS_SECRET_ACCESS_KEY", "secret")
	to := "s3://" + bucket.Config.Bucket + "?region=auto&endpoint=" + url.QueryEscape(bucket.Config.Endpoint)
	if status, _, errw := runIn(t, sys, pushArgs(to, "1", "--nix", fakeNix(t, "exit 1"))); status != 0 {
		t.Fatalf("status %d, stderr %q", status, errw)
	}
	mu.Lock()
	defer mu.Unlock()
	at := -1
	for _, want := range []string{
		"PUT locks/push/run-1", "PUT " + rootsOf1, "GET " + c.Narinfo(root), "DELETE locks/push/run-1",
	} {
		next := slices.Index(requests, want)
		if next <= at {
			t.Fatalf("%q is missing or out of order in %q", want, requests)
		}
		at = next
	}
}

func TestPushToABucket(t *testing.T) {
	t.Parallel()
	bucket := cachetest.NewBucket(t)
	c := cachetest.New(t)
	p := c.Build("p", "p")
	sys := pushSystem(t, c, p)
	sys = withVar(withVar(sys, "AWS_ACCESS_KEY_ID", "id"), "AWS_SECRET_ACCESS_KEY", "secret")
	sys = withVar(sys, signingKeyVar, strings.TrimSpace(c.Nix("key", "generate-secret", "--key-name", "test-1")))
	to := "s3://" + bucket.Config.Bucket + "?region=auto&endpoint=" + url.QueryEscape(bucket.Config.Endpoint)
	if status, _, errw := runIn(t, sys, pushArgs(to, "1")); status != 0 {
		t.Fatalf("status %d, stderr %q", status, errw)
	}
	st := storage.NewS3(bucket.Config)
	if data, err := st.Read(t.Context(), rootsOf1); err != nil || string(data) != p+"\n" {
		t.Errorf("the roots file holds %q (%v)", data, err)
	}
	if data, err := st.Read(t.Context(), c.Narinfo(p)); err != nil || !strings.Contains(string(data), "\nSig: test-1:") {
		t.Errorf("the narinfo is %q (%v), want it signed", data, err)
	}
	if locks, err := st.List(t.Context(), "locks/"); err != nil || len(locks) != 0 {
		t.Errorf("locks left: %v (%v)", locks, err)
	}

	// Nix remembers that the path was there. A sweep has deleted it since.
	if err := st.Delete(t.Context(), c.Narinfo(p)); err != nil {
		t.Fatal(err)
	}
	sys.in = strings.NewReader(p)
	if status, _, errw := runIn(t, sys, pushArgs(to, "2")); status != 0 {
		t.Fatalf("second push: status %d, stderr %q", status, errw)
	}
	if _, err := st.Read(t.Context(), c.Narinfo(p)); err != nil {
		t.Errorf("the second push skipped a path that is gone: %v", err)
	}
}

func TestPushOfNothing(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	if status, _, errw := runIn(t, pushSystem(t, c, "\n \n"), pushArgs(c.Dir, "1")); status != 0 || !strings.Contains(errw, "no store path") {
		t.Errorf("status %d, stderr %q", status, errw)
	}
	if status, _, errw := runIn(t, pushSystem(t, c, ""), pushArgs(c.Dir, "1", "--require-paths")); status != 1 || !strings.Contains(errw, "no store path") {
		t.Errorf("with --require-paths: status %d, stderr %q", status, errw)
	}
	if left := c.Snapshot(); len(left) != 0 {
		t.Errorf("the push wrote %v", left)
	}
}

func TestPushRefuses(t *testing.T) {
	t.Parallel()
	const p = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-p"
	for _, tc := range []struct {
		name   string
		args   []string
		status int
		err    string
	}{
		{"missing flags", []string{"push", "--to=c", "--ref=main", p}, 2, "--commit, --job, --repo, --run-id"},
		{"a repo with no owner", pushArgs("c", "1", "--repo=r", p), 2, "<owner>/<repo>"},
		{"a commit with a dash", pushArgs("c", "a-b", p), 2, "a-b"},
		{"a job with a slash", pushArgs("c", "1", "--job=a/b", p), 2, "a/b"},
		{"a ref that leaves its place", pushArgs("c", "1", "--ref=../../x", p), 2, "../../x"},
		{"a cache it cannot write", pushArgs("https://host", "1", p), 2, "https://host"},
		{"a bucket's unknown parameter", pushArgs("s3://bucket?parallel-compression=true", "1", p), 2, "parallel-compression"},
		{"a relative path", pushArgs("c", "1", "result"), 2, "result"},
		{"a file of a store path", pushArgs("c", "1", p+"/bin/p"), 2, "/bin/p"},
		{"an output of a derivation", pushArgs("c", "1", p+"^out"), 2, "^out"},
		{"a lock id with a slash", pushArgs(".", "1", "--run-id=a/b", p), 1, "a/b"},
		{"a Nix there is not", pushArgs(".", "1", "--nix=no-such-nix", p), 1, "no-such-nix"},
		{"an absent directory", pushArgs("absent", "1", p), 1, "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sys := testSystem(t.TempDir())
			sys.lookPath = func(name string) (string, error) {
				if name == "nix" {
					return "/nowhere/nix", nil
				}
				return "", errors.New("not found: " + name)
			}
			status, out, errw := runIn(t, sys, tc.args)
			if status != tc.status || out != "" || !strings.Contains(errw, tc.err) {
				t.Errorf("status %d, stdout %q, stderr %q, want %d and %q", status, out, errw, tc.status, tc.err)
			}
			if left, err := os.ReadDir(sys.dir); err != nil || len(left) != 0 {
				t.Errorf("the push wrote %v (%v)", left, err)
			}
		})
	}
}

func TestCancelledReadOfPaths(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe() // a terminal nobody types at
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close() //nolint:errcheck // nothing is written
	sys := testSystem(t.TempDir())
	sys.in = r
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out, errw bytes.Buffer
	if status := run(ctx, pushArgs(".", "1"), sys, &out, &errw); status != 1 {
		t.Errorf("status %d, stderr %q", status, errw.String())
	}
}

// TestActionScript runs the action's script with a Nix that builds a nix-cache that prints its
// arguments.
func TestActionScript(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "action", "push.sh")
	if _, err := os.ReadFile(script); err != nil { // and makes the test's cached result depend on it
		t.Fatal(err)
	}
	pkg := t.TempDir()
	program := fakeNix(t, `printf '%s\n' "$@"; echo "stdin: $(cat)"`)
	if err := os.Mkdir(filepath.Join(pkg, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(program, filepath.Join(pkg, "bin", "nix-cache")); err != nil {
		t.Fatal(err)
	}
	nix := fakeNix(t, `if env | grep -q "a secret"; then exit 1; fi; echo `+pkg)

	runAction := func(env map[string]string) map[string]string {
		t.Helper()
		all := map[string]string{
			"PATH": filepath.Dir(nix) + ":" + os.Getenv("PATH"), "RUNNER_TEMP": t.TempDir(), "GITHUB_ACTION_PATH": root,
			"GITHUB_WORKFLOW": "CI: build / test", "GITHUB_JOB": "build", "GITHUB_REPOSITORY": "o/r",
			"GITHUB_REF": "refs/heads/main", "GITHUB_SHA": "c1", "GITHUB_RUN_ID": "7", "GITHUB_RUN_ATTEMPT": "1",
			"RUNNER_OS": "Linux", "RUNNER_ARCH": "X64", "PUSH_MATRIX": "null", "PUSH_NAME": "",
			"PUSH_PATHS": "/p", "PUSH_REQUIRE_PATHS": "false", "PUSH_CACHE": "s3://b?region=auto",
			"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "a secret", "NIX_CACHE_SIGNING_KEY": "a secret",
		}
		for name, value := range env {
			all[name] = value
		}
		cmd := exec.CommandContext(t.Context(), script) //nolint:gosec // the action's script
		for name, value := range all {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if !strings.Contains(string(out), "stdin: /p\n") || strings.Contains(string(out), "a secret") {
			t.Errorf("the action runs nix-cache with %s", out)
		}
		flags := map[string]string{}
		lines := strings.Split(string(out), "\n")
		for i, line := range lines[:len(lines)-1] {
			if strings.HasPrefix(line, "--") {
				flags[line] = lines[i+1]
			}
		}
		return flags
	}

	base := runAction(nil)
	for name, want := range map[string]string{
		"--to": "s3://b?region=auto", "--repo": "o/r", "--ref": "refs/heads/main", "--commit": "c1.7.1",
	} {
		if base[name] != want {
			t.Errorf("%s is %q, want %q", name, base[name], want)
		}
	}
	if job := base["--job"]; !strings.HasPrefix(job, "build-Linux-X64-") || strings.Contains(job, "/") {
		t.Errorf("--job is %q", job)
	}
	if _, required := base["--require-paths"]; required {
		t.Error("paths are required by default")
	}

	rootsKey := func(flags map[string]string) string {
		t.Helper()
		key, err := (push.RootsKey{
			Repo: flags["--repo"], Ref: flags["--ref"], Commit: flags["--commit"], Job: flags["--job"],
		}).Key()
		if err != nil {
			t.Fatalf("roots key for %v: %v", flags, err)
		}
		return key
	}

	// Two attempts or two runs of the same commit write different roots keys for the same job.
	retry := runAction(map[string]string{"GITHUB_RUN_ATTEMPT": "2"})
	rerun := runAction(map[string]string{"GITHUB_RUN_ID": "8"})
	if retry["--job"] != base["--job"] || rerun["--job"] != base["--job"] {
		t.Errorf("--job changed across attempts: base %q, retry %q, rerun %q", base["--job"], retry["--job"], rerun["--job"])
	}
	attemptKeys := map[string]bool{rootsKey(base): true, rootsKey(retry): true, rootsKey(rerun): true}
	if len(attemptKeys) != 3 {
		t.Errorf("three attempts of one commit wrote roots keys %v", attemptKeys)
	}

	next := runAction(map[string]string{"GITHUB_SHA": "c2", "GITHUB_RUN_ID": "8", "PUSH_REQUIRE_PATHS": "true"})
	if next["--job"] != base["--job"] {
		t.Errorf("--job is %q, then %q at the next commit", base["--job"], next["--job"])
	}
	if _, required := next["--require-paths"]; !required {
		t.Error("require-paths is lost")
	}

	jobs, ids := map[string]bool{base["--job"]: true}, map[string]bool{base["--run-id"]: true}
	others := []map[string]string{
		{"PUSH_MATRIX": `{"system":"a"}`},
		{"PUSH_MATRIX": `{"system":"b"}`},
		{"GITHUB_WORKFLOW": "release"},
		{"PUSH_NAME": "docs"},
	}
	for _, env := range others {
		flags := runAction(env)
		jobs[flags["--job"]], ids[flags["--run-id"]] = true, true
	}
	if want := 1 + len(others); len(jobs) != want || len(ids) != want {
		t.Errorf("%d pushes of one commit have the jobs %v and the lock ids %v", want, jobs, ids)
	}
}

// actionDefaultCache reads the default value of the `cache` input from action.yml.
func actionDefaultCache(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../action.yml")
	if err != nil {
		t.Fatal(err)
	}
	inCache := false
	for line := range strings.Lines(string(raw)) {
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "  cache:" {
			inCache = true
			continue
		}
		if !inCache {
			continue
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "    ") {
			break
		}
		if val, ok := strings.CutPrefix(trimmed, "    default:"); ok {
			return strings.TrimSpace(val)
		}
	}
	t.Fatal("action.yml has no default for inputs.cache")
	return ""
}

func TestActionDefaultCache(t *testing.T) {
	t.Parallel()
	raw := actionDefaultCache(t)
	loc, err := parseCache(raw, testSystem("/work"))
	if err != nil {
		t.Fatalf("parseCache(%q): %v", raw, err)
	}
	if loc.bucket == nil || loc.bucket.Bucket != "nix-cache" || loc.bucket.Region != "auto" {
		t.Fatalf("bucket = %+v", loc.bucket)
	}
	q := loc.nixURL.Query()
	if got := q.Get("compression"); got != "zstd" {
		t.Errorf("compression = %q, want %q", got, "zstd")
	}
	if got := q.Get("compression-level"); got != "9" {
		t.Errorf("compression-level = %q, want %q", got, "9")
	}
}

// bucketURL returns the s3:// cache URL for an in-process test bucket.
func bucketURL(bucket *cachetest.Bucket) string {
	return "s3://" + bucket.Config.Bucket + "?region=auto&endpoint=" + url.QueryEscape(bucket.Config.Endpoint)
}

func TestPushPassesCompressionToNix(t *testing.T) {
	t.Parallel()
	const p = "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-p"
	for _, signingKey := range []string{"", "signing secret"} {
		name := "unsigned"
		if signingKey != "" {
			name = "signed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bucket := cachetest.NewBucket(t)
			toFile := filepath.Join(t.TempDir(), "to-url")
			nix := fakeNix(t, `
while [ "$#" -gt 0 ]; do
	if [ "$1" = "--to" ]; then
		printf '%s' "$2" > `+toFile+`
		exit 0
	fi
	shift
done
echo "no --to argument" >&2
exit 1
`)
			sys := testSystem(t.TempDir())
			sys.environ = []string{"PATH=" + os.Getenv("PATH"), "AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY=secret"}
			sys.tempDir = t.TempDir()
			sys.in = strings.NewReader(p)
			if signingKey != "" {
				sys = withVar(sys, signingKeyVar, signingKey)
			}
			to := bucketURL(bucket) + "&compression=zstd&compression-level=9"
			if status, _, errw := runIn(t, sys, pushArgs(to, "1", "--nix", nix)); status != 0 {
				t.Fatalf("status %d, stderr %q", status, errw)
			}
			raw, err := os.ReadFile(toFile)
			if err != nil {
				t.Fatalf("read recorded --to URL: %v", err)
			}
			got, err := url.Parse(string(raw))
			if err != nil {
				t.Fatalf("parse --to URL %q: %v", raw, err)
			}
			if got.Scheme != "s3" || got.Host != bucket.Config.Bucket {
				t.Errorf("store URL = %q, want s3://%s", got, bucket.Config.Bucket)
			}
			q := got.Query()
			if q.Get("compression") != "zstd" || q.Get("compression-level") != "9" {
				t.Errorf("query = %q, want compression=zstd and compression-level=9", got.RawQuery)
			}
			if q.Get("region") != "auto" || q.Get("endpoint") != bucket.Config.Endpoint {
				t.Errorf("query = %q, want region=auto and endpoint=%s", got.RawQuery, bucket.Config.Endpoint)
			}
			if (q.Get("secret-key") != "") != (signingKey != "") {
				t.Errorf("secret-key presence in %q did not match signingKey=%q", got.RawQuery, signingKey)
			}
		})
	}
}

func TestPushDefaultCompressionAndMixedSweep(t *testing.T) {
	t.Parallel()
	bucket := cachetest.NewBucket(t)
	c := cachetest.New(t)
	shared := c.Build("shared", "shared")
	keptXz := c.Build("kept-xz", "kept-xz", shared)
	deadXz := c.Build("dead-xz", "dead-xz")
	keptZst := c.Build("kept-zst", "kept-zst", shared)
	deadZst := c.Build("dead-zst", "dead-zst")

	// Start from the action's default cache URL, pointing only the bucket and endpoint at the test server.
	u, err := url.Parse(actionDefaultCache(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("endpoint", bucket.Config.Endpoint)
	u.Host = bucket.Config.Bucket
	u.RawQuery = q.Encode()
	toDefault := u.String()
	toPlain := bucketURL(bucket)

	pushTo := func(to, commit string, paths ...string) {
		t.Helper()
		sys := pushSystem(t, c, strings.Join(paths, "\n"))
		sys = withVar(withVar(sys, "AWS_ACCESS_KEY_ID", "id"), "AWS_SECRET_ACCESS_KEY", "secret")
		if status, _, errw := runIn(t, sys, pushArgs(to, commit)); status != 0 {
			t.Fatalf("push %s to %s: status %d, stderr %q", commit, to, status, errw)
		}
	}

	// Push both xz (plain) and zstd (default URL) closures 50 days ago so they are past the grace period.
	bucket.Advance(-50 * day)
	pushTo(toPlain, "1", keptXz, deadXz)
	pushTo(toDefault, "2", keptZst, deadZst)

	st := storage.NewS3(bucket.Config)
	checkCompression := func(storePath, wantComp, wantExt string) string {
		t.Helper()
		data, err := st.Read(t.Context(), c.Narinfo(storePath))
		if err != nil {
			t.Fatalf("read narinfo for %s: %v", storePath, err)
		}
		if !strings.Contains("\n"+string(data), "\nCompression: "+wantComp+"\n") {
			t.Errorf("%s narinfo lacks Compression: %s:\n%s", storePath, wantComp, data)
		}
		info, err := narinfo.Parse(data)
		if err != nil {
			t.Fatalf("parse narinfo for %s: %v", storePath, err)
		}
		if !strings.HasSuffix(info.URL, wantExt) {
			t.Errorf("%s URL = %q, want suffix %q", storePath, info.URL, wantExt)
		}
		if _, err := st.Read(t.Context(), info.URL); err != nil {
			t.Fatalf("read NAR %s for %s: %v", info.URL, storePath, err)
		}
		return info.URL
	}

	sharedNAR := checkCompression(shared, "xz", ".nar.xz")
	keptXzNAR := checkCompression(keptXz, "xz", ".nar.xz")
	deadXzNAR := checkCompression(deadXz, "xz", ".nar.xz")
	keptZstNAR := checkCompression(keptZst, "zstd", ".nar.zst")
	deadZstNAR := checkCompression(deadZst, "zstd", ".nar.zst")

	// A fresh push roots only keptXz and keptZst, leaving deadXz and deadZst unreachable.
	bucket.Advance(50 * day)
	pushTo(toDefault, "3", keptXz, keptZst)

	if status, _, errw := runIn(t, testSystem(t.TempDir()), []string{"sweep", "--wait=0s", toDefault}); status != 0 {
		t.Fatalf("sweep: status %d, stderr %q", status, errw)
	}

	for _, kept := range []string{
		c.Narinfo(shared), sharedNAR,
		c.Narinfo(keptXz), keptXzNAR,
		c.Narinfo(keptZst), keptZstNAR,
		"roots/o/r/refs/heads/main/3-job",
	} {
		if _, err := st.Read(t.Context(), kept); err != nil {
			t.Errorf("kept object %s is missing after sweep: %v", kept, err)
		}
	}
	for _, gone := range []string{
		c.Narinfo(deadXz), deadXzNAR,
		c.Narinfo(deadZst), deadZstNAR,
		rootsOf1, rootsOf2,
	} {
		if _, err := st.Read(t.Context(), gone); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("removed object %s still present: err = %v", gone, err)
		}
		if _, err := st.Read(t.Context(), "trash/"+gone); err != nil {
			t.Errorf("removed object trash/%s missing: %v", gone, err)
		}
	}
}
