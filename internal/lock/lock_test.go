package lock_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/lock"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

const stale = 6 * time.Hour

// cache is a directory whose files take the time of the clock its locks read, which in a synctest
// bubble is not the system's.
type cache struct {
	*storage.Dir
	root string
}

func (c cache) Create(ctx context.Context, key string, data []byte) error {
	if err := c.Dir.Create(ctx, key, data); err != nil {
		return err
	}
	return os.Chtimes(filepath.Join(c.root, key), time.Now(), time.Now())
}

func (c cache) keys(t *testing.T) []string {
	t.Helper()
	objects, err := c.List(context.WithoutCancel(t.Context()), "")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range objects {
		keys = append(keys, o.Key)
	}
	return keys
}

func (c cache) check(t *testing.T, want ...string) {
	t.Helper()
	if got := c.keys(t); !slices.Equal(got, want) {
		t.Errorf("the cache holds %q, want %q", got, want)
	}
}

// bubble runs a test in fake time, with an empty cache.
func bubble(t *testing.T, test func(t *testing.T, c cache)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		dir, err := storage.OpenDir(root)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close() //nolint:errcheck // a temporary directory
		test(t, cache{dir, root})
	})
}

func locks(t *testing.T, st storage.Storage, holder string, wait time.Duration) lock.Locks {
	return lock.Locks{
		Storage: st, Clock: time.Now, Holder: holder, Stale: stale, Wait: wait,
		Note: func(text string) { t.Log(holder + ": " + text) },
	}
}

func must(t *testing.T) func(*lock.Lock, error) *lock.Lock {
	t.Helper()
	return func(l *lock.Lock, err error) *lock.Lock {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
}

func release(t *testing.T, l *lock.Lock) {
	t.Helper()
	if err := l.Release(t.Context()); err != nil {
		t.Error(err)
	}
}

// checkHeld fails the test unless err is that key is held by holder, in a lock that is stale or not.
func checkHeld(t *testing.T, err error, key, holder string, stale bool) {
	t.Helper()
	held, ok := errors.AsType[*lock.HeldError](err)
	if !ok || held.Key != key || held.Holder != holder || held.Stale != stale || !strings.Contains(err.Error(), holder) {
		t.Fatalf("err = %v, want that %s is held by %s, stale: %v", err, key, holder, stale)
	}
}

func TestOneSweepAtATime(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		first := must(t)(locks(t, c, "first", 0).Sweep(t.Context(), false))
		if first.Key() != "locks/sweep" {
			t.Errorf("Key = %q, want locks/sweep", first.Key())
		}
		c.check(t, "locks/sweep")
		start := time.Now()
		_, err := locks(t, c, "second", time.Hour).Sweep(t.Context(), true)
		checkHeld(t, err, "locks/sweep", "first", false)
		if time.Since(start) != 0 {
			t.Error("a sweep waited for another")
		}
		release(t, first)
		c.check(t)
		release(t, must(t)(locks(t, c, "second", 0).Sweep(t.Context(), false)))
	})
}

func TestStaleSweepLock(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		dead := must(t)(locks(t, c, "dead", 0).Sweep(t.Context(), false))
		time.Sleep(stale)
		_, err := locks(t, c, "next", 0).Sweep(t.Context(), true)
		checkHeld(t, err, "locks/sweep", "dead", false) // as old as the limit is not stale
		time.Sleep(time.Second)
		_, err = locks(t, c, "next", 0).Sweep(t.Context(), false)
		checkHeld(t, err, "locks/sweep", "dead", true)

		next := must(t)(locks(t, c, "next", 0).Sweep(t.Context(), true))
		// The holder was not dead after all: it must not release the lock of the next.
		if err := dead.Release(t.Context()); err == nil {
			t.Error("the release of a broken lock succeeded")
		}
		c.check(t, "locks/sweep")
		release(t, next)
	})
}

func TestSweepWaitsForPushes(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		// Pushes run together.
		a := must(t)(locks(t, c, "a", 0).Push(t.Context(), "1"))
		b := must(t)(locks(t, c, "b", 0).Push(t.Context(), "2"))

		_, err := locks(t, c, "sweep", 5*time.Minute).Sweep(t.Context(), false)
		checkHeld(t, err, "locks/push/1", "a", false)
		c.check(t, "locks/push/1", "locks/push/2") // the sweep's own is gone

		time.AfterFunc(time.Minute, func() { release(t, a) })
		time.AfterFunc(3*time.Minute, func() { release(t, b) })
		start := time.Now()
		sweep := must(t)(locks(t, c, "sweep", 5*time.Minute).Sweep(t.Context(), false))
		if waited := time.Since(start); waited < 3*time.Minute || waited > 4*time.Minute {
			t.Errorf("the sweep waited %s, want 3 minutes or little more", waited)
		}
		c.check(t, "locks/sweep")
		release(t, sweep)
	})
}

