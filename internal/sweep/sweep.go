// Package sweep collects the garbage of a cache: it moves to the trash what no kept root reaches
// (docs/spec.md, section 6).
package sweep

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/narinfo"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// Options are the parameters of a sweep.
type Options struct {
	// Retention is how long a roots file keeps its roots once it is no longer the newest, or the
	// newest complete one, of its ref and job.
	Retention time.Duration
	// Grace is the age under which no object is removed, whatever reaches it.
	Grace time.Duration
	// DryRun removes nothing and reports what a real run would.
	DryRun bool
	// DeleteUnrooted lets a sweep remove narinfos even when no path is marked.
	DeleteUnrooted bool
	// OwnLock is the key of the lock the caller holds for this sweep, if any. It is left out of
	// Report.Holdings so a locked sweep reports the same cache as a dry run.
	OwnLock string
}

// ErrUnrooted is returned when no path is marked and a sweep would remove at least one narinfo,
// unless Options.DeleteUnrooted is set.
var ErrUnrooted = errors.New("no path is marked")

// Tally is the count and size in bytes of a group of objects.
type Tally struct {
	Objects int
	Bytes   int64
}

func (t *Tally) add(size int64) {
	t.Objects++
	t.Bytes += size
}

// Holdings are the objects a sweep saw in the cache before removing anything, by kind
// (docs/spec.md, section 4).
type Holdings struct {
	NARs       Tally
	Narinfos   Tally
	RootsFiles Tally
	Locks      Tally
	Trash      Tally
	Other      Tally
}

// Total is the count and size in bytes of all objects in h.
func (h Holdings) Total() Tally {
	return Tally{
		Objects: h.NARs.Objects + h.Narinfos.Objects + h.RootsFiles.Objects + h.Locks.Objects + h.Trash.Objects + h.Other.Objects,
		Bytes:   h.NARs.Bytes + h.Narinfos.Bytes + h.RootsFiles.Bytes + h.Locks.Bytes + h.Trash.Bytes + h.Other.Bytes,
	}
}

// Report is what a sweep did, or what a dry run would have done.
type Report struct {
	// RootsFiles is the number of roots files kept, and Roots of the distinct roots they list.
	RootsFiles, Roots int
	// Marked is the number of paths of the cache the kept roots reach.
	Marked int
	// Holdings is what the sweep saw in the cache before removing anything.
	Holdings Holdings
	// Removed are the objects moved to the trash, in order.
	Removed []Removed
	// Incomplete are the kept roots files that are not complete, in the order of their keys.
	Incomplete []Incomplete
	// Missing are the paths a marked path names that the cache does not have. An absent root is not
	// one of them: it makes its roots files incomplete.
	Missing []Missing
	// WouldRefuse is true on a dry run that a real sweep with the same options would refuse
	// with ErrUnrooted.
	WouldRefuse bool
}

// Removed is one removed object.
type Removed struct {
	// Key is where the object was: a real sweep moved it to TrashPrefix+Key.
	Key  string
	Size int64
	// StorePath is the path a narinfo described; it is empty for any other object.
	StorePath string
}

// Incomplete is a roots file that lists no root, or a root the cache does not have: what a push that
// failed or was cancelled leaves.
type Incomplete struct {
	Key string
	// Roots is the number of distinct roots it lists, and Absent of those with no narinfo.
	Roots, Absent int
}

// Missing is a path that is not in the cache.
type Missing struct {
	Path string
	// Referrer is the first store path found to name it.
	Referrer string
}

// Bytes is the size of all that was removed.
func (r Report) Bytes() int64 {
	var sum int64
	for _, o := range r.Removed {
		sum += o.Size
	}
	return sum
}

// TrashPrefix starts the key of every object a sweep removed; its own key follows. A sweep lists
// it only to report its size, and never reads or removes anything under it: emptying it is for the
// bucket's lifecycle rule, or in a directory for a person.
const TrashPrefix = "trash/"

