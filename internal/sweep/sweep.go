// Package sweep collects the garbage of a cache: it deletes what no kept root reaches
// (docs/spec.md, section 6).
package sweep

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/nix-cache/internal/narinfo"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// Options are the parameters of a sweep.
type Options struct {
	// Retention is how long a roots file keeps its roots when a newer one exists for its ref and job.
	Retention time.Duration
	// Grace is the age under which no object is deleted, whatever reaches it.
	Grace time.Duration
	// DryRun deletes nothing and reports what a real run would.
	DryRun bool
	// DeleteUnrooted lets a sweep delete narinfos even when no path is marked.
	DeleteUnrooted bool
}

// ErrUnrooted is returned when no path is marked and a sweep would delete at least one narinfo,
// unless Options.DeleteUnrooted is set.
var ErrUnrooted = errors.New("no path is marked")

// Report is what a sweep did, or what a dry run would have done.
type Report struct {
	// RootsFiles is the number of roots files kept, and Roots of the distinct roots they list.
	RootsFiles, Roots int
	// Marked is the number of paths of the cache the kept roots reach.
	Marked int
	// Deleted are the objects deleted, in order.
	Deleted []Deleted
	// Missing are the paths a kept root or a marked path names that the cache does not have.
	Missing []Missing
	// WouldRefuse is true on a dry run that a real sweep with the same options would refuse
	// with ErrUnrooted.
	WouldRefuse bool
}

// Deleted is one deleted object.
type Deleted struct {
	Key  string
	Size int64
	// StorePath is the path a narinfo described; it is empty for any other object.
	StorePath string
}

// Missing is a path that is not in the cache.
type Missing struct {
	Path string
	// Referrer is the first store path or roots file found to name it.
	Referrer string
}

// Bytes is the size of all that was deleted.
func (r Report) Bytes() int64 {
	var sum int64
	for _, d := range r.Deleted {
		sum += d.Size
	}
	return sum
}

// Sweep deletes, among the objects older than the grace period, the narinfos no kept root reaches,
// then the NARs no remaining narinfo names, then the roots files not kept. It decides everything
// before it deletes anything, and an object it cannot make sense of stops it there. When no path is
// marked and at least one narinfo would be deleted, a real sweep refuses with ErrUnrooted and
// deletes nothing, unless Options.DeleteUnrooted is set. When a deletion fails it stops, and the
// report holds what was deleted until then.
//
// It takes no lock: a caller that shares the cache with pushes holds one around it.
func Sweep(ctx context.Context, st storage.Storage, clock func() time.Time, opts Options) (Report, error) {
	// Read before the listing, so that an object is never taken for older than it is.
	now := clock()
	objects, err := st.List(ctx, "")
	if err != nil {
		return Report{}, fmt.Errorf("list the cache: %w", err)
	}
	c := classify(objects)

	kept, err := keptRootsFiles(c.roots, now, opts.Retention)
	if err != nil {
		return Report{}, err
	}
	infos, err := readNarinfos(ctx, st, c.narinfos)
	if err != nil {
		return Report{}, err
	}
	roots, err := readRoots(ctx, st, c.roots, kept)
	if err != nil {
		return Report{}, err
	}
	marked, missing, err := mark(roots, infos)
	if err != nil {
		return Report{}, err
	}
	report := Report{RootsFiles: len(kept), Roots: len(roots), Marked: len(marked), Missing: missing}

	expired := func(o storage.Object) bool { return now.Sub(o.Created) > opts.Grace }
	var doomed []Deleted
	doomedNarinfos := 0
	named := map[string]bool{} // the NARs the remaining narinfos name
	for _, o := range c.narinfos {
		info := infos[o.Key]
		if marked[o.Key] || !expired(o) {
			named[info.URL] = true
			continue
		}
		doomedNarinfos++
		doomed = append(doomed, Deleted{Key: o.Key, Size: o.Size, StorePath: info.StorePath})
	}
	for _, o := range c.nars {
		if !named[o.Key] && expired(o) {
			doomed = append(doomed, Deleted{Key: o.Key, Size: o.Size})
		}
	}
	for _, o := range c.roots {
		if !kept[o.Key] && expired(o) {
			doomed = append(doomed, Deleted{Key: o.Key, Size: o.Size})
		}
	}

	refuse := len(marked) == 0 && doomedNarinfos > 0 && !opts.DeleteUnrooted
	if opts.DryRun {
		report.Deleted = doomed
		report.WouldRefuse = refuse
		return report, nil
	}
	if refuse {
		noun := "narinfos"
		if doomedNarinfos == 1 {
			noun = "narinfo"
		}
		return report, fmt.Errorf("%w: refusing to delete %d %s", ErrUnrooted, doomedNarinfos, noun)
	}
	for _, d := range doomed {
		if err := st.Delete(ctx, d.Key); err != nil {
			return report, fmt.Errorf("delete %s: %w", d.Key, err)
		}
		report.Deleted = append(report.Deleted, d)
	}
	return report, nil
}

const narPrefix = "nar/"

// contents are the objects of a cache a sweep may delete, by kind. It leaves any other alone.
type contents struct {
	narinfos, nars, roots []storage.Object
}

func classify(objects []storage.Object) contents {
	var c contents
	for _, o := range objects {
		switch {
		case strings.HasPrefix(o.Key, narPrefix):
			c.nars = append(c.nars, o)
		case strings.HasPrefix(o.Key, storage.RootsPrefix):
			c.roots = append(c.roots, o)
		case strings.HasSuffix(o.Key, narinfo.Suffix) && !strings.Contains(o.Key, "/"):
			c.narinfos = append(c.narinfos, o)
		}
	}
	return c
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

// keptRootsFiles returns the keys of the newest roots file of each (ref, job) and of every one
// younger than the retention. Files of one (ref, job) created at the same time are all the newest:
// a bucket's times are only so precise.
func keptRootsFiles(files []storage.Object, now time.Time, retention time.Duration) (map[string]bool, error) {
	keys := make([]refJob, len(files))
	newest := map[refJob]time.Time{}
	for i, f := range files {
		rj, err := parseRefJob(f.Key)
		if err != nil {
			return nil, err
		}
		keys[i] = rj
		if f.Created.After(newest[rj]) {
			newest[rj] = f.Created
		}
	}
	kept := map[string]bool{}
	for i, f := range files {
		if now.Sub(f.Created) < retention || f.Created.Equal(newest[keys[i]]) {
			kept[f.Key] = true
		}
	}
	return kept, nil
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

// link is a store path and what names it.
type link struct{ path, referrer string }

// readRoots returns the distinct roots the kept files list, one store path per line.
func readRoots(ctx context.Context, st storage.Storage, files []storage.Object, kept map[string]bool) ([]link, error) {
	var roots []link
	seen := map[string]bool{}
	for _, f := range files {
		if !kept[f.Key] {
			continue
		}
		data, err := st.Read(ctx, f.Key)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f.Key, err)
		}
		for line := range strings.Lines(string(data)) {
			root := strings.TrimSpace(line)
			if root == "" || seen[root] {
				continue
			}
			if _, err := narinfo.Hash(root); err != nil {
				return nil, fmt.Errorf("read %s: %w", f.Key, err)
			}
			seen[root] = true
			roots = append(roots, link{path: root, referrer: f.Key})
		}
	}
	return roots, nil
}

// mark follows the references from the roots, and returns the keys of the narinfos it reaches and
// the paths that have none.
func mark(roots []link, infos map[string]narinfo.Info) (marked map[string]bool, missing []Missing, err error) {
	marked = map[string]bool{}
	seen := map[string]bool{}
	queue := slices.Clone(roots)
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
