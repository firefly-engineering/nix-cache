package main

import (
	"bytes"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// doomed is a roots file any sweep of cacheToSweep removes.
const doomed = "roots/o/r/main/1-job"

// cacheToSweep returns a cache with something to remove.
func cacheToSweep(t *testing.T) *cachetest.Cache {
	t.Helper()
	c := cachetest.New(t)
	c.Roots("o/r/main/1-job", 100*day)
	c.Roots("o/r/main/2-job", day)
	return c
}

// addLock writes a lock of that age.
func addLock(t *testing.T, c *cachetest.Cache, key, holder string, age time.Duration) {
	t.Helper()
	file := filepath.Join(c.Dir, key)
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(holder+"\nx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	created := cachetest.Now.Add(-age)
	if err := os.Chtimes(file, created, created); err != nil {
		t.Fatal(err)
	}
}

func TestSweepLocks(t *testing.T) {
	t.Parallel()
	const push, sweep = "locks/push/7", "locks/sweep"
	for _, tc := range []struct {
		name string
		lock string
		age  time.Duration
		args []string
		// swept is whether the sweep goes on, and left whether the lock is still there after.
		swept, left bool
		says        []string
	}{
		{"a fresh push lock", push, 5 * time.Hour, []string{"--wait=0s"}, false, true, []string{"nothing was swept", push, "someone"}},
		{"a stale push lock", push, 7 * time.Hour, []string{"--wait=0s"}, true, false, []string{push, "someone", "removed"}},
		{"a push lock stale by --stale", push, time.Hour, []string{"--wait=0s", "--stale=30m"}, true, false, []string{"removed"}},
		{"another sweep", sweep, time.Hour, nil, false, true, []string{"nothing was swept", sweep, "someone"}},
		{"another sweep, told to break its lock", sweep, time.Hour, []string{"--break-lock"}, false, true, []string{"someone"}},
		{"a stale sweep lock", sweep, 7 * time.Hour, nil, false, true, []string{"someone", "stale", "--break-lock"}},
		{"a stale sweep lock, told to break it", sweep, 7 * time.Hour, []string{"--break-lock"}, true, false, []string{"someone", "removed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := cacheToSweep(t)
			addLock(t, c, tc.lock, "someone", tc.age)
			status, _, errw := sweepCache(t, c, append(tc.args, c.Dir)...)
			if swept := status == 0; swept != tc.swept || c.Has(doomed) == tc.swept {
				t.Errorf("status %d, %s is there: %v, want swept = %v", status, doomed, c.Has(doomed), tc.swept)
			}
			if c.Has(tc.lock) != tc.left {
				t.Errorf("%s is there: %v, want %v", tc.lock, c.Has(tc.lock), tc.left)
			}
			if tc.lock != sweep && c.Has(sweep) {
				t.Error("the sweep left its lock")
			}
			for _, want := range tc.says {
				if !strings.Contains(errw, want) {
					t.Errorf("stderr lacks %q: %s", want, errw)
				}
			}
		})
	}
}

func TestDryRunMindsNoLock(t *testing.T) {
	t.Parallel()
	c := cacheToSweep(t)
	addLock(t, c, "locks/sweep", "someone", 7*time.Hour)
	addLock(t, c, "locks/push/7", "someone", 7*time.Hour)
	if status, out, errw := sweepCache(t, c, "--dry-run", c.Dir); status != 0 || !strings.Contains(out, doomed) {
		t.Errorf("status %d, stdout %q, stderr %q", status, out, errw)
	}
	if !c.Has("locks/sweep") || !c.Has("locks/push/7") {
		t.Error("the dry run removed a lock")
	}
}

func TestFailedSweepLeavesNoLock(t *testing.T) {
	t.Parallel()
	c := cacheToSweep(t)
	c.Roots("o/r/main/3-job", 0, "not a store path")
	if status, _, errw := sweepCache(t, c, c.Dir); status != 1 {
		t.Errorf("status %d, stderr %q", status, errw)
	}
	if c.Has("locks/sweep") {
		t.Error("the sweep left its lock")
	}
}

func TestTwoSweepsStartedTogether(t *testing.T) {
	t.Parallel()
	c := cacheToSweep(t)
	// Keeps the one that runs from ending before the other starts.
	addLock(t, c, "locks/push/7", "someone", 0)
	synctest.Test(t, func(t *testing.T) {
		type result struct {
			status int
			errw   string
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				status, _, errw := sweepCache(t, c, c.Dir)
				results <- result{status, errw}
			}()
		}
		if r := <-results; r.status != 1 || !strings.Contains(r.errw, "locks/sweep is held by the test") {
			t.Errorf("the first to end has status %d, stderr %q, want it stopped by the other", r.status, r.errw)
		}
		if !c.Has("locks/sweep") || !c.Has(doomed) {
			t.Error("the other does not hold the lock and wait")
		}
		c.Remove("locks/push/7")
		if r := <-results; r.status != 0 {
			t.Errorf("the other has status %d, stderr %q", r.status, r.errw)
		}
	})
	if c.Has("locks/sweep") || c.Has(doomed) {
		t.Error("the sweep that ran left its lock, or removed nothing")
	}
}

func TestSignalledSweepLeavesNoLock(t *testing.T) {
	t.Parallel()
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			c := cacheToSweep(t)
			dir, err := storage.OpenDir(c.Dir)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close() //nolint:errcheck // a temporary directory
			// Created now by the system's clock, which the process reads: the sweep waits for it.
			if err := dir.Write(t.Context(), "locks/push/7", []byte("someone\n")); err != nil {
				t.Fatal(err)
			}

			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), self, "sweep", c.Dir)
			cmd.Env = []string{asProgram + "=1"}
			var errw bytes.Buffer
			cmd.Stderr = &errw
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for start := time.Now(); !c.Has("locks/sweep"); time.Sleep(10 * time.Millisecond) {
				if time.Since(start) > 30*time.Second {
					cmd.Process.Kill() //nolint:errcheck // the test has failed
					t.Fatal("the sweep took no lock")
				}
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 1 {
				t.Errorf("the sweep ended with %v, want status 1; stderr %q", err, errw.String())
			}
			if c.Has("locks/sweep") {
				t.Error("the sweep left its lock")
			}
			if !c.Has(doomed) || !c.Has("locks/push/7") {
				t.Error("the sweep removed something")
			}
		})
	}
}

