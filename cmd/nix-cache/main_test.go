package main

import (
	"bytes"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
)

// TestMain makes the test's binary nix-cache itself when a test runs it with asProgram set, to
// have a process to send signals to.
func TestMain(m *testing.M) {
	if os.Getenv(asProgram) != "" {
		os.Exit(runProcess())
	}
	os.Exit(m.Run())
}

const asProgram = "NIX_CACHE_TEST_AS_PROGRAM"

// testSystem is the surroundings of a command run in the test, from a working directory.
func testSystem(dir string) system {
	return system{
		dir: dir,
		getenv: func(name string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret"}[name]
		},
		clock:  func() time.Time { return cachetest.Now },
		http:   http.DefaultClient,
		holder: "the test",
	}
}

func TestRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		args     []string
		status   int
		out, err string
	}{
		{"no argument is a usage error", nil, 2, "", usage},
		{"an unknown command is a usage error", []string{"scrub"}, 2, "", usage},
		{"help prints the usage", []string{"help"}, 0, usage, ""},
		{"version prints the version", []string{"version"}, 0, version + "\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errw bytes.Buffer
			if got := run(t.Context(), tc.args, testSystem(t.TempDir()), &out, &errw); got != tc.status {
				t.Errorf("status = %d, want %d", got, tc.status)
			}
			if out.String() != tc.out {
				t.Errorf("stdout = %q, want %q", out.String(), tc.out)
			}
			if errw.String() != tc.err {
				t.Errorf("stderr = %q, want %q", errw.String(), tc.err)
			}
		})
	}
}

// sweepCache runs `nix-cache sweep` from the directory that holds the cache.
func sweepCache(t *testing.T, c *cachetest.Cache, args ...string) (status int, out, errw string) {
	t.Helper()
	var o, e bytes.Buffer
	status = run(t.Context(), append([]string{"sweep"}, args...), testSystem(filepath.Dir(c.Dir)), &o, &e)
	return status, o.String(), e.String()
}

func TestSweep(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	live, dead := c.Add("live", "live"), c.Add("dead", "dead")
	lost := c.Add("lost", "lost")
	c.Age(10*day, live, dead, lost)
	c.Roots("o/r/main/1-job", day, live, lost)
	info, nar := c.Narinfo(dead), c.NAR(dead)
	c.Remove(c.NAR(lost))
	c.Remove(c.Narinfo(lost))
	before := c.Snapshot()

	status, dry, note := sweepCache(t, c, "--dry-run", "file://"+c.Dir)
	if status != 0 || !strings.Contains(note, "dry run") {
		t.Errorf("dry run: status %d, stderr %q", status, note)
	}
	if !maps.Equal(before, c.Snapshot()) {
		t.Error("the dry run changed the cache")
	}
	for _, want := range []string{
		dead, info, nar,
		"incomplete\troots/o/r/main/1-job\t1 of 2 roots absent\n",
		"roots kept: 2, in 1 roots files\n",
		"paths marked: 1\n",
		"objects removed to trash/: 2, ",
		"incomplete roots files: 1\n",
		"missing references: 0\n",
	} {
		if !strings.Contains(dry, want) {
			t.Errorf("the report lacks %q:\n%s", want, dry)
		}
	}

	// The cache may be named relative to the working directory.
	status, out, note := sweepCache(t, c, filepath.Base(c.Dir))
	if status != 0 || note != "" {
		t.Errorf("sweep: status %d, stderr %q", status, note)
	}
	if out != dry {
		t.Errorf("the sweep reports\n%s\nand the dry run\n%s", out, dry)
	}
	if c.Has(info) || c.Has(nar) || !c.Has(c.Narinfo(live)) {
		t.Error("the sweep did not remove the dead path alone")
	}
}

