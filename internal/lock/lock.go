// Package lock makes pushes and a sweep of one cache exclude each other, through objects of the
// cache (docs/spec.md, sections 4 to 6). Any number of pushes run together; a sweep runs alone.
//
// Each side creates its own lock first and looks for the other's after, so that of a push and a
// sweep that start together at least one sees the other.
package lock

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/storage"
)

const (
	sweepKey   = storage.LocksPrefix + "sweep"
	pushPrefix = storage.LocksPrefix + "push/"

	// poll is the time between two looks at a lock that is waited for.
	poll = 10 * time.Second
	// settle bounds the requests that take and release a lock. They outlive a cancelled context: one
	// cut short would leave the lock behind.
	settle = 30 * time.Second
)

// Locks are the locks of one cache, as one command sees them.
type Locks struct {
	Storage storage.Storage
	// Clock tells the age of a lock. Waiting goes by the system's.
	Clock func() time.Time
	// Holder is one line that tells a person who holds the locks taken here.
	Holder string
	// Stale is the age past which a lock's holder is taken for dead.
	Stale time.Duration
	// Wait is how long to wait for the locks of the other side to go.
	Wait time.Duration
	// Note is told what a person watching should know: a wait, a stale lock removed.
	Note func(string)
}

// HeldError says that a lock is in the way.
type HeldError struct {
	Key string
	// Holder is who holds it, or empty when the lock does not say.
	Holder string
	Age    time.Duration
	// Stale says the lock is older than Locks.Stale.
	Stale bool
}

func (e *HeldError) Error() string {
	holder := e.Holder
	if holder == "" {
		holder = "an unknown holder"
	}
	text := fmt.Sprintf("%s is held by %s, for %s", e.Key, holder, max(e.Age, 0).Round(time.Second))
	if e.Stale {
		text += ": it is stale"
	}
	return text
}

// Lock is a lock that is held.
type Lock struct {
	storage storage.Storage
	key     string
	// content is the holder's line, then a line no other lock has.
	content string
}

// Key is the key of this lock in the storage.
func (k *Lock) Key() string { return k.key }

// Sweep takes the lock of a sweep, then waits for the running pushes to end. It removes the locks
// of pushes that are stale. It fails with a *HeldError at once when another sweep holds the lock,
// unless that lock is stale and breakStale is set, and when a push outlasts the wait.
//
// Breaking a lock is a person's decision, for one sweep at a time: two that break the same lock at
// the same moment can both end up running.
func (l Locks) Sweep(ctx context.Context, breakStale bool) (*Lock, error) {
	lock, err := l.take(ctx, sweepKey)
	if held, ok := errors.AsType[*HeldError](err); ok && held.Stale && breakStale {
		if err := l.remove(ctx, held); err != nil {
			return nil, err
		}
		lock, err = l.take(ctx, sweepKey)
	}
	if err != nil {
		return nil, err
	}
	if err := l.wait(ctx, l.freshPushes); err != nil {
		return nil, errors.Join(err, lock.Release(ctx))
	}
	return lock, nil
}

// Push takes the lock of the push id, once no sweep holds its own. It fails with a *HeldError when
// a sweep outlasts the wait, or another push of the same id does. An id names one run of one job:
// were it shared, a killed push would block the next until its lock is stale.
func (l Locks) Push(ctx context.Context, id string) (*Lock, error) {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "/") {
		return nil, fmt.Errorf("not the id of a push: %q", id)
	}
	var lock *Lock
	err := l.wait(ctx, func(ctx context.Context) error {
		if err := l.heldAt(ctx, sweepKey); err != nil {
			return err
		}
		taken, err := l.take(ctx, pushPrefix+id)
		if err != nil {
			return err
		}
		// A sweep that began since may have looked before the lock was there.
		if err := l.heldAt(ctx, sweepKey); err != nil {
			if failed := taken.Release(ctx); failed != nil {
				return failed
			}
			return err
		}
		lock = taken
		return nil
	})
	return lock, err
}