func TestSweepOfABucket(t *testing.T) {
	t.Parallel()
	bucket := cachetest.NewBucket(t)
	st := storage.NewS3(bucket.Config)
	write := func(key string) {
		t.Helper()
		if err := st.Write(t.Context(), key, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The server's time goes from 100 days before the sweep to the sweep.
	bucket.Advance(-100 * day)
	write(doomed)
	write("locks/push/dead")
	bucket.Advance(100 * day)
	write("roots/o/r/main/2-job")
	write("locks/push/alive")

	arg := "s3://" + bucket.Config.Bucket + "?region=auto&endpoint=" + url.QueryEscape(bucket.Config.Endpoint)
	sweep := func() (status int, errw string) {
		var e bytes.Buffer
		status = run(t.Context(), []string{"sweep", "--wait=0s", arg}, testSystem(t.TempDir()), io.Discard, &e)
		return status, e.String()
	}
	check := func(want ...string) {
		t.Helper()
		objects, err := st.List(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, o := range objects {
			keys = append(keys, o.Key)
		}
		if got := strings.Join(keys, " "); got != strings.Join(want, " ") {
			t.Errorf("the bucket holds %s, want %q", got, want)
		}
	}

	if status, errw := sweep(); status != 1 || !strings.Contains(errw, "locks/push/alive") {
		t.Errorf("with a push running: status %d, stderr %q", status, errw)
	}
	check("locks/push/alive", doomed, "roots/o/r/main/2-job")

	if err := st.Delete(t.Context(), "locks/push/alive"); err != nil {
		t.Fatal(err)
	}
	if status, errw := sweep(); status != 0 {
		t.Errorf("status %d, stderr %q", status, errw)
	}
	// The stale lock is deleted for good: a lock is nothing to put back.
	check("roots/o/r/main/2-job", "trash/"+doomed)
}

func TestParseCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ arg, dir, endpoint, region string }{
		{arg: "cache", dir: "/work/cache"},
		{arg: "/cache", dir: "/cache"},
		{arg: "file:///cache", dir: "/cache"},
		{arg: "s3://b", region: "us-east-1"},
		{arg: "s3://b?endpoint=host:1&region=auto", endpoint: "https://host:1", region: "auto"},
		{arg: "s3://b?endpoint=host:1&region=auto&compression=zstd&compression-level=9", endpoint: "https://host:1", region: "auto"},
		{arg: "s3://b?endpoint=host&scheme=http", endpoint: "http://host", region: "us-east-1"},
		{arg: "s3://b?endpoint=http://host", endpoint: "http://host", region: "us-east-1"},
	} {
		got, err := parseCache(tc.arg, testSystem("/work"))
		if err != nil {
			t.Errorf("%s: %v", tc.arg, err)
			continue
		}
		if tc.dir != "" {
			if got.dir != tc.dir || got.bucket != nil {
				t.Errorf("%s = %+v, want the directory %s", tc.arg, got, tc.dir)
			}
			continue
		}
		if b := got.bucket; b == nil || b.Bucket != "b" || b.Endpoint != tc.endpoint || b.Region != tc.region || b.Credentials.AccessKeyID != "id" {
			t.Errorf("%s = %+v", tc.arg, got.bucket)
		}
		if got.nixURL.String() != tc.arg {
			t.Errorf("%s: nixURL = %q, want %q", tc.arg, got.nixURL.String(), tc.arg)
		}
	}

	sys := testSystem("/work")
	sys.getenv = func(string) string { return "" }
	if _, err := parseCache("s3://b", sys); err == nil || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID") {
		t.Errorf("without credentials: %v", err)
	}
}

