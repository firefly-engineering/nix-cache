package sweep_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
	"github.com/firefly-engineering/nix-cache/internal/storage"
	"github.com/firefly-engineering/nix-cache/internal/sweep"
)

const (
	day       = 24 * time.Hour
	retention = 30 * day
	grace     = 7 * day
	old       = 100 * day
)

func clock() time.Time { return cachetest.Now }

func open(t *testing.T, c *cachetest.Cache) *storage.Dir {
	t.Helper()
	dir, err := storage.OpenDir(c.Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// run sweeps the cache twice, dry then for real, checks that the dry run changed nothing and
// reported the same, and returns the report.
func run(t *testing.T, c *cachetest.Cache) sweep.Report {
	t.Helper()
	return runOpts(t, c, sweep.Options{Retention: retention, Grace: grace})
}

// runUnrooted is run with DeleteUnrooted set, for tests that sweep without live roots.
func runUnrooted(t *testing.T, c *cachetest.Cache) sweep.Report {
	t.Helper()
	return runOpts(t, c, sweep.Options{Retention: retention, Grace: grace, DeleteUnrooted: true})
}

// runOpts is run with explicit options.
func runOpts(t *testing.T, c *cachetest.Cache, opts sweep.Options) sweep.Report {
	t.Helper()
	dir := open(t, c)
	opts.DryRun = true

	before := c.Snapshot()
	dry, err := sweep.Sweep(t.Context(), dir, clock, opts)
	if err != nil {
		t.Fatal(err)
	}
	after := c.Snapshot()
	if !maps.Equal(before, after) {
		t.Error("the dry run changed the cache")
	}

	opts.DryRun = false
	start := time.Now().Truncate(time.Second)
	report, err := sweep.Sweep(t.Context(), dir, clock, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dry, report) {
		t.Errorf("the dry run reported %+v, the real one %+v", dry, report)
	}

	// What the report says is removed is exactly what is gone, and is in the trash.
	var bytes int64
	after = c.Snapshot()
	for key := range after {
		delete(before, key)
	}
	trash := map[string]time.Time{}
	objects, err := dir.List(t.Context(), "trash/")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objects {
		trash[o.Key] = o.Created
	}
	for _, d := range report.Removed {
		content, gone := before[d.Key]
		if !gone {
			t.Errorf("%s is reported removed and is not", d.Key)
		}
		_, data, _ := strings.Cut(content, "\n")
		created, found := trash["trash/"+d.Key]
		if _, trashed, _ := strings.Cut(after["trash/"+d.Key], "\n"); !found || trashed != data {
			t.Errorf("trash/%s holds %q, want %q", d.Key, trashed, data)
		}
		if created.Before(start) {
			t.Errorf("trash/%s was created %v, before the sweep", d.Key, created)
		}
		bytes += int64(len(data))
		delete(before, d.Key)
	}
	for key := range before {
		t.Errorf("%s is removed and not reported", key)
	}
	if report.Bytes() != bytes {
		t.Errorf("Bytes = %d, want %d", report.Bytes(), bytes)
	}
	return report
}

func removedKeys(r sweep.Report) []string {
	var keys []string
	for _, d := range r.Removed {
		keys = append(keys, d.Key)
	}
	return keys
}

// checkIncomplete checks which roots files a report calls incomplete.
func checkIncomplete(t *testing.T, r sweep.Report, want ...sweep.Incomplete) {
	t.Helper()
	if !slices.Equal(r.Incomplete, want) {
		t.Errorf("Incomplete = %+v, want %+v", r.Incomplete, want)
	}
}

func TestUnreachableGoesAndSharedDependencyStays(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	shared := c.Add("shared", "shared")
	only := c.Add("only", "of the dead app")
	live := c.Add("live", "live", shared)
	dead := c.Add("dead", "dead", shared, only)
	c.Age(old, shared, only, live, dead)
	c.Roots("o/r/main/1-job", old, dead)
	c.Roots("o/r/main/2-job", day, live)

	want := []string{c.Narinfo(only), c.Narinfo(dead)}
	nars := []string{c.NAR(only), c.NAR(dead)}
	slices.Sort(want)
	slices.Sort(nars)
	want = append(append(want, nars...), "roots/o/r/main/1-job")

	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	if report.RootsFiles != 1 || report.Roots != 1 || report.Marked != 2 || len(report.Missing) != 0 {
		t.Errorf("report = %+v, want 1 roots file, 1 root, 2 marked, none missing", report)
	}
	for _, d := range report.Removed {
		if d.Key == c.Narinfo(dead) && d.StorePath != dead {
			t.Errorf("StorePath = %q, want %q", d.StorePath, dead)
		}
	}
	c.CheckFetches(live)
	if !c.Has("nix-cache-info") {
		t.Error("nix-cache-info is gone")
	}
}

func TestYoungObjectsStay(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	young := c.Add("young", "young")
	atGrace := c.Add("at-grace", "at the grace period")
	past := c.Add("past", "past the grace period")
	c.Age(grace-time.Second, young)
	c.Age(grace, atGrace)
	c.Age(grace+time.Second, past)

	want := []string{c.Narinfo(past), c.NAR(past)}
	if got := removedKeys(runUnrooted(t, c)); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
}

func TestOldNARStaysWhileAYoungNarinfoNamesIt(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	first := c.Add("first", "same")
	c.Age(old, first)
	second := c.Add("second", "same") // nix copy skips the NAR, already there
	if c.NAR(first) != c.NAR(second) {
		t.Fatal("the two paths do not share a NAR")
	}

	if got, want := removedKeys(runUnrooted(t, c)), []string{c.Narinfo(first)}; !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
}

func TestSharedNARStaysWhileOneNarinfoRemains(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	kept := c.Add("kept", "same")
	dead := c.Add("dead", "same")
	c.Age(old, kept, dead)
	c.Roots("o/r/main/1-job", day, kept)
	nar := c.NAR(kept)
	if nar != c.NAR(dead) {
		t.Fatal("the two paths do not share a NAR")
	}

	if got, want := removedKeys(run(t, c)), []string{c.Narinfo(dead)}; !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	c.CheckFetches(kept)

	// With the last narinfo that names it, the NAR goes too.
	c.Remove("roots/o/r/main/1-job")
	if got, want := removedKeys(runUnrooted(t, c)), []string{c.Narinfo(kept), nar}; !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
}

func TestKeptRootsFiles(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	paths := map[string]string{}
	for key, age := range map[string]time.Duration{
		"o/r/main/1-job":      retention + 2*day,
		"o/r/main/2-job":      retention, // no longer younger than the retention
		"o/r/main/3-job":      retention - time.Second,
		"o/r/main/4-job":      day,
		"o/r/idle/1-job":      20 * old,
		"o/r/idle/2-job":      10 * old, // the newest of its ref and job
		"o/r/feature/x/1-job": 10 * old, // a ref with a slash in it
		"o/other/main/1-job":  10 * old,
		"other/r/main/1-job":  10 * old,
		"o/r/tied/1-job":      10 * old, // no telling which is the newest of this (ref, job)
		"o/r/tied/2-job":      10 * old,
	} {
		p := c.Add(strings.ReplaceAll(key, "/", "-"), key)
		c.Age(old, p)
		c.Roots(key, age, p)
		paths[key] = p
	}

	report := run(t, c)
	gone := map[string]bool{"o/r/main/1-job": true, "o/r/main/2-job": true, "o/r/idle/1-job": true}
	for key, p := range paths {
		if c.Has("roots/"+key) == gone[key] {
			t.Errorf("roots file %s: gone = %v, want %v", key, !gone[key], gone[key])
		}
		if c.Has(c.Narinfo(p)) == gone[key] {
			t.Errorf("path of %s: gone = %v, want %v", key, !gone[key], gone[key])
		}
	}
	if report.RootsFiles != 8 || report.Roots != 8 {
		t.Errorf("kept %d roots files and %d roots, want 8 and 8", report.RootsFiles, report.Roots)
	}
}

func TestKeptRootsFilesByJob(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	depX86 := c.Add("dep-x86", "dep-x86")
	idleX86 := c.Add("idle-x86", "idle-x86", depX86)
	depArm := c.Add("dep-arm", "dep-arm")
	idleArm := c.Add("idle-arm", "idle-arm", depArm)
	oldX86 := c.Add("old-x86", "old-x86")
	newX86 := c.Add("new-x86", "new-x86")
	arm := c.Add("arm", "arm")
	c.Age(old, depX86, idleX86, depArm, idleArm, oldX86, newX86, arm)

	// Two jobs of one commit on an idle ref, created at different times past the retention.
	c.Roots("o/r/idle/abc-build-x86_64-linux", 10*old, idleX86)
	c.Roots("o/r/idle/abc-build-aarch64-linux", 10*old-time.Hour, idleArm)

	// On main, build-x86_64-linux pushed a newer commit; build-aarch64-linux did not.
	// Dashes in the job name stay part of one job, separated from the commit at the first '-'.
	c.Roots("o/r/main/1-build-x86_64-linux", 20*old, oldX86)
	c.Roots("o/r/main/2-build-x86_64-linux", 10*old, newX86)
	c.Roots("o/r/main/1-build-aarch64-linux", 20*old, arm)

	want := []string{c.Narinfo(oldX86), c.NAR(oldX86), "roots/o/r/main/1-build-x86_64-linux"}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	if report.RootsFiles != 4 || report.Roots != 4 || report.Marked != 6 || len(report.Missing) != 0 {
		t.Errorf("report = %+v, want 4 roots files, 4 roots, 6 marked, none missing", report)
	}
	c.CheckFetches(idleX86)
	c.CheckFetches(idleArm)
	c.CheckFetches(newX86)
	c.CheckFetches(arm)
}

func TestFailedPushDoesNotDisplaceLastCompleteRootsFile(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dep := c.Add("dep", "dep")
	good := c.Add("good", "good", dep)
	older := c.Add("older", "older")
	partial := c.Add("partial", "partial")
	never := c.Build("never", "never copied")
	c.Age(old, dep, good, older, partial)

	c.Roots("o/r/main/1.1.1-job", 20*old, older)
	c.Roots("o/r/main/2.2.1-job", 10*old, good)
	c.Roots("o/r/main/3.3.1-job", 5*old, partial, never)

	want := []string{c.Narinfo(older), c.NAR(older), "roots/o/r/main/1.1.1-job"}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/3.3.1-job", Roots: 2, Absent: 1})
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %+v, want none", report.Missing)
	}
	if report.RootsFiles != 2 || report.Roots != 3 || report.Marked != 3 {
		t.Errorf("report = %+v, want 2 roots files, 3 roots, 3 marked", report)
	}
	c.CheckFetches(good)
	c.CheckFetches(partial)
}

func TestEmptyRootsFileDoesNotDisplaceLastCompleteRootsFile(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dep := c.Add("dep", "dep")
	good := c.Add("good", "good", dep)
	c.Age(old, dep, good)

	c.Roots("o/r/main/1-job", 10*old, good)
	c.Roots("o/r/main/2-job", 5*old)

	report := run(t, c)
	if len(report.Removed) != 0 {
		t.Errorf("removed %q, want none", removedKeys(report))
	}
	if report.RootsFiles != 2 || report.Roots != 1 || report.Marked != 2 || len(report.Missing) != 0 {
		t.Errorf("report = %+v, want 2 roots files, 1 root, 2 marked, none missing", report)
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/2-job"})
	c.CheckFetches(good)
}

func TestLaterCompleteRootsFileAllowsOlderFilesToBeRemoved(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	older := c.Add("older", "older")
	newer := c.Add("newer", "newer")
	never := c.Build("never", "never copied")
	c.Age(old, older, newer)

	c.Roots("o/r/main/1-job", 20*old, older)
	c.Roots("o/r/main/2-job", 10*old, never)
	c.Roots("o/r/main/3-job", 5*old, newer)

	want := []string{c.Narinfo(older), c.NAR(older), "roots/o/r/main/1-job", "roots/o/r/main/2-job"}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	if report.RootsFiles != 1 || report.Roots != 1 || report.Marked != 1 || len(report.Missing) != 0 {
		t.Errorf("report = %+v, want 1 roots file, 1 root, 1 marked, none missing", report)
	}
	checkIncomplete(t, report) // the incomplete one is not kept
	c.CheckFetches(newer)
}

func TestNoCompleteRootsFileKeepsNewest(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	copied1 := c.Add("copied1", "copied1")
	copied2 := c.Add("copied2", "copied2")
	miss1 := c.Build("miss1", "miss1")
	miss2 := c.Build("miss2", "miss2")
	c.Age(old, copied1, copied2)

	c.Roots("o/r/main/1-job", 10*old, copied1, miss1)
	c.Roots("o/r/main/2-job", 5*old, copied2, miss2)

	want := []string{c.Narinfo(copied1), c.NAR(copied1), "roots/o/r/main/1-job"}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/2-job", Roots: 2, Absent: 1})
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %+v, want none", report.Missing)
	}
	if report.RootsFiles != 1 || report.Roots != 2 || report.Marked != 1 {
		t.Errorf("report = %+v, want 1 roots file, 2 roots, 1 marked", report)
	}
	c.CheckFetches(copied2)
}

func TestTiedCompleteRootsFilesAllStay(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	first := c.Add("first", "first")
	second := c.Add("second", "second")
	never := c.Build("never", "never copied")
	c.Age(old, first, second)

	c.Roots("o/r/main/1-job", 10*old, first)
	c.Roots("o/r/main/2-job", 10*old, second)
	c.Roots("o/r/main/3-job", 10*old, never)
	c.Roots("o/r/main/4-job", 5*old, never)

	want := []string{"roots/o/r/main/3-job"}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/4-job", Roots: 1, Absent: 1})
	if len(report.Missing) != 0 {
		t.Errorf("Missing = %+v, want none", report.Missing)
	}
	if report.RootsFiles != 3 || report.Roots != 3 || report.Marked != 2 {
		t.Errorf("report = %+v, want 3 roots files, 3 roots, 2 marked", report)
	}
	c.CheckFetches(first)
	c.CheckFetches(second)
}

func TestRootsFileYoungerThanTheGraceStays(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	c.Roots("o/r/main/1-job", 2*day)
	c.Roots("o/r/main/2-job", day)
	report, err := sweep.Sweep(t.Context(), open(t, c), clock, sweep.Options{Retention: day, Grace: grace})
	if err != nil {
		t.Fatal(err)
	}
	if report.RootsFiles != 1 || len(report.Removed) != 0 || !c.Has("roots/o/r/main/1-job") {
		t.Errorf("report = %+v, want one roots file kept and none removed", report)
	}
}

func TestMissingReferenceIsReported(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	lost := c.Add("lost", "lost")
	dep := c.Add("dep", "dep")
	app := c.Add("app", "app", lost, dep)
	never := c.Add("never", "never copied")
	dead := c.Add("dead", "dead")
	c.Age(old, lost, dep, app, never, dead)
	c.Roots("o/r/main/1-job", day, app, never)
	lostNAR := c.NAR(lost)
	c.Remove(c.Narinfo(lost))
	c.Remove(c.NAR(never))
	c.Remove(c.Narinfo(never))

	report := run(t, c)
	want := []sweep.Missing{
		{Path: lost, Referrer: app},
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/1-job", Roots: 2, Absent: 1})
	if !reflect.DeepEqual(report.Missing, want) {
		t.Errorf("Missing = %+v, want %+v", report.Missing, want)
	}
	if report.Marked != 2 || !c.Has(c.Narinfo(dep)) || c.Has(lostNAR) || c.Has(c.Narinfo(dead)) {
		t.Errorf("the sweep did not go on past the missing references: %+v", report)
	}
}

// A root an incomplete roots file names is still a missing reference when a path in the cache needs it,
// whichever of the two the sweep meets first.
func TestAbsentRootThatAPresentPathReferencesIsMissing(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	lost := c.Add("lost", "lost")
	app := c.Add("app", "app", lost)
	c.Remove(c.NAR(lost))
	c.Remove(c.Narinfo(lost))
	c.Roots("o/r/main/1-job", 2*day, lost)
	c.Roots("o/r/main/2-job", day, app)

	report := run(t, c)
	want := []sweep.Missing{{Path: lost, Referrer: app}}
	if !reflect.DeepEqual(report.Missing, want) {
		t.Errorf("Missing = %+v, want %+v", report.Missing, want)
	}
	checkIncomplete(t, report, sweep.Incomplete{Key: "roots/o/r/main/1-job", Roots: 1, Absent: 1})
}

func TestUnreadableStateRemovesNothing(t *testing.T) {
	t.Parallel()
	for name, write := range map[string]func(c *cachetest.Cache, dir *storage.Dir) error{
		"a narinfo cut short": func(c *cachetest.Cache, dir *storage.Dir) error {
			p := c.Add("cut", "cut")
			return dir.Write(t.Context(), c.Narinfo(p), []byte("StorePath: "+p+"\n"))
		},
		"a narinfo whose NAR is not under nar/": func(c *cachetest.Cache, dir *storage.Dir) error {
			p := c.Add("odd", "odd")
			return dir.Write(t.Context(), c.Narinfo(p),
				[]byte("StorePath: "+p+"\nURL: /"+c.NAR(p)+"\nReferences: \n"))
		},
		"a roots file with no store path": func(c *cachetest.Cache, _ *storage.Dir) error {
			c.Roots("o/r/main/1-job", day, "result")
			return nil
		},
		"a roots file key with no dash": func(c *cachetest.Cache, _ *storage.Dir) error {
			c.Roots("o/r/main/abc", day)
			return nil
		},
		"a roots file key with an empty job": func(c *cachetest.Cache, _ *storage.Dir) error {
			c.Roots("o/r/main/abc-", day)
			return nil
		},
		"a roots file key with an empty commit": func(c *cachetest.Cache, _ *storage.Dir) error {
			c.Roots("o/r/main/-job", day)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := cachetest.New(t)
			dir := open(t, c)
			c.Age(old, c.Add("dead", "dead"))
			if err := write(c, dir); err != nil {
				t.Fatal(err)
			}
			before := c.Snapshot()
			if _, err := sweep.Sweep(t.Context(), dir, clock, sweep.Options{Retention: retention, Grace: grace}); err == nil {
				t.Error("Sweep succeeded")
			}
			if !maps.Equal(before, c.Snapshot()) {
				t.Error("the sweep changed the cache")
			}
		})
	}
}

// failing is a storage that refuses to copy one key, and to delete another.
type failing struct {
	storage.Storage
	copyOf, deleteOf string
}

var errRefused = errors.New("refused")

func (f failing) Copy(ctx context.Context, from, to string) error {
	if from == f.copyOf {
		return errRefused
	}
	return f.Storage.Copy(ctx, from, to)
}

func (f failing) Delete(ctx context.Context, key string) error {
	if key == f.deleteOf {
		return errRefused
	}
	return f.Storage.Delete(ctx, key)
}

func TestFailedRemovalStopsAndReportsWhatWasDone(t *testing.T) {
	t.Parallel()
	for name, refuse := range map[string]func(nar string) failing{
		"copy":   func(nar string) failing { return failing{copyOf: nar} },
		"delete": func(nar string) failing { return failing{deleteOf: nar} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := cachetest.New(t)
			dead := c.Add("dead", "dead")
			c.Age(old, dead)
			c.Roots("o/r/main/1-job", old)
			c.Roots("o/r/main/2-job", day)
			info, nar := c.Narinfo(dead), c.NAR(dead)
			before := c.Snapshot()

			st := refuse(nar)
			st.Storage = open(t, c)
			report, err := sweep.Sweep(t.Context(), st, clock,
				sweep.Options{Retention: retention, Grace: grace, DeleteUnrooted: true})
			if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), nar) {
				t.Errorf("err = %v, want %v, of %s", err, errRefused, nar)
			}
			if got := removedKeys(report); !slices.Equal(got, []string{info}) {
				t.Errorf("removed %q, want %q", got, info)
			}
			if c.Snapshot()[nar] != before[nar] {
				t.Errorf("%s did not stay as it was", nar)
			}
			if !c.Has("roots/o/r/main/1-job") {
				t.Error("the sweep went on after a failed removal")
			}
		})
	}
}