func TestSweepRemovesStalePushLocks(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		must(t)(locks(t, c, "dead", 0).Push(t.Context(), "1"))
		time.Sleep(stale + time.Second)
		must(t)(locks(t, c, "alive", 0).Push(t.Context(), "2"))
		_, err := locks(t, c, "sweep", 0).Sweep(t.Context(), false)
		checkHeld(t, err, "locks/push/2", "alive", false)
		c.check(t, "locks/push/2")
	})
}

func TestPushWaitsForASweep(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		sweep := must(t)(locks(t, c, "sweep", 0).Sweep(t.Context(), false))
		_, err := locks(t, c, "push", time.Minute).Push(t.Context(), "1")
		checkHeld(t, err, "locks/sweep", "sweep", false)
		c.check(t, "locks/sweep")

		time.AfterFunc(time.Minute, func() { release(t, sweep) })
		push := must(t)(locks(t, c, "push", time.Hour).Push(t.Context(), "1"))
		c.check(t, "locks/push/1")
		release(t, push)
	})
}

// hooked is a cache that calls before ahead of each write of a lock.
type hooked struct {
	cache
	before func()
}

func (h hooked) Create(ctx context.Context, key string, data []byte) error {
	h.before()
	return h.cache.Create(ctx, key, data)
}

func TestPushGivesWayToASweepThatBeganMeanwhile(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		// The sweep takes its lock, and sees no push, after the push saw no sweep.
		h := hooked{c, func() { must(t)(locks(t, c, "sweep", 0).Sweep(t.Context(), false)) }}
		_, err := locks(t, h, "push", 0).Push(t.Context(), "1")
		checkHeld(t, err, "locks/sweep", "sweep", false)
		c.check(t, "locks/sweep")
	})
}

func TestPushIDs(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		for _, id := range []string{"", ".", "..", "a/b", "../sweep"} {
			if _, err := locks(t, c, "push", 0).Push(t.Context(), id); err == nil {
				t.Errorf("Push(%q) succeeded", id)
			}
		}
		must(t)(locks(t, c, "one", 0).Push(t.Context(), "1"))
		_, err := locks(t, c, "two", 0).Push(t.Context(), "1")
		checkHeld(t, err, "locks/push/1", "one", false)
	})
}

func TestCancelledWaitLeavesNoLock(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		must(t)(locks(t, c, "push", 0).Push(t.Context(), "1"))
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Minute, cancel)
		if _, err := locks(t, c, "sweep", time.Hour).Sweep(ctx, false); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		c.check(t, "locks/push/1")
	})
}

func TestCancelledHolderReleases(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		ctx, cancel := context.WithCancel(t.Context())
		sweep := must(t)(locks(t, c, "sweep", 0).Sweep(ctx, false))
		cancel()
		if err := sweep.Release(ctx); err != nil {
			t.Error(err)
		}
		c.check(t)
	})
}

// lossy is a cache whose writes of a lock take effect and yet fail.
type lossy struct {
	cache
	err error
}

func (l lossy) Create(ctx context.Context, key string, data []byte) error {
	return errors.Join(l.cache.Create(ctx, key, data), l.err)
}

func TestLostAnswerIsNotALostLock(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		// fs.ErrExist is what the retry of a write whose answer was lost gets.
		for _, err := range []error{fs.ErrExist, errors.New("connection reset")} {
			sweep := must(t)(locks(t, lossy{c, err}, "sweep", 0).Sweep(t.Context(), false))
			c.check(t, "locks/sweep")
			release(t, sweep)
			c.check(t)
		}
	})
}

// flaky is a cache whose deletions fail until a time. They take effect, or not.
type flaky struct {
	cache
	until   time.Time
	deletes bool
}

func (f flaky) Delete(ctx context.Context, key string) error {
	if time.Now().Before(f.until) {
		if f.deletes {
			return errors.Join(errors.New("connection reset"), f.cache.Delete(ctx, key))
		}
		return errors.New("service unavailable")
	}
	return f.cache.Delete(ctx, key)
}

func TestReleaseOutlastsAnOutage(t *testing.T) {
	bubble(t, func(t *testing.T, c cache) {
		for _, deletes := range []bool{false, true} {
			f := flaky{c, time.Now().Add(20 * time.Second), deletes}
			release(t, must(t)(locks(t, f, "sweep", 0).Sweep(t.Context(), false)))
			c.check(t)
		}
		f := flaky{c, time.Now().Add(time.Hour), false}
		if err := must(t)(locks(t, f, "sweep", 0).Sweep(t.Context(), false)).Release(t.Context()); err == nil {
			t.Error("a release that never succeeded did not fail")
		}
	})
}
