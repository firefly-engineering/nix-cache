package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// S3Config says where a bucket is and how to reach it.
type S3Config struct {
	// Endpoint is the URL of an S3-compatible service; empty means AWS's own in Region.
	Endpoint string
	Region   string
	Bucket   string
	// Credentials sign every request.
	Credentials aws.Credentials
	// HTTP sends the requests.
	HTTP s3.HTTPClient
}

// S3 is a bucket of an S3-compatible service.
type S3 struct {
	client *s3.Client
	bucket *string
}

var _ Storage = (*S3)(nil)

// NewS3 returns the bucket cfg describes, without contacting it.
func NewS3(cfg S3Config) *S3 {
	opts := s3.Options{
		Region:     cfg.Region,
		HTTPClient: cfg.HTTP,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return cfg.Credentials, nil
		}),
		// The one form every compatible service has, needing no DNS name per bucket.
		UsePathStyle: true,
		// The checksums the SDK adds by default are AWS's own: other services refuse them.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		// S3's answer to a conditional write that met another request on the key: it decided
		// nothing, and asks for a retry.
		Retryer: retry.AddWithErrorCodes(retry.NewStandard(), "ConditionalRequestConflict"),
	}
	if cfg.Endpoint != "" {
		opts.BaseEndpoint = &cfg.Endpoint
	}
	return &S3{client: s3.New(opts), bucket: &cfg.Bucket}
}

// List implements Storage. An object's creation time is its last modification, to the second.
func (b *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	return b.list(ctx, &s3.ListObjectsV2Input{Prefix: &prefix})
}

// ListTop implements Storage.
func (b *S3) ListTop(ctx context.Context) ([]Object, error) {
	return b.list(ctx, &s3.ListObjectsV2Input{Delimiter: aws.String("/")})
}

func (b *S3) list(ctx context.Context, in *s3.ListObjectsV2Input) ([]Object, error) {
	in.Bucket = b.bucket
	var objects []Object
	pages := s3.NewListObjectsV2Paginator(b.client, in)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			// A zero time would make the object old enough to delete.
			if o.Key == nil || o.LastModified == nil {
				return nil, fmt.Errorf("the service listed an object without its key or time: %q", aws.ToString(o.Key))
			}
			objects = append(objects, Object{Key: *o.Key, Size: aws.ToInt64(o.Size), Created: *o.LastModified})
		}
	}
	// Not every service lists in the order of the keys.
	slices.SortFunc(objects, func(a, b Object) int { return strings.Compare(a.Key, b.Key) })
	return objects, nil
}

// Read implements Storage.
func (b *S3) Read(ctx context.Context, key string) (data []byte, err error) {
	out, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: b.bucket, Key: &key})
	if err != nil {
		if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
			return nil, fmt.Errorf("%w: %w", fs.ErrNotExist, err)
		}
		return nil, err
	}
	defer func() { err = errors.Join(err, out.Body.Close()) }()
	return io.ReadAll(out.Body)
}

// Write implements Storage.
func (b *S3) Write(ctx context.Context, key string, data []byte) error {
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{Bucket: b.bucket, Key: &key, Body: bytes.NewReader(data)})
	return err
}

// Create implements Storage.
func (b *S3) Create(ctx context.Context, key string, data []byte) error {
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: b.bucket, Key: &key, Body: bytes.NewReader(data), IfNoneMatch: aws.String("*"),
	})
	if api, ok := errors.AsType[smithy.APIError](err); ok && api.ErrorCode() == "PreconditionFailed" {
		return fmt.Errorf("%w: %w", fs.ErrExist, err)
	}
	return err
}

// copySourceForm turns what url.QueryEscape returns into the form every service reads the same: a space is
// %20 and not a plus, and a slash is itself.
var copySourceForm = strings.NewReplacer("+", "%20", "%2F", "/")

// Copy implements Storage, by one request that copies inside the bucket. S3 refuses that for an object
// over 5 GiB, which only a multipart copy takes: Copy then fails, and nothing is copied.
func (b *S3) Copy(ctx context.Context, from, to string) error {
	_, err := b.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: b.bucket, Key: &to,
		CopySource: aws.String(copySourceForm.Replace(url.QueryEscape(*b.bucket + "/" + from))),
	})
	return err
}

// Delete implements Storage.
func (b *S3) Delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: b.bucket, Key: &key})
	return err
}