func TestSweepNeverReadsOrRemovesTheTrash(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	live, dead := c.Add("live", "live"), c.Add("dead", "dead")
	c.Age(old, live, dead)
	c.Roots("o/r/main/1-job", old, dead)
	c.Roots("o/r/main/2-job", day, live)
	first := run(t, c)
	if len(first.Removed) != 3 {
		t.Fatalf("removed %q, want the dead path and its roots file", removedKeys(first))
	}
	for _, r := range first.Removed {
		c.AgeObject("trash/"+r.Key, old)
	}
	dir := open(t, c)
	// Invalid state under trash/ would fail the sweep if it ever read or classified it as live.
	badNarinfo := writeAged(t, c, "trash/broken.narinfo", "not a narinfo", old)
	badRoots := writeAged(t, c, "trash/roots/bad", "not a store path", old)

	spy := &spyStorage{Storage: dir}
	second, err := sweep.Sweep(t.Context(), spy, clock, sweep.Options{Retention: retention, Grace: grace})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Removed) != 0 || second.Marked != first.Marked || second.RootsFiles != first.RootsFiles || second.Roots != first.Roots {
		t.Errorf("the second sweep reports %+v, want nothing removed and the counts of the first, %+v", second, first)
	}
	wantTrash := sweep.Tally{Objects: len(first.Removed) + 2, Bytes: first.Bytes() + badNarinfo + badRoots}
	if second.Holdings.Trash != wantTrash {
		t.Errorf("Trash = %+v, want %+v", second.Holdings.Trash, wantTrash)
	}
	if second.Holdings.Narinfos.Objects != 1 || second.Holdings.NARs.Objects != 1 || second.Holdings.RootsFiles.Objects != 1 {
		t.Errorf("live holdings included trash: %+v", second.Holdings)
	}
	for _, key := range slices.Concat(spy.reads, spy.copies, spy.deletes) {
		if strings.HasPrefix(key, sweep.TrashPrefix) {
			t.Errorf("sweep touched %s", key)
		}
	}
	for _, r := range first.Removed {
		if _, err := dir.Read(t.Context(), "trash/"+r.Key); err != nil {
			t.Error(err)
		}
	}
}