func TestSweepUnrooted(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dead := c.Add("dead", "dead")
	c.Age(10*day, dead)
	info, nar := c.Narinfo(dead), c.NAR(dead)
	before := c.Snapshot()

	// A dry run lists the removals, exits zero, and warns that a real sweep would refuse.
	status, dry, note := sweepCache(t, c, "--dry-run", c.Dir)
	if status != 0 {
		t.Errorf("dry run: status %d, stderr %q", status, note)
	}
	for _, want := range []string{"dry run", "warning", "--delete-unrooted"} {
		if !strings.Contains(note, want) {
			t.Errorf("dry run stderr lacks %q: %q", want, note)
		}
	}
	for _, want := range []string{dead, info, nar, "paths marked: 0\n", "objects removed to trash/: 2, "} {
		if !strings.Contains(dry, want) {
			t.Errorf("dry run report lacks %q:\n%s", want, dry)
		}
	}
	if !maps.Equal(before, c.Snapshot()) {
		t.Error("the dry run changed the cache")
	}

	// With --delete-unrooted, a dry run does not warn that a real sweep would refuse.
	status, dryOverride, note := sweepCache(t, c, "--dry-run", "--delete-unrooted", c.Dir)
	if status != 0 || !strings.Contains(note, "dry run") || strings.Contains(note, "warning") {
		t.Errorf("dry run with --delete-unrooted: status %d, stderr %q", status, note)
	}
	if dryOverride != dry {
		t.Errorf("dry run with --delete-unrooted reported\n%s\nwant\n%s", dryOverride, dry)
	}
	if !maps.Equal(before, c.Snapshot()) {
		t.Error("the dry run with --delete-unrooted changed the cache")
	}

	// A real sweep refuses, leaves the cache untouched, and releases its lock.
	status, out, note := sweepCache(t, c, c.Dir)
	if status != 1 || out != "" {
		t.Errorf("refused sweep: status %d, stdout %q, stderr %q", status, out, note)
	}
	for _, want := range []string{"no path is marked", "--delete-unrooted"} {
		if !strings.Contains(note, want) {
			t.Errorf("refused sweep stderr lacks %q: %q", want, note)
		}
	}
	if c.Has("locks/sweep") {
		t.Error("the refused sweep left its lock")
	}
	if !maps.Equal(before, c.Snapshot()) {
		t.Error("the refused sweep changed the cache")
	}

	// With --delete-unrooted, the real sweep removes as before and releases its lock.
	status, out, note = sweepCache(t, c, "--delete-unrooted", c.Dir)
	if status != 0 || note != "" {
		t.Errorf("sweep with --delete-unrooted: status %d, stderr %q", status, note)
	}
	if out != dry {
		t.Errorf("the sweep reports\n%s\nand the dry run\n%s", out, dry)
	}
	if c.Has(info) || c.Has(nar) || c.Has("locks/sweep") {
		t.Error("the sweep with --delete-unrooted did not remove the path or left its lock")
	}
}