// Sweep removes, among the objects older than the grace period, the narinfos no kept root reaches,
// then the NARs no remaining narinfo names, then the roots files not kept. It decides everything
// before it removes anything, and an object it cannot make sense of stops it there. When no path is
// marked and at least one narinfo would be removed, a real sweep refuses with ErrUnrooted and
// removes nothing, unless Options.DeleteUnrooted is set.
//
// To remove an object is to copy it under TrashPrefix, then delete it. When the copy fails the object
// stays. When either fails the sweep stops: to go on could take the NAR of a narinfo that stayed. The
// report holds what was removed until then.
//
// It takes no lock: a caller that shares the cache with pushes holds one around it.
func Sweep(ctx context.Context, st storage.Storage, clock func() time.Time, opts Options) (Report, error) {
	// Read before the listing, so that an object is never taken for older than it is.
	now := clock()
	c, err := list(ctx, st, opts.OwnLock)
	if err != nil {
		return Report{}, fmt.Errorf("list the cache: %w", err)
	}

	infos, err := readNarinfos(ctx, st, c.narinfos)
	if err != nil {
		return Report{}, err
	}
	files, err := readRootsFiles(ctx, st, c.roots)
	if err != nil {
		return Report{}, err
	}
	kept := keptRootsFiles(files, infos, now, opts.Retention)
	roots := collectRoots(files, kept)
	marked, missing, err := mark(roots, infos)
	if err != nil {
		return Report{}, err
	}
	report := Report{
		RootsFiles: len(kept),
		Roots:      len(roots),
		Marked:     len(marked),
		Holdings:   c.holdings,
		Incomplete: incompleteRootsFiles(files, kept, infos),
		Missing:    missing,
	}

	expired := func(o storage.Object) bool { return now.Sub(o.Created) > opts.Grace }
	var doomed []Removed
	doomedNarinfos := 0
	named := map[string]bool{} // the NARs the remaining narinfos name
	for _, o := range c.narinfos {
		info := infos[o.Key]
		if marked[o.Key] || !expired(o) {
			named[info.URL] = true
			continue
		}
		doomedNarinfos++
		doomed = append(doomed, Removed{Key: o.Key, Size: o.Size, StorePath: info.StorePath})
	}
	for _, o := range c.nars {
		if !named[o.Key] && expired(o) {
			doomed = append(doomed, Removed{Key: o.Key, Size: o.Size})
		}
	}
	for _, o := range c.roots {
		if !kept[o.Key] && expired(o) {
			doomed = append(doomed, Removed{Key: o.Key, Size: o.Size})
		}
	}

	refuse := len(marked) == 0 && doomedNarinfos > 0 && !opts.DeleteUnrooted
	if opts.DryRun {
		report.Removed = doomed
		report.WouldRefuse = refuse
		return report, nil
	}
	if refuse {
		noun := "narinfos"
		if doomedNarinfos == 1 {
			noun = "narinfo"
		}
		return report, fmt.Errorf("%w: refusing to remove %d %s", ErrUnrooted, doomedNarinfos, noun)
	}
	for _, d := range doomed {
		if err := st.Copy(ctx, d.Key, TrashPrefix+d.Key); err != nil {
			return report, fmt.Errorf("copy %s to %s: %w", d.Key, TrashPrefix, err)
		}
		if err := st.Delete(ctx, d.Key); err != nil {
			return report, fmt.Errorf("delete %s: %w", d.Key, err)
		}
		report.Removed = append(report.Removed, d)
	}
	return report, nil
}

const narPrefix = "nar/"

// contents are the objects of a cache a sweep may remove, by kind, plus the holdings of every
// object listed before removal.
type contents struct {
	narinfos, nars, roots []storage.Object
	holdings              Holdings
}

func list(ctx context.Context, st storage.Storage, ownLock string) (c contents, err error) {
	objects, err := st.List(ctx, "")
	if err != nil {
		return c, err
	}
	for _, o := range objects {
		if ownLock != "" && o.Key == ownLock {
			continue
		}
		switch {
		case strings.HasPrefix(o.Key, TrashPrefix):
			c.holdings.Trash.add(o.Size)
		case strings.HasPrefix(o.Key, narPrefix):
			c.nars = append(c.nars, o)
			c.holdings.NARs.add(o.Size)
		case strings.HasSuffix(o.Key, narinfo.Suffix) && !strings.Contains(o.Key, "/"):
			c.narinfos = append(c.narinfos, o)
			c.holdings.Narinfos.add(o.Size)
		case strings.HasPrefix(o.Key, storage.RootsPrefix):
			c.roots = append(c.roots, o)
			c.holdings.RootsFiles.add(o.Size)
		case strings.HasPrefix(o.Key, storage.LocksPrefix):
			c.holdings.Locks.add(o.Size)
		default:
			c.holdings.Other.add(o.Size)
		}
	}
	return c, nil
}

// refJob is the (ref, job) pair a roots file belongs to: dir is the key's directory
// (roots/<owner>/<repo>/<ref>) and job is everything after the first '-' of its base name.
type refJob struct {
	dir, job string
}

func parseRefJob(key string) (refJob, error) {
	commit, job, ok := strings.Cut(path.Base(key), "-")
	if !ok || commit == "" || job == "" {
		return refJob{}, fmt.Errorf("roots file %s is not <commit>-<job>", key)
	}
	return refJob{dir: path.Dir(key), job: job}, nil
}

// rootsFile is one parsed roots file of the cache.
type rootsFile struct {
	key     string
	refJob  refJob
	created time.Time
	roots   []string // distinct store paths in order
}

// absent returns how many of the roots of f have no narinfo in infos.
func (f rootsFile) absent(infos map[string]narinfo.Info) int {
	n := 0
	for _, root := range f.roots {
		if !hasNarinfo(infos, root) {
			n++
		}
	}
	return n
}

// complete reports whether f lists at least one root and every one has a narinfo in infos.
func (f rootsFile) complete(infos map[string]narinfo.Info) bool {
	return len(f.roots) > 0 && f.absent(infos) == 0
}