func TestACacheCopiedBackFromTheTrashSubstitutes(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dep := c.Add("dep", "dep")
	app := c.Add("app", "app", dep)
	c.Age(old, dep, app)
	report := runUnrooted(t, c)
	if c.Has(c.Narinfo(app)) || len(report.Removed) != 4 {
		t.Fatalf("removed %q, want both paths", removedKeys(report))
	}
	dir := open(t, c)
	for _, r := range report.Removed {
		if err := dir.Copy(t.Context(), "trash/"+r.Key, r.Key); err != nil {
			t.Fatal(err)
		}
	}
	c.CheckFetches(app)
}

// On S3 the server makes the copies in the trash.
func TestSweepOfABucketMovesToTheTrash(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	live, dead := c.Add("live", "live"), c.Add("dead", "dead")
	c.Roots("o/r/main/1-job", 0, dead)
	c.Roots("o/r/main/2-job", 0, live)
	bucket := cachetest.NewBucket(t)
	st := storage.NewS3(bucket.Config)
	upload := func(key string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(c.Dir, key))
		if err == nil {
			err = st.Write(t.Context(), key, data)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	bucket.Advance(-old)
	gone := []string{c.Narinfo(dead), c.NAR(dead), "roots/o/r/main/1-job"}
	for _, key := range append([]string{c.Narinfo(live), c.NAR(live)}, gone...) {
		upload(key)
	}
	bucket.Advance(old)
	upload("roots/o/r/main/2-job")

	opts := sweep.Options{Retention: retention, Grace: grace}
	report, err := sweep.Sweep(t.Context(), st, clock, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := removedKeys(report); !slices.Equal(got, gone) {
		t.Errorf("removed %q, want %q", got, gone)
	}
	for _, key := range gone {
		if _, err := st.Read(t.Context(), key); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Read(%q) = %v, want fs.ErrNotExist", key, err)
		}
		want, err := os.ReadFile(filepath.Join(c.Dir, key))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := st.Read(t.Context(), "trash/"+key); err != nil || !slices.Equal(got, want) {
			t.Errorf("trash/%s holds %q, %v, want %q", key, got, err, want)
		}
	}

	// Long after, with the trash not emptied.
	later := func() time.Time { return clock().Add(old) }
	second, err := sweep.Sweep(t.Context(), st, later, opts)
	if err != nil || len(second.Removed) != 0 || second.Marked != 1 || second.RootsFiles != 1 {
		t.Errorf("the second sweep: %+v, %v, want one path marked and nothing removed", second, err)
	}
}

func TestUnrootedRefusal(t *testing.T) {
	t.Parallel()
	const absent = "/nix/store/00000000000000000000000000000000-absent"
	for _, tc := range []struct {
		name  string
		setup func(c *cachetest.Cache) (extraRemoved []string)
	}{
		{
			name:  "no roots file",
			setup: func(*cachetest.Cache) []string { return nil },
		},
		{
			name: "empty roots files",
			setup: func(c *cachetest.Cache) []string {
				c.Roots("o/r/main/1-job", old)
				c.Roots("o/r/main/2-job", day)
				return []string{"roots/o/r/main/1-job"}
			},
		},
		{
			name: "roots naming only absent paths",
			setup: func(c *cachetest.Cache) []string {
				c.Roots("o/r/main/1-job", day, absent)
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := cachetest.New(t)
			a := c.Add("alpha", "alpha")
			b := c.Add("beta", "beta")
			c.Age(old, a, b)
			extra := tc.setup(c)

			want := []string{c.Narinfo(a), c.Narinfo(b)}
			nars := []string{c.NAR(a), c.NAR(b)}
			slices.Sort(want)
			slices.Sort(nars)
			want = append(append(want, nars...), extra...)

			dir := open(t, c)
			before := c.Snapshot()

			// A dry run reports everything it would remove and flags that a real sweep would refuse.
			dry, err := sweep.Sweep(t.Context(), dir, clock, sweep.Options{Retention: retention, Grace: grace, DryRun: true})
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if !dry.WouldRefuse {
				t.Error("dry run: WouldRefuse = false, want true")
			}
			if got := removedKeys(dry); !slices.Equal(got, want) {
				t.Errorf("dry run removed %q, want %q", got, want)
			}
			if !maps.Equal(before, c.Snapshot()) {
				t.Error("the dry run changed the cache")
			}

			// A real sweep refuses with ErrUnrooted and leaves the cache untouched.
			refused, err := sweep.Sweep(t.Context(), dir, clock, sweep.Options{Retention: retention, Grace: grace})
			if !errors.Is(err, sweep.ErrUnrooted) {
				t.Errorf("err = %v, want %v", err, sweep.ErrUnrooted)
			}
			if len(refused.Removed) != 0 {
				t.Errorf("refused report removed %+v, want none", refused.Removed)
			}
			if !maps.Equal(before, c.Snapshot()) {
				t.Error("the refused sweep changed the cache")
			}

			// With DeleteUnrooted, both dry and real sweeps go on as before.
			report := runUnrooted(t, c)
			if report.WouldRefuse {
				t.Error("DeleteUnrooted: WouldRefuse = true, want false")
			}
			if got := removedKeys(report); !slices.Equal(got, want) {
				t.Errorf("removed %q, want %q", got, want)
			}
		})
	}
}

func TestEmptyCacheWithOnlyNixCacheInfo(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dir := open(t, c)
	if err := dir.Write(t.Context(), "nix-cache-info", []byte("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 40\n")); err != nil {
		t.Fatal(err)
	}

	report := run(t, c)
	if report.WouldRefuse || len(report.Removed) != 0 || report.Marked != 0 {
		t.Errorf("report = %+v, want empty successful sweep", report)
	}
	if !c.Has("nix-cache-info") {
		t.Error("nix-cache-info is gone")
	}
}

func TestUnrootedWithOnlyYoungPathsSucceeds(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	young := c.Add("young", "young")
	c.Age(grace-time.Second, young)

	report := run(t, c)
	if report.WouldRefuse || len(report.Removed) != 0 {
		t.Errorf("report = %+v, want no refusal and nothing removed", report)
	}
}

// spyStorage records listing calls and keys read, copied or deleted.
type spyStorage struct {
	storage.Storage
	lists   int
	reads   []string
	copies  []string
	deletes []string
}

func (s *spyStorage) List(ctx context.Context, prefix string) ([]storage.Object, error) {
	s.lists++
	return s.Storage.List(ctx, prefix)
}

func (s *spyStorage) Read(ctx context.Context, key string) ([]byte, error) {
	s.reads = append(s.reads, key)
	return s.Storage.Read(ctx, key)
}

func (s *spyStorage) Copy(ctx context.Context, from, to string) error {
	s.copies = append(s.copies, from)
	return s.Storage.Copy(ctx, from, to)
}

func (s *spyStorage) Delete(ctx context.Context, key string) error {
	s.deletes = append(s.deletes, key)
	return s.Storage.Delete(ctx, key)
}

func writeAged(t *testing.T, c *cachetest.Cache, key, data string, age time.Duration) int64 {
	t.Helper()
	full := filepath.Join(c.Dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	c.AgeObject(key, age)
	return int64(len(data))
}

func TestHoldingsByKindAndTrashApart(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dir := open(t, c)

	const (
		liveHash = "00000000000000000000000000000001"
		deadHash = "00000000000000000000000000000002"
		livePath = "/nix/store/" + liveHash + "-live"
		deadPath = "/nix/store/" + deadHash + "-dead"
	)

	// Narinfos (top-level *.narinfo)
	narinfoBytes := writeAged(t, c, liveHash+".narinfo",
		"StorePath: "+livePath+"\nURL: nar/live.nar.xz\nReferences:\n", old)
	narinfoBytes += writeAged(t, c, deadHash+".narinfo",
		"StorePath: "+deadPath+"\nURL: nar/dead.nar.xz\nReferences:\n", old)

	// NARs (nar/*)
	narBytes := writeAged(t, c, "nar/live.nar.xz", strings.Repeat("L", 1200), old)
	narBytes += writeAged(t, c, "nar/dead.nar.xz", strings.Repeat("D", 3400), old)

	// Roots files (roots/*)
	rootsBytes := writeAged(t, c, "roots/o/r/main/1-job", deadPath+"\n", old)
	rootsBytes += writeAged(t, c, "roots/o/r/main/2-job", livePath+"\n", day)

	// Locks (locks/*)
	pushLockBytes := writeAged(t, c, "locks/push/99", "push-holder\nrand1\n", day)
	sweepLockBytes := writeAged(t, c, "locks/sweep", "sweep-holder\nrand2\n", day)

	// Trash (trash/*): includes a trashed narinfo, NAR and roots file, plus invalid content
	// that would fail the sweep if it ever read or classified trash as live state.
	trashBytes := writeAged(t, c, "trash/"+deadHash+".narinfo", "not a valid narinfo", old)
	trashBytes += writeAged(t, c, "trash/nar/old.nar.xz", strings.Repeat("T", 5000), old)
	trashBytes += writeAged(t, c, "trash/roots/o/r/main/bad-roots", "not a store path", old)

	// Other: nix-cache-info, a nested *.narinfo (not top-level), and an unknown prefix.
	otherBytes := writeAged(t, c, "nix-cache-info", "StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 41\n", old)
	otherBytes += writeAged(t, c, "extra/nested.narinfo", "nested", old)
	otherBytes += writeAged(t, c, "narrow", "not-a-nar", old)

	want := sweep.Holdings{
		NARs:       sweep.Tally{Objects: 2, Bytes: narBytes},
		Narinfos:   sweep.Tally{Objects: 2, Bytes: narinfoBytes},
		RootsFiles: sweep.Tally{Objects: 2, Bytes: rootsBytes},
		Locks:      sweep.Tally{Objects: 2, Bytes: pushLockBytes + sweepLockBytes},
		Trash:      sweep.Tally{Objects: 3, Bytes: trashBytes},
		Other:      sweep.Tally{Objects: 3, Bytes: otherBytes},
	}
	wantTotal := sweep.Tally{
		Objects: 14,
		Bytes:   narBytes + narinfoBytes + rootsBytes + pushLockBytes + sweepLockBytes + trashBytes + otherBytes,
	}

	opts := sweep.Options{Retention: retention, Grace: grace, DryRun: true}
	dry, err := sweep.Sweep(t.Context(), dir, clock, opts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Holdings != want {
		t.Errorf("dry Holdings = %+v, want %+v", dry.Holdings, want)
	}
	if got := dry.Holdings.Total(); got != wantTotal {
		t.Errorf("dry Total = %+v, want %+v", got, wantTotal)
	}

	// OwnLock omits that lock from Locks and Total, without hiding other locks.
	withOwnLock := opts
	withOwnLock.OwnLock = "locks/sweep"
	ownDry, err := sweep.Sweep(t.Context(), dir, clock, withOwnLock)
	if err != nil {
		t.Fatalf("dry run with OwnLock: %v", err)
	}
	wantWithoutOwn := want
	wantWithoutOwn.Locks = sweep.Tally{Objects: 1, Bytes: pushLockBytes}
	if ownDry.Holdings != wantWithoutOwn {
		t.Errorf("OwnLock Holdings = %+v, want %+v", ownDry.Holdings, wantWithoutOwn)
	}
	if got := ownDry.Holdings.Total(); got != (sweep.Tally{Objects: wantTotal.Objects - 1, Bytes: wantTotal.Bytes - sweepLockBytes}) {
		t.Errorf("OwnLock Total = %+v", got)
	}

	// A real sweep removes dead objects and reports the same pre-removal holdings as the dry run.
	opts.DryRun = false
	real, err := sweep.Sweep(t.Context(), dir, clock, opts)
	if err != nil {
		t.Fatalf("real run: %v", err)
	}
	if !reflect.DeepEqual(real, dry) {
		t.Errorf("real report = %+v, dry = %+v", real, dry)
	}
	if len(real.Removed) != 3 {
		t.Errorf("removed %q, want 3 dead objects", removedKeys(real))
	}
}

func TestSweepListsStorageOnce(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)
	dir := open(t, c)

	const (
		liveHash = "00000000000000000000000000000001"
		livePath = "/nix/store/" + liveHash + "-live"
	)
	writeAged(t, c, liveHash+".narinfo", "StorePath: "+livePath+"\nURL: nar/live.nar.xz\nReferences:\n", old)
	writeAged(t, c, "nar/live.nar.xz", "payload", old)
	writeAged(t, c, "roots/o/r/main/1-job", livePath+"\n", day)
	writeAged(t, c, "locks/push/1", "holder\nrand\n", day)
	writeAged(t, c, "trash/"+liveHash+".narinfo", "corrupt", old)
	writeAged(t, c, "trash/nar/old.nar.xz", "trashed", old)
	writeAged(t, c, "nix-cache-info", "StoreDir: /nix/store\n", old)

	spy := &spyStorage{Storage: dir}
	report, err := sweep.Sweep(t.Context(), spy, clock, sweep.Options{Retention: retention, Grace: grace})
	if err != nil {
		t.Fatal(err)
	}
	if spy.lists != 1 {
		t.Errorf("List calls = %d, want 1", spy.lists)
	}
	wantReads := []string{liveHash + ".narinfo", "roots/o/r/main/1-job"}
	if !slices.Equal(spy.reads, wantReads) {
		t.Errorf("Read called on %q, want only %q", spy.reads, wantReads)
	}
	if len(spy.copies) != 0 || len(spy.deletes) != 0 || len(report.Removed) != 0 {
		t.Errorf("unexpected mutations: copies=%q deletes=%q removed=%+v", spy.copies, spy.deletes, report.Removed)
	}
}

func TestHoldingsOnBucket(t *testing.T) {
	t.Parallel()
	bucket := cachetest.NewBucket(t)
	st := storage.NewS3(bucket.Config)
	write := func(key, data string) int64 {
		t.Helper()
		if err := st.Write(t.Context(), key, []byte(data)); err != nil {
			t.Fatal(err)
		}
		return int64(len(data))
	}
	const (
		liveHash = "00000000000000000000000000000001"
		livePath = "/nix/store/" + liveHash + "-live"
	)
	bucket.Advance(-old)
	ni := write(liveHash+".narinfo", "StorePath: "+livePath+"\nURL: nar/live.nar.xz\nReferences:\n")
	nar := write("nar/live.nar.xz", strings.Repeat("A", 2500))
	trash := write("trash/nar/gone.nar.xz", strings.Repeat("B", 700))
	other := write("nix-cache-info", "StoreDir: /nix/store\n")
	bucket.Advance(old)
	rf := write("roots/o/r/main/1-job", livePath+"\n")
	lk := write("locks/push/1", "holder\nrand\n")

	spy := &spyStorage{Storage: st}
	report, err := sweep.Sweep(t.Context(), spy, clock, sweep.Options{Retention: retention, Grace: grace})
	if err != nil {
		t.Fatal(err)
	}
	if spy.lists != 1 {
		t.Errorf("List calls = %d, want 1", spy.lists)
	}
	want := sweep.Holdings{
		NARs:       sweep.Tally{Objects: 1, Bytes: nar},
		Narinfos:   sweep.Tally{Objects: 1, Bytes: ni},
		RootsFiles: sweep.Tally{Objects: 1, Bytes: rf},
		Locks:      sweep.Tally{Objects: 1, Bytes: lk},
		Trash:      sweep.Tally{Objects: 1, Bytes: trash},
		Other:      sweep.Tally{Objects: 1, Bytes: other},
	}
	if report.Holdings != want {
		t.Errorf("Holdings = %+v, want %+v", report.Holdings, want)
	}
}

func TestSweepMixedCompressions(t *testing.T) {
	t.Parallel()
	c := cachetest.New(t)

	addPath := func(hash, name, comp, ext, payload string, refs ...string) string {
		t.Helper()
		storePath := "/nix/store/" + hash + "-" + name
		narKey := "nar/" + name + ext
		writeAged(t, c, hash+".narinfo",
			"StorePath: "+storePath+"\nURL: "+narKey+"\nCompression: "+comp+"\nReferences: "+strings.Join(refs, " ")+"\n", old)
		writeAged(t, c, narKey, payload, old)
		return storePath
	}

	const (
		depXzHash   = "00000000000000000000000000000001"
		depZstHash  = "00000000000000000000000000000002"
		liveXzHash  = "00000000000000000000000000000003"
		liveZstHash = "00000000000000000000000000000004"
		deadXzHash  = "00000000000000000000000000000005"
		deadZstHash = "00000000000000000000000000000006"
	)

	addPath(depXzHash, "dep-xz", "xz", ".nar.xz", strings.Repeat("x", 512))
	addPath(depZstHash, "dep-zst", "zstd", ".nar.zst", strings.Repeat("z", 640))
	liveXzPath := addPath(liveXzHash, "live-xz", "xz", ".nar.xz", strings.Repeat("X", 1024), depZstHash+"-dep-zst")
	liveZstPath := addPath(liveZstHash, "live-zst", "zstd", ".nar.zst", strings.Repeat("Z", 1280), depXzHash+"-dep-xz")
	deadXzPath := addPath(deadXzHash, "dead-xz", "xz", ".nar.xz", strings.Repeat("d", 300))
	deadZstPath := addPath(deadZstHash, "dead-zst", "zstd", ".nar.zst", strings.Repeat("D", 400))

	c.Roots("o/r/main/1-job", old, deadXzPath, deadZstPath)
	c.Roots("o/r/main/2-job", day, liveXzPath, liveZstPath)

	want := []string{
		deadXzHash + ".narinfo",
		deadZstHash + ".narinfo",
		"nar/dead-xz.nar.xz",
		"nar/dead-zst.nar.zst",
		"roots/o/r/main/1-job",
	}
	report := run(t, c)
	if got := removedKeys(report); !slices.Equal(got, want) {
		t.Errorf("removed %q, want %q", got, want)
	}
	if report.RootsFiles != 1 || report.Roots != 2 || report.Marked != 4 || len(report.Missing) != 0 {
		t.Errorf("report = %+v, want 1 roots file, 2 roots, 4 marked, none missing", report)
	}
	for _, kept := range []string{
		depXzHash + ".narinfo", "nar/dep-xz.nar.xz",
		depZstHash + ".narinfo", "nar/dep-zst.nar.zst",
		liveXzHash + ".narinfo", "nar/live-xz.nar.xz",
		liveZstHash + ".narinfo", "nar/live-zst.nar.zst",
		"roots/o/r/main/2-job",
	} {
		if !c.Has(kept) {
			t.Errorf("kept object %s is gone", kept)
		}
	}
}