func TestSweepEmptyCacheWithOnlyNixCacheInfo(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	if err := os.WriteFile(filepath.Join(c.Dir, "nix-cache-info"), []byte("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 40\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	status, out, note := sweepCache(t, c, "--dry-run", c.Dir)
	if status != 0 || !strings.Contains(note, "dry run") || strings.Contains(note, "warning") {
		t.Errorf("dry run: status %d, stderr %q", status, note)
	}
	if !strings.Contains(out, "objects removed to trash/: 0, 0 bytes\n") {
		t.Errorf("dry run stdout = %q", out)
	}

	status, out, note = sweepCache(t, c, c.Dir)
	if status != 0 || note != "" {
		t.Errorf("sweep: status %d, stderr %q", status, note)
	}
	if !strings.Contains(out, "objects removed to trash/: 0, 0 bytes\n") {
		t.Errorf("sweep stdout = %q", out)
	}
	if !c.Has("nix-cache-info") || c.Has("locks/sweep") {
		t.Error("nix-cache-info is gone or the sweep left its lock")
	}
}

func TestSweepHoldingsReport(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	writeFile := func(key, data string, age time.Duration) {
		t.Helper()
		full := filepath.Join(c.Dir, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		c.AgeObject(key, age)
	}

	const (
		liveHash = "00000000000000000000000000000001"
		deadHash = "00000000000000000000000000000002"
		livePath = "/nix/store/" + liveHash + "-live"
		deadPath = "/nix/store/" + deadHash + "-dead"
	)
	writeFile(liveHash+".narinfo", "StorePath: "+livePath+"\nURL: nar/live.nar.xz\nReferences:\n", 10*day)
	writeFile(deadHash+".narinfo", "StorePath: "+deadPath+"\nURL: nar/dead.nar.xz\nReferences:\n", 10*day)
	writeFile("nar/live.nar.xz", strings.Repeat("L", 2048), 10*day)
	writeFile("nar/dead.nar.xz", strings.Repeat("D", 1024), 10*day)
	writeFile("roots/o/r/main/1-job", livePath+"\n", day)
	writeFile("trash/old.narinfo", "old-narinfo", 10*day)
	writeFile("trash/nar/old.nar.xz", strings.Repeat("T", 1536), 10*day)
	writeFile("nix-cache-info", "StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 41\n", 10*day)

	status, dry, note := sweepCache(t, c, "--dry-run", c.Dir)
	if status != 0 || !strings.Contains(note, "dry run") {
		t.Fatalf("dry run: status %d, stderr %q", status, note)
	}
	for _, want := range []string{
		"cache objects: 8, 4905 bytes (4.8 KiB)\n",
		"  NARs: 2, 3072 bytes (3.0 KiB)\n",
		"  narinfos: 2, 186 bytes (186 B)\n",
		"  roots files: 1, 49 bytes (49 B)\n",
		"  locks: 0, 0 bytes (0 B)\n",
		"  trash: 2, 1547 bytes (1.5 KiB)\n",
		"  other: 1, 51 bytes (51 B)\n",
		"roots kept: 1, in 1 roots files\n",
		"paths marked: 1\n",
		"objects removed to trash/: 2, 1117 bytes\n",
		"incomplete roots files: 0\n",
		"missing references: 0\n",
	} {
		if !strings.Contains(dry, want) {
			t.Errorf("dry report lacks %q:\n%s", want, dry)
		}
	}

	// Real locked sweep prints the exact same report (its own locks/sweep is excluded).
	status, real, note := sweepCache(t, c, c.Dir)
	if status != 0 || note != "" {
		t.Fatalf("real sweep: status %d, stderr %q", status, note)
	}
	if real != dry {
		t.Errorf("real report:\n%s\ndiffers from dry report:\n%s", real, dry)
	}

	// A dry run over a cache with existing locks reports them under locks:.
	writeFile("locks/push/7", "someone\nrand\n", time.Hour)
	status, withLock, _ := sweepCache(t, c, "--dry-run", c.Dir)
	if status != 0 {
		t.Fatalf("dry run with lock: status %d", status)
	}
	if want := "  locks: 1, 13 bytes (13 B)\n"; !strings.Contains(withLock, want) {
		t.Errorf("report with lock lacks %q:\n%s", want, withLock)
	}
}

func TestHumanBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1024*1024 - 100, "1023.9 KiB"},
		{1024*1024 - 1, "1.0 MiB"},
		{19756849562, "18.4 GiB"},
		{1 << 40, "1.0 TiB"},
	} {
		if got := humanBytes(tc.n); got != tc.want {
			t.Errorf("humanBytes(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestSweepAges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		gone bool
	}{
		{"by default 20 days are within the retention", nil, false},
		{"a retention in days", []string{"--retention", "19d"}, true},
		{"a retention in hours", []string{"--retention=479h"}, true},
		{"a grace longer than the age", []string{"--retention=19d", "--grace=21d"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := cachetest.New(t)
			c.Roots("o/r/main/1-job", 20*day)
			c.Roots("o/r/main/2-job", day)
			if status, _, errw := sweepCache(t, c, append(tc.args, c.Dir)...); status != 0 {
				t.Fatalf("status %d: %s", status, errw)
			}
			if gone := !c.Has("roots/o/r/main/1-job"); gone != tc.gone {
				t.Errorf("gone = %v, want %v", gone, tc.gone)
			}
		})
	}
}

func TestSweepRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		args   []string
		status int
		err    string
	}{
		{"no cache", nil, 2, "one cache"},
		{"two caches", []string{"a", "b"}, 2, "one cache"},
		{"a flag after the cache", []string{"a", "--dry-run"}, 2, "one cache"},
		{"an unknown flag", []string{"--force", "a"}, 2, "force"},
		{"a storage it has no adapter for", []string{"gs://bucket"}, 2, "gs://bucket"},
		{"a file URL with a host", []string{"file://host/cache"}, 2, "file://host/cache"},
		{"a file URL with parameters", []string{"file:///cache?compression=none"}, 2, "compression"},
		{"a bucket with no name", []string{"s3://?region=auto"}, 2, "s3://<bucket>"},
		{"a path in a bucket", []string{"s3://bucket/dir"}, 2, "s3://<bucket>"},
		{"a bucket's unknown parameter", []string{"s3://bucket?parallel-compression=true"}, 2, "parallel-compression"},
		{"an endpoint that is not HTTP", []string{"s3://bucket?endpoint=ftp://host"}, 2, "ftp://host"},
		{"a negative age", []string{"--grace=-1d", "a"}, 2, "grace"},
		{"an age that overflows", []string{"--retention=999999d", "a"}, 2, "retention"},
		{"an age with no unit", []string{"--retention=30", "a"}, 2, "retention"},
		{"an absent directory", []string{"absent"}, 1, "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errw bytes.Buffer
			args := append([]string{"sweep"}, tc.args...)
			if got := run(t.Context(), args, testSystem(t.TempDir()), &out, &errw); got != tc.status {
				t.Errorf("status = %d, want %d", got, tc.status)
			}
			if out.Len() != 0 || !strings.Contains(errw.String(), tc.err) {
				t.Errorf("stdout %q, stderr %q, want %q in stderr alone", out.String(), errw.String(), tc.err)
			}
		})
	}
}