// Release removes the lock, even when ctx is cancelled. It fails when the lock is no longer the one
// that was taken: someone broke it, and may have changed the cache at the same time as its holder.
func (k *Lock) Release(ctx context.Context) error {
	ctx, cancel := settling(ctx)
	defer cancel()
	// A lock left behind blocks every push and sweep, so a failure is worth trying again.
	for tried := false; ; {
		mine, err := k.mine(ctx)
		if err == nil && !mine {
			if tried {
				return nil // the delete that failed took effect
			}
			return fmt.Errorf("%s was removed while it was held: something else may have run at the same time", k.key)
		}
		if err == nil {
			tried = true
			err = k.storage.Delete(ctx, k.key)
		}
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("release %s, which may still be there: %w", k.key, err)
		case <-time.After(time.Second):
		}
	}
}

// settling returns a context for the requests that take or release a lock: see settle.
func settling(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settle)
}

// mine says whether the lock in the storage is this one.
func (k *Lock) mine(ctx context.Context) (bool, error) {
	data, err := k.storage.Read(ctx, k.key)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return string(data) == k.content, err
}

// take creates the lock at key, or fails with a *HeldError when there is one.
func (l Locks) take(ctx context.Context, key string) (*Lock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	settled, cancel := settling(ctx)
	defer cancel()
	lock := &Lock{storage: l.Storage, key: key, content: l.Holder + "\n" + rand.Text() + "\n"}
	err := l.Storage.Create(settled, key, []byte(lock.content))
	if err == nil {
		return lock, nil
	}
	// A write whose answer was lost took effect, and its retry is refused because of it.
	again, cancel := settling(ctx)
	defer cancel()
	if mine, readErr := lock.mine(again); readErr != nil {
		return nil, fmt.Errorf("take %s, which may be there now: %w", key, errors.Join(err, readErr))
	} else if mine {
		return lock, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("take %s: %w", key, err)
	}
	if err := l.heldAt(ctx, key); err != nil {
		return nil, err
	}
	return nil, &HeldError{Key: key} // it went in between: its holder was there a moment ago
}

// heldAt fails with a *HeldError when there is a lock at key.
func (l Locks) heldAt(ctx context.Context, key string) error {
	held, err := l.held(ctx, key)
	if err != nil {
		return err
	}
	for _, h := range held {
		if h.Key == key { // and not a longer key
			return h
		}
	}
	return nil
}

// freshPushes fails with a *HeldError for each push that runs, and removes the locks of the stale.
func (l Locks) freshPushes(ctx context.Context) error {
	held, err := l.held(ctx, pushPrefix)
	if err != nil {
		return err
	}
	var fresh []error
	for _, h := range held {
		if !h.Stale {
			fresh = append(fresh, h)
		} else if err := l.remove(ctx, h); err != nil {
			return err
		}
	}
	return errors.Join(fresh...)
}

// held returns the locks whose key starts with prefix.
func (l Locks) held(ctx context.Context, prefix string) ([]*HeldError, error) {
	// Read before the listing, so that a lock is never taken for older than it is.
	now := l.Clock()
	objects, err := l.Storage.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("list the locks: %w", err)
	}
	var held []*HeldError
	for _, o := range objects {
		data, err := l.Storage.Read(ctx, o.Key)
		if errors.Is(err, fs.ErrNotExist) {
			continue // released since the listing
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", o.Key, err)
		}
		holder, _, _ := strings.Cut(string(data), "\n")
		age := now.Sub(o.Created)
		held = append(held, &HeldError{Key: o.Key, Holder: holder, Age: age, Stale: age > l.Stale})
	}
	return held, nil
}

// remove removes a stale lock of someone else's.
func (l Locks) remove(ctx context.Context, held *HeldError) error {
	if err := l.Storage.Delete(ctx, held.Key); err != nil {
		return fmt.Errorf("remove %s: %w", held.Key, err)
	}
	l.Note(held.Error() + ", and removed")
	return nil
}

// wait calls check until it no longer fails with a *HeldError, or l.Wait has passed.
func (l Locks) wait(ctx context.Context, check func(context.Context) error) error {
	deadline := time.Now().Add(l.Wait)
	for noted := false; ; noted = true {
		err := check(ctx)
		if _, held := errors.AsType[*HeldError](err); !held {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return fmt.Errorf("gave up after waiting %s: %w", l.Wait, err)
		}
		if !noted {
			l.Note(fmt.Sprintf("waiting up to %s: %v", l.Wait, err))
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(min(left, poll)):
		}
	}
}
