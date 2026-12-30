package push

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sync"

	"github.com/firefly-engineering/nix-cache/internal/narinfo"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// maxReads is how many narinfos are read at once: a closure has thousands, each a request to a bucket.
const maxReads = 10

// notCached returns the roots whose closure the cache does not hold whole, in order. A root's own
// narinfo is not enough to tell: a sweep that stopped partway may have removed a reference's. The
// answer holds for as long as the push's lock does.
func notCached(ctx context.Context, st storage.Storage, roots []string) ([]string, error) {
	seen := map[string]bool{}
	referrers := map[string][]string{}
	var broken []string // the paths that are absent, then those that reach one
	for level := roots; len(level) > 0; {
		infos, err := readNarinfos(ctx, st, level)
		if err != nil {
			return nil, err
		}
		for _, p := range level {
			seen[p] = true
		}
		var next []string
		for i, p := range level {
			if infos[i] == nil {
				broken = append(broken, p)
				continue
			}
			for _, ref := range infos[i].References {
				ref = path.Join(path.Dir(p), ref) // it is a base name, in the store of the path that has it
				referrers[ref] = append(referrers[ref], p)
				if !seen[ref] {
					seen[ref] = true
					next = append(next, ref)
				}
			}
		}
		level = next
	}

	isBroken := map[string]bool{}
	for len(broken) > 0 {
		p := broken[0]
		broken = broken[1:]
		if !isBroken[p] {
			isBroken[p] = true
			broken = append(broken, referrers[p]...)
		}
	}
	return slices.DeleteFunc(slices.Clone(roots), func(root string) bool { return !isBroken[root] }), nil
}

// readNarinfos returns the narinfo of each store path, nil for one the cache does not have. The first
// that cannot be read stops it.
func readNarinfos(ctx context.Context, st storage.Storage, storePaths []string) ([]*narinfo.Info, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	infos := make([]*narinfo.Info, len(storePaths))
	slots := make(chan struct{}, maxReads)
	var reads sync.WaitGroup
	for i, p := range storePaths {
		slots <- struct{}{}
		reads.Go(func() {
			defer func() { <-slots }()
			info, err := readNarinfo(ctx, st, p)
			if err != nil {
				cancel(err)
			}
			infos[i] = info
		})
	}
	reads.Wait()
	return infos, context.Cause(ctx)
}

// readNarinfo returns nil when the cache does not have the path.
func readNarinfo(ctx context.Context, st storage.Storage, storePath string) (*narinfo.Info, error) {
	key, err := narinfo.Key(storePath)
	if err != nil {
		return nil, err
	}
	data, err := st.Read(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // absent is an answer, and not an error
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	info, err := narinfo.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	if info.StorePath != storePath {
		return nil, fmt.Errorf("read %s: it is of %s, not of %s", key, info.StorePath, storePath)
	}
	return &info, nil
}
