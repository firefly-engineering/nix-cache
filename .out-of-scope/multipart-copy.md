# Multipart copy in the sweep

The sweep moves an object to `trash/` with one `CopyObject` request. It does not fall back to a
multipart copy (`UploadPartCopy`) for an object over the 5 GiB S3 copies that way.

## Why this is out of scope

A push with the default settings cannot create such an object. `nix copy` to S3 has
`multipart-upload=false` by default, so each NAR is one `PutObject`, which
[R2 limits to 4.995 GiB](https://developers.cloudflare.com/r2/platform/limits/).

A multipart copy would add an upload to create, complete and abort, and the test S3 server does not
implement `UploadPartCopy`, so tests would only check the requests against our own emulation.

Reconsider if a push turns `multipart-upload` on, or if objects reach the bucket another way. Until
then, such an object stays where it is and stops the sweep, as the comment on `S3.Copy` says.

## Prior requests

- [#38](https://github.com/firefly-engineering/nix-cache/issues/38): "The sweep stops at an object over 5 GiB, which S3 does not copy in one request"
