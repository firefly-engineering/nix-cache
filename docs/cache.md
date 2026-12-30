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