func TestHolder(t *testing.T) {
	t.Parallel()
	host := func() (string, error) { return "box", nil }
	if got := holder(func(string) string { return "" }, host, 12); got != "process 12 on box" {
		t.Errorf("holder = %q", got)
	}
	env := map[string]string{
		"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "o/r", "GITHUB_RUN_ID": "34",
	}
	if got := holder(func(name string) string { return env[name] }, host, 12); got != "https://github.com/o/r/actions/runs/34" {
		t.Errorf("holder = %q", got)
	}
}

// writerFunc is a function as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestReportIsWrittenWithoutTheLock(t *testing.T) {
	t.Parallel()
	c := cacheToSweep(t)
	written := false
	out := writerFunc(func(p []byte) (int, error) {
		written = true
		if c.Has("locks/sweep") {
			t.Error("a reader that stalls would keep the lock")
		}
		return len(p), nil
	})
	var errw bytes.Buffer
	if status := run(t.Context(), []string{"sweep", c.Dir}, testSystem(c.Dir), out, &errw); status != 0 || !written {
		t.Errorf("status %d, written %v, stderr %q", status, written, errw.String())
	}
}

func TestClosedStandardErrorLeavesNoLock(t *testing.T) {
	t.Parallel()
	c := cacheToSweep(t)
	addLock(t, c, "locks/push/7", "someone", 0)
	now := time.Now() // fresh by the clock of the process
	if err := os.Chtimes(filepath.Join(c.Dir, "locks/push/7"), now, now); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	defer w.Close() //nolint:errcheck // nothing is written here
	// It writes that it waits while it holds the lock.
	cmd := exec.CommandContext(t.Context(), self, "sweep", "--wait=100ms", c.Dir)
	cmd.Env = []string{asProgram + "=1"}
	cmd.Stderr = w
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("the sweep ended with %v, want status 1", err)
	}
	if c.Has("locks/sweep") {
		t.Error("the sweep left its lock")
	}
}
