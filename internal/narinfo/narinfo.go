// Package narinfo reads the .narinfo files of a Nix binary cache.
package narinfo

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
)

// Info is what a narinfo says of one store path, as far as a push and a sweep need it.
type Info struct {
	StorePath string
	// URL is the key of the path's NAR, relative to the cache.
	URL string
	// References are the base names of the store paths this one needs, itself possibly included.
	References []string
	// FileSize is the size of the NAR as stored, or 0 when the narinfo does not say.
	FileSize int64
}

// Parse reads a narinfo: one `Key: value` per line. Keys it does not know are ignored. A narinfo
// without StorePath, URL or References is an error, so that a truncated one is never taken for a
// path that needs nothing.
func Parse(data []byte) (Info, error) {
	var info Info
	seen := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimRight(line, "\r\n")
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return Info{}, fmt.Errorf("not a `Key: value` line: %q", line)
		}
		value = strings.TrimSpace(value)
		switch key {
		case "StorePath":
			if _, err := Hash(value); err != nil {
				return Info{}, err
			}
			info.StorePath = value
		case "URL":
			info.URL = value
		case "References":
			info.References = strings.Fields(value)
			for _, ref := range info.References {
				if _, err := Hash(ref); err != nil {
					return Info{}, err
				}
			}
		case "FileSize":
			size, err := strconv.ParseInt(value, 10, 64)
			if err != nil || size < 0 {
				return Info{}, fmt.Errorf("not a FileSize: %q", value)
			}
			info.FileSize = size
		default:
			continue // Sig, for one, may come several times.
		}
		if seen[key] {
			return Info{}, fmt.Errorf("%s is given twice", key)
		}
		seen[key] = true
	}
	if info.StorePath == "" || info.URL == "" || !seen["References"] {
		return Info{}, errors.New("StorePath, URL or References is missing")
	}
	return info, nil
}

// Suffix ends the key of every narinfo of a cache.
const Suffix = ".narinfo"

// Key returns the key of the narinfo of a store path, given whole or by its base name.
func Key(storePath string) (string, error) {
	hash, err := Hash(storePath)
	if err != nil {
		return "", err
	}
	return hash + Suffix, nil
}

const (
	hashLen = 32
	// alphabet is Nix's base 32: no e, o, t or u.
	alphabet = "0123456789abcdfghijklmnpqrsvwxyz"
)

// Hash returns the hash of a store path or of its base name: what its narinfo is named after.
func Hash(storePath string) (string, error) {
	hash, name, _ := strings.Cut(path.Base(storePath), "-")
	if name == "" || len(hash) != hashLen || strings.Trim(hash, alphabet) != "" {
		return "", fmt.Errorf("not a store path: %q", storePath)
	}
	return hash, nil
}
