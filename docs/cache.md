# The cache

What exists, and what it is called. No secret value is here. Created for
[#3](https://github.com/firefly-engineering/nix-cache/issues/3).

| What | Value |
|---|---|
| Host | Cloudflare R2, account `2ba4549d287e7a7be07d486016086399` |
| Bucket | `nix-cache` |
| S3 endpoint | `2ba4549d287e7a7be07d486016086399.r2.cloudflarestorage.com`, region `auto` |
| `cache` input of the action | its default, in [`action.yml`](../action.yml): a workflow does not write it |
| Public hostname | `nix-cache.firefly.engineering` (also in [`substituter/action.yml`](../substituter/action.yml), for workflows) |
| Public key | `nix-cache.firefly.engineering-1:1fSDm8pYmZv1D3Lh01rjH98hF1cXShcpRJwyLa2FDLQ=` (also there) |

The bucket and its hostname are Pulumi resources in
[`.org`](https://github.com/firefly-engineering/.org/blob/main/src/r2.ts). The tokens, the signing
key and `nix-cache-info` were made by hand: a token's secret would be in that repository's state.

## Secrets

Organisation secrets of firefly-engineering, each visible only to the repositories named.

| Secret | Holds | Visible to |
|---|---|---|
| `NIX_CACHE_PUSH_ACCESS_KEY_ID` | the push token's id | `nix-cache`, `toolbox` |
| `NIX_CACHE_PUSH_SECRET_ACCESS_KEY` | the push token's secret | `nix-cache`, `toolbox` |
| `NIX_CACHE_SIGNING_KEY` | the secret half of the signing key | `nix-cache`, `toolbox` |
| `NIX_CACHE_SWEEP_ACCESS_KEY_ID` | the sweep token's id | `nix-cache` |
| `NIX_CACHE_SWEEP_SECRET_ACCESS_KEY` | the sweep token's secret | `nix-cache` |

The two tokens are R2 API tokens named `nix-cache-push` and `nix-cache-sweep`, both "Object Read &
Write" on this bucket only. They have the same rights and are two so that either can be revoked
alone ([spec, section 5](spec.md#5-push)).

## `nix-cache-info`

Written once, by hand:

```
StoreDir: /nix/store
WantMassQuery: 1
Priority: 41
```

`Priority: 41` puts the cache after `cache.nixos.org` (40): a path both have comes from there.

## Undo a sweep

A sweep moves what it removes from `<key>` to `trash/<key>`, and lists the keys in its report. One
that failed or was killed may have moved an object it does not list: `trash/` itself has them all. The
bucket's lifecycle rule deletes an object there 7 days after the sweep; until then, copy it back.

While no sweep runs, with the sweep token in `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, for
each key:

```sh
key='nar/<file hash>.nar.xz' # as in the report, without trash/
aws s3api copy-object --region auto \
  --endpoint-url https://2ba4549d287e7a7be07d486016086399.r2.cloudflarestorage.com \
  --bucket nix-cache --copy-source "nix-cache/trash/$key" --key "$key"
```

- Copy the NARs first, then the narinfos: a narinfo with no NAR makes a client's build fail.
- A path needs the narinfo and the NAR of its whole closure.
- The copies are new objects, so a sweep leaves them alone for the grace period (7 days). After that
  they go again, unless a kept root reaches them: push the paths again, or fix what lost their root.
- Do not copy back a roots file unless you mean its roots to be the current ones of its ref and job:
  being new, it counts as their newest. The one that was the newest until then goes at the next sweep
  if it is older than the retention (30 days), and so do the paths that only it reaches.

In a cache on disk, where nothing empties `trash/` but a person, the same is
`cp trash/<key> <key>`, without `-p`: the copy's time must be now.
