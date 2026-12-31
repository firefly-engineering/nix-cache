package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/lock"
	"github.com/firefly-engineering/nix-cache/internal/sweep"
)

const day = 24 * time.Hour

// runSweep is `nix-cache sweep`. The report goes to out, the same from a dry run as from a real
// one, and all else to errw.
func runSweep(ctx context.Context, args []string, sys system, out, errw io.Writer) int {
	opts := sweep.Options{Retention: 30 * day, Grace: 7 * day}
	locks := newLocks(sys, errw)
	var breakLock bool
	flags := flag.NewFlagSet("sweep", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // fail says it
	flags.BoolVar(&opts.DryRun, "dry-run", false, "")
	flags.Func("retention", "", ageInto(&opts.Retention))
	flags.Func("grace", "", ageInto(&opts.Grace))
	flags.Func("wait", "", ageInto(&locks.Wait))
	flags.Func("stale", "", ageInto(&locks.Stale))
	flags.BoolVar(&breakLock, "break-lock", false, "")
	flags.BoolVar(&opts.DeleteUnrooted, "delete-unrooted", false, "")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return say(out, usage, 0)
	} else if err != nil {
		return fail(errw, err, 2)
	}
	if flags.NArg() != 1 {
		return fail(errw, errors.New("sweep takes one cache, after the flags"), 2)
	}
	where, err := parseCache(flags.Arg(0), sys)
	if err != nil {
		return fail(errw, err, 2)
	}
	cache, closeCache, err := where.open()
	if err != nil {
		return fail(errw, err, 1)
	}
	defer closeCache()

	var report sweep.Report
	if opts.DryRun {
		if say(errw, "dry run: nothing is removed\n", 0) != 0 {
			return 1
		}
		report, err = sweep.Sweep(ctx, cache, sys.clock, opts)
	} else {
		locks.Storage = cache
		report, err = lockedSweep(ctx, locks, breakLock, opts)
	}
	// The lock is released by now: whoever reads the report may be slow, or never read it.
	if err == nil {
		if report.WouldRefuse {
			if say(errw, fmt.Sprintf("nix-cache: warning: %v; a real sweep would refuse without --delete-unrooted\n", sweep.ErrUnrooted), 0) != 0 {
				return 1
			}
		}
		return say(out, render(report), 0)
	}
	// What a sweep removed before it failed is worth knowing; one that failed earlier did nothing.
	if len(report.Removed) > 0 {
		say(out, render(report), 0)
	}
	return fail(errw, err, 1)
}

// newLocks returns the locks as a command takes them by default, without the cache they are in.
func newLocks(sys system, errw io.Writer) lock.Locks {
	return lock.Locks{
		Clock:  sys.clock,
		Holder: sys.holder,
		Stale:  6 * time.Hour, // the longest job GitHub Actions allows on its own runners
		Wait:   time.Hour,
		Note:   func(text string) { say(errw, "nix-cache: "+text+"\n", 0) },
	}
}

// lockedSweep sweeps under the lock of a sweep, which it releases whatever happens.
func lockedSweep(ctx context.Context, locks lock.Locks, breakLock bool, opts sweep.Options) (report sweep.Report, err error) {
	held, err := locks.Sweep(ctx, breakLock)
	if err != nil {
		if other, ok := errors.AsType[*lock.HeldError](err); ok && other.Stale {
			err = fmt.Errorf("%w; if its holder is dead, --break-lock removes it", err)
		}
		return report, fmt.Errorf("nothing was swept: %w", err)
	}
	defer func() { err = errors.Join(err, held.Release(ctx)) }()
	opts.OwnLock = held.Key()
	report, err = sweep.Sweep(ctx, locks.Storage, locks.Clock, opts)
	if errors.Is(err, sweep.ErrUnrooted) {
		err = fmt.Errorf("%w; pass --delete-unrooted to remove them anyway", err)
	}
	return report, err
}

// render lays a report out: a line per object, per incomplete roots file and per missing reference,
// then the totals.
func render(r sweep.Report) string {
	var b strings.Builder
	for _, d := range r.Removed {
		fmt.Fprintf(&b, "remove\t%d\t%s", d.Size, d.Key)
		if d.StorePath != "" {
			fmt.Fprintf(&b, "\t%s", d.StorePath)
		}
		b.WriteByte('\n')
	}
	for _, f := range r.Incomplete {
		fmt.Fprintf(&b, "incomplete\t%s\t%d of %d roots absent\n", f.Key, f.Absent, f.Roots)
	}
	for _, m := range r.Missing {
		fmt.Fprintf(&b, "missing\t%s\tnamed by %s\n", m.Path, m.Referrer)
	}
	writeTally := func(label string, t sweep.Tally) {
		fmt.Fprintf(&b, "%s: %d, %d bytes (%s)\n", label, t.Objects, t.Bytes, humanBytes(t.Bytes))
	}
	writeTally("cache objects", r.Holdings.Total())
	writeTally("  NARs", r.Holdings.NARs)
	writeTally("  narinfos", r.Holdings.Narinfos)
	writeTally("  roots files", r.Holdings.RootsFiles)
	writeTally("  locks", r.Holdings.Locks)
	writeTally("  trash", r.Holdings.Trash)
	writeTally("  other", r.Holdings.Other)
	fmt.Fprintf(&b, "roots kept: %d, in %d roots files\n", r.Roots, r.RootsFiles)
	fmt.Fprintf(&b, "paths marked: %d\n", r.Marked)
	fmt.Fprintf(&b, "objects removed to %s: %d, %d bytes\n", sweep.TrashPrefix, len(r.Removed), r.Bytes())
	fmt.Fprintf(&b, "incomplete roots files: %d\n", len(r.Incomplete))
	fmt.Fprintf(&b, "missing references: %d\n", len(r.Missing))
	return b.String()
}

// humanBytes formats a byte count in binary (IEC) units, to one decimal place from KiB up.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	val := float64(n) / unit
	i := 0
	for math.Round(val*10) >= unit*10 && i < len(units)-1 {
		val /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", val, units[i])
}

// ageInto returns a flag's parser that sets age.
func ageInto(age *time.Duration) func(string) error {
	return func(text string) error {
		parsed, err := parseAge(text)
		if err != nil {
			return err
		}
		*age = parsed
		return nil
	}
}

// parseAge reads a number of days, as 30d, or a Go duration.
func parseAge(text string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(text, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil || n < 0 || n > int64(math.MaxInt64/day) {
			return 0, errors.New("not a number of days")
		}
		return time.Duration(n) * day, nil
	}
	age, err := time.ParseDuration(text)
	if err == nil && age < 0 {
		err = errors.New("an age is not negative")
	}
	return age, err
}
