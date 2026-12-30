// Package storage is the bucket a cache lives in, reduced to what the commands need of it.
package storage

import (
	"context"
	"time"
)

// RootsPrefix starts the key of every roots file of a cache: a push writes them, a sweep reads them.
const RootsPrefix = "roots/"

// Object is one stored object, without its content.
type Object struct {
	Key     string
	Size    int64
	Created time.Time
}

// Storage holds objects under keys whose parts are separated by slashes.
type Storage interface {
	// List returns the objects whose key starts with prefix, sorted by key.
	List(ctx context.Context, prefix string) ([]Object, error)
	// ListTop returns the objects whose key has no slash, sorted by key, without listing the others.
	ListTop(ctx context.Context) ([]Object, error)
	// Read returns an object's content, or an error that is fs.ErrNotExist when there is none.
	Read(ctx context.Context, key string) ([]byte, error)
	// Write creates an object or replaces it. A reader sees all of the content or none.
	Write(ctx context.Context, key string, data []byte) error
	// Create writes an object only if there is none under the key; otherwise it leaves that one alone
	// and returns an error that is fs.ErrExist. Of several concurrent calls for a key, one succeeds.
	// After any error the object may still be the caller's: a write whose answer was lost took effect.
	Create(ctx context.Context, key string, data []byte) error
	// Copy makes an object, or replaces it, with the content of another. It is a new object: its creation
	// time is the copy's. The storage does it, and the content is never whole in memory.
	Copy(ctx context.Context, from, to string) error
	// Delete removes an object. There being none is not an error.
	Delete(ctx context.Context, key string) error
}
