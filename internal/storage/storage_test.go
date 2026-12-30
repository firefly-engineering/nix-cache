package storage_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"

	"github.com/firefly-engineering/nix-cache/internal/cachetest"
	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// adapters open an empty storage, and tell the time it gives an object created now.
var adapters = map[string]func(t *testing.T) (storage.Storage, func() time.Time){
	"directory": func(t *testing.T) (storage.Storage, func() time.Time) {
		dir, _ := openDir(t)
		return dir, time.Now
	},
	"S3": func(t *testing.T) (storage.Storage, func() time.Time) {
		return storage.NewS3(cachetest.NewBucket(t).Config), func() time.Time { return cachetest.Now }
	},
}

// onEach runs a test on every adapter.
func onEach(t *testing.T, test func(t *testing.T, st storage.Storage, now func() time.Time)) {
	for name, open := range adapters {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, now := open(t)
			test(t, st, now)
		})
	}
}

func TestListsWhatItWrote(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, now func() time.Time) {
		before := now().Truncate(time.Second) // S3's times are to the second
		for key, data := range map[string]string{"nar/b.nar": "bb", "nar/a.nar": "a", "narrow": "", "x.narinfo": "xxx"} {
			if err := st.Write(t.Context(), key, []byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		after := now()
		for _, tc := range []struct {
			prefix string
			want   []string
		}{
			{"", []string{"nar/a.nar", "nar/b.nar", "narrow", "x.narinfo"}},
			{"nar/", []string{"nar/a.nar", "nar/b.nar"}},
			{"nar", []string{"nar/a.nar", "nar/b.nar", "narrow"}}, // a prefix of the key, not a directory
			{"roots/", nil},
		} {
			objects, err := st.List(t.Context(), tc.prefix)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, o := range objects {
				keys = append(keys, o.Key)
				if o.Created.Before(before) || o.Created.After(after) {
					t.Errorf("%s was created %v, want between %v and %v", o.Key, o.Created, before, after)
				}
				if o.Key == "nar/b.nar" && o.Size != 2 {
					t.Errorf("the size of %s is %d, want 2", o.Key, o.Size)
				}
			}
			if !slices.Equal(keys, tc.want) {
				t.Errorf("List(%q) = %q, want %q", tc.prefix, keys, tc.want)
			}
		}
	})
}

func TestReadsWritesAndDeletes(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, _ func() time.Time) {
		const key = "roots/o/r/feature/a b+c/c-job" // a ref may hold what a URL escapes
		for _, data := range []string{"one", "two"} {
			if err := st.Write(t.Context(), key, []byte(data)); err != nil {
				t.Fatal(err)
			}
			if got, err := st.Read(t.Context(), key); err != nil || string(got) != data {
				t.Errorf("Read = %q, %v, want %q", got, err, data)
			}
		}
		for range 2 { // the second time there is nothing to delete
			if err := st.Delete(t.Context(), key); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.Read(t.Context(), key); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Read of a deleted object: %v, want fs.ErrNotExist", err)
		}
	})
}

func TestCreateLeavesAnExistingObject(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, _ func() time.Time) {
		const key = "locks/sweep"
		if err := st.Create(t.Context(), key, []byte("first")); err != nil {
			t.Fatal(err)
		}
		if err := st.Create(t.Context(), key, []byte("second")); !errors.Is(err, fs.ErrExist) {
			t.Errorf("Create over an object: %v, want fs.ErrExist", err)
		}
		if got, err := st.Read(t.Context(), key); err != nil || string(got) != "first" {
			t.Errorf("Read = %q, %v, want the first content", got, err)
		}
		if objects, err := st.List(t.Context(), ""); err != nil || len(objects) != 1 {
			t.Errorf("List = %+v, %v, want one object", objects, err)
		}
		if err := st.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if err := st.Create(t.Context(), key, nil); err != nil {
			t.Errorf("Create after a delete: %v", err)
		}
	})
}

func TestConcurrentCreatesHaveOneWinner(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, _ func() time.Time) {
		var won atomic.Int32
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				err := st.Create(t.Context(), "locks/sweep", fmt.Append(nil, i))
				if err == nil {
					won.Add(1)
				} else if !errors.Is(err, fs.ErrExist) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Errorf("%d creates succeeded, want 1", won.Load())
		}
	})
}