// hasNarinfo reports whether storePath has a narinfo in infos.
func hasNarinfo(infos map[string]narinfo.Info, storePath string) bool {
	key, err := narinfo.Key(storePath)
	if err != nil {
		return false
	}
	_, ok := infos[key]
	return ok
}

// incompleteRootsFiles returns the kept files that are not complete, in order.
func incompleteRootsFiles(files []rootsFile, kept map[string]bool, infos map[string]narinfo.Info) []Incomplete {
	var incomplete []Incomplete
	for _, f := range files {
		if kept[f.key] && !f.complete(infos) {
			incomplete = append(incomplete, Incomplete{Key: f.key, Roots: len(f.roots), Absent: f.absent(infos)})
		}
	}
	return incomplete
}

// keptRootsFiles returns the keys of the newest roots file of each (ref, job), of the newest
// complete roots file of each (ref, job), and of every one younger than the retention. Files of
// one (ref, job) created at the same time are treated alike: a bucket's times are only so precise.
func keptRootsFiles(files []rootsFile, infos map[string]narinfo.Info, now time.Time, retention time.Duration) map[string]bool {
	complete := make([]bool, len(files))
	newest := map[refJob]time.Time{}
	newestComplete := map[refJob]time.Time{}
	for i, f := range files {
		if t, ok := newest[f.refJob]; !ok || f.created.After(t) {
			newest[f.refJob] = f.created
		}
		if f.complete(infos) {
			complete[i] = true
			if t, ok := newestComplete[f.refJob]; !ok || f.created.After(t) {
				newestComplete[f.refJob] = f.created
			}
		}
	}
	kept := map[string]bool{}
	for i, f := range files {
		if now.Sub(f.created) < retention ||
			f.created.Equal(newest[f.refJob]) ||
			(complete[i] && f.created.Equal(newestComplete[f.refJob])) {
			kept[f.key] = true
		}
	}
	return kept
}

func readNarinfos(ctx context.Context, st storage.Storage, objects []storage.Object) (map[string]narinfo.Info, error) {
	infos := make(map[string]narinfo.Info, len(objects))
	for _, o := range objects {
		data, err := st.Read(ctx, o.Key)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", o.Key, err)
		}
		info, err := narinfo.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", o.Key, err)
		}
		// A URL that is not the key of a NAR would leave the NAR it means looking unnamed.
		if info.URL != path.Clean(info.URL) || !strings.HasPrefix(info.URL, narPrefix) {
			return nil, fmt.Errorf("read %s: its URL is not a key under %s: %q", o.Key, narPrefix, info.URL)
		}
		infos[o.Key] = info
	}
	return infos, nil
}

// link is a store path and the store path that references it, if it is not a root.
type link struct{ path, referrer string }

// readRootsFiles reads and parses every roots file of the cache, one store path per line.
func readRootsFiles(ctx context.Context, st storage.Storage, objects []storage.Object) ([]rootsFile, error) {
	files := make([]rootsFile, len(objects))
	for i, o := range objects {
		rj, err := parseRefJob(o.Key)
		if err != nil {
			return nil, err
		}
		data, err := st.Read(ctx, o.Key)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", o.Key, err)
		}
		var roots []string
		seen := map[string]bool{}
		for line := range strings.Lines(string(data)) {
			root := strings.TrimSpace(line)
			if root == "" || seen[root] {
				continue
			}
			if _, err := narinfo.Hash(root); err != nil {
				return nil, fmt.Errorf("read %s: %w", o.Key, err)
			}
			seen[root] = true
			roots = append(roots, root)
		}
		files[i] = rootsFile{key: o.Key, refJob: rj, created: o.Created, roots: roots}
	}
	return files, nil
}

// collectRoots returns the distinct roots the kept files list, in order.
func collectRoots(files []rootsFile, kept map[string]bool) []string {
	var roots []string
	seen := map[string]bool{}
	for _, f := range files {
		if !kept[f.key] {
			continue
		}
		for _, root := range f.roots {
			if seen[root] {
				continue
			}
			seen[root] = true
			roots = append(roots, root)
		}
	}
	return roots
}

// mark follows the references from the roots the cache has, and returns the keys of the narinfos it
// reaches and the references that have none. An absent root is among them only if a marked path names it.
func mark(roots []string, infos map[string]narinfo.Info) (marked map[string]bool, missing []Missing, err error) {
	marked = map[string]bool{}
	seen := map[string]bool{}
	var queue []link
	for _, root := range roots {
		if hasNarinfo(infos, root) {
			queue = append(queue, link{path: root})
		}
	}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		key, err := narinfo.Key(next.path)
		if err != nil {
			return nil, nil, fmt.Errorf("named by %s: %w", next.referrer, err)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		info, ok := infos[key]
		if !ok {
			missing = append(missing, Missing{Path: next.path, Referrer: next.referrer})
			continue
		}
		marked[key] = true
		for _, ref := range info.References {
			// References are base names, in the store of the path that has them.
			ref = path.Join(path.Dir(info.StorePath), ref)
			queue = append(queue, link{path: ref, referrer: info.StorePath})
		}
	}
	return marked, missing, nil
}
