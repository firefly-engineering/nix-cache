package main

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/firefly-engineering/nix-cache/internal/storage"
)

// location is what a cache argument names: a bucket, or else a directory.
type location struct {
	dir    string
	bucket *storage.S3Config
	// nixURL is what Nix calls the cache.
	nixURL *url.URL
}

// open returns the cache, and what the caller calls when done with it.
func (l location) open() (cache storage.Storage, done func(), err error) {
	if l.bucket != nil {
		return storage.NewS3(*l.bucket), func() {}, nil
	}
	dir, err := storage.OpenDir(l.dir)
	if err != nil {
		return nil, nil, err
	}
	return dir, func() { dir.Close() }, nil //nolint:errcheck // nothing is written through the handle itself
}

// parseCache reads a cache argument: a directory, relative to the working directory, or a URL.
func parseCache(arg string, sys system) (location, error) {
	if !strings.Contains(arg, "://") {
		if !filepath.IsAbs(arg) {
			arg = filepath.Join(sys.dir, arg)
		}
		return directory(arg), nil
	}
	u, err := url.Parse(arg)
	if err != nil {
		return location{}, err
	}
	if u.Scheme == "s3" {
		bucket, err := parseBucket(u, sys)
		if err != nil {
			return location{}, fmt.Errorf("%s: %w", arg, err)
		}
		return location{bucket: bucket, nixURL: u}, nil
	}
	if u.Scheme != "file" || u.Host != "" || u.Path == "" || u.RawQuery != "" || u.Fragment != "" {
		return location{}, fmt.Errorf("not a directory, a file:///<directory> URL or an s3://<bucket> one: %s", arg)
	}
	return directory(u.Path), nil
}

func directory(dir string) location {
	return location{dir: dir, nixURL: &url.URL{Scheme: "file", Path: dir}}
}

// parseBucket reads the URL of Nix's S3 store, of which it takes the parameters that say where the
// bucket is, plus the compression parameters passed through to Nix, and no other.
func parseBucket(u *url.URL, sys system) (*storage.S3Config, error) {
	if u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.Fragment != "" {
		return nil, errors.New("not the URL of a bucket, s3://<bucket>")
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, err
	}
	cfg := &storage.S3Config{Bucket: u.Host, Region: "us-east-1", HTTP: sys.http} // Nix's default region
	scheme := "https"
	for name, values := range params {
		switch value := values[0]; name {
		case "endpoint":
			cfg.Endpoint = value
		case "region":
			cfg.Region = value
		case "scheme":
			scheme = value
		case "compression", "compression-level":
			// Passed through to Nix unchanged; does not affect how the bucket is opened.
		default:
			return nil, fmt.Errorf("unknown parameter %q", name)
		}
	}
	if cfg.Endpoint != "" {
		if !strings.Contains(cfg.Endpoint, "://") {
			cfg.Endpoint = scheme + "://" + cfg.Endpoint
		}
		endpoint, err := url.Parse(cfg.Endpoint)
		if err != nil {
			return nil, err
		}
		if (endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.Host == "" {
			return nil, fmt.Errorf("the endpoint is not a host or an http URL: %q", cfg.Endpoint)
		}
	}
	cfg.Credentials = aws.Credentials{
		AccessKeyID:     sys.getenv("AWS_ACCESS_KEY_ID"),
		SecretAccessKey: sys.getenv("AWS_SECRET_ACCESS_KEY"),
		SessionToken:    sys.getenv("AWS_SESSION_TOKEN"),
	}
	if !cfg.Credentials.HasKeys() {
		return nil, errors.New("AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are not both set")
	}
	return cfg, nil
}