func TestS3ListsPastOnePage(t *testing.T) {
	t.Parallel()
	st := storage.NewS3(cachetest.NewBucket(t).Config)
	const n = 1001 // a page holds 1000
	for i := range n {
		if err := st.Write(t.Context(), fmt.Sprintf("nar/%04d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	if objects, err := st.List(t.Context(), "nar/"); err != nil || len(objects) != n {
		t.Errorf("List returned %d objects, %v, want %d", len(objects), err, n)
	}
}

func TestS3CreateRetriesAConflict(t *testing.T) {
	t.Parallel()
	var refused atomic.Bool
	st := storage.NewS3(cachetest.NewBucket(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refused.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", gofakes3.ErrConditionalRequestConflict) //nolint:errcheck // a test server's answer
				return
			}
			next.ServeHTTP(w, r)
		})
	}).Config)
	if err := st.Create(t.Context(), "locks/sweep", []byte("x")); err != nil || !refused.Load() {
		t.Errorf("Create = %v, refused first: %v", err, refused.Load())
	}
}

func TestS3MissingBucketIsNotAMissingObject(t *testing.T) {
	t.Parallel()
	cfg := cachetest.NewBucket(t).Config
	cfg.Bucket = "absent"
	if _, err := storage.NewS3(cfg).Read(t.Context(), "locks/sweep"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Read = %v, want an error that is not fs.ErrNotExist", err)
	}
}

func TestListTopLeavesOutWhatIsUnderAPrefix(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, _ func() time.Time) {
		for _, key := range []string{"nar/a.nar", "trash/x.narinfo", "trash/nar/a.nar", "y.narinfo", "x.narinfo"} {
			if err := st.Write(t.Context(), key, []byte(key)); err != nil {
				t.Fatal(err)
			}
		}
		objects, err := st.ListTop(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, o := range objects {
			keys = append(keys, o.Key)
		}
		if want := []string{"x.narinfo", "y.narinfo"}; !slices.Equal(keys, want) {
			t.Errorf("ListTop = %q, want %q", keys, want)
		}
	})
}

func TestCopyIsANewObject(t *testing.T) {
	t.Parallel()
	const from = "roots/o/r/feature/a b+c%2F/c-job" // a ref may hold what a URL escapes
	const to = "trash/" + from
	check := func(t *testing.T, st storage.Storage, since time.Time) {
		t.Helper()
		for _, key := range []string{from, to} {
			if got, err := st.Read(t.Context(), key); err != nil || string(got) != "new" {
				t.Errorf("Read(%q) = %q, %v, want the content of the source", key, got, err)
			}
		}
		objects, err := st.List(t.Context(), to)
		if err != nil || len(objects) != 1 {
			t.Fatalf("List = %+v, %v, want the copy", objects, err)
		}
		if objects[0].Created.Before(since.Truncate(time.Second)) {
			t.Errorf("the copy was created %v, want no earlier than %v", objects[0].Created, since)
		}
	}
	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		dir, root := openDir(t)
		if err := errors.Join(dir.Write(t.Context(), to, []byte("old")), dir.Write(t.Context(), from, []byte("new"))); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(root, from), past, past); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := dir.Copy(t.Context(), from, to); err != nil {
			t.Fatal(err)
		}
		check(t, dir, now)
	})
	t.Run("S3", func(t *testing.T) {
		t.Parallel()
		bucket := cachetest.NewBucket(t)
		st := storage.NewS3(bucket.Config)
		if err := errors.Join(st.Write(t.Context(), to, []byte("old")), st.Write(t.Context(), from, []byte("new"))); err != nil {
			t.Fatal(err)
		}
		bucket.Advance(time.Hour)
		if err := st.Copy(t.Context(), from, to); err != nil {
			t.Fatal(err)
		}
		check(t, st, cachetest.Now.Add(time.Hour))
	})
}

func TestCopyOfNothingFails(t *testing.T) {
	t.Parallel()
	onEach(t, func(t *testing.T, st storage.Storage, _ func() time.Time) {
		if err := st.Copy(t.Context(), "absent", "trash/absent"); err == nil {
			t.Error("Copy of an absent object succeeded")
		}
		if objects, err := st.List(t.Context(), ""); err != nil || len(objects) != 0 {
			t.Errorf("List = %+v, %v, want nothing", objects, err)
		}
	})
}

// S3 may answer 200 before it copies, and say in the body that the copy failed.
func TestS3CopyHeedsAnErrorInA200(t *testing.T) {
	t.Parallel()
	st := storage.NewS3(cachetest.NewBucket(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>") //nolint:errcheck // a test server's answer
				return
			}
			next.ServeHTTP(w, r)
		})
	}).Config)
	if err := st.Write(t.Context(), "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Copy(t.Context(), "a", "trash/a"); err == nil {
		t.Error("Copy succeeded, and copied nothing")
	}
}
