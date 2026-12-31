# The cache

What exists, and what it is called. No secret value is here. Created for
[#3](https://github.com/firefly-engineering/nix-cache/issues/3).

| What | Value |
|---|---|
| Host | Cloudflare R2, account `2ba4549d287e7a7be07d486016086399` |
| Bucket | `nix-cache` |
| S3 endpoint | `2ba4549d287e7a7be07d486016086399.r2.cloudflarestorage.com`, region `auto` |
| `cache` input of the action | its default, in [`action.yml`](../action.yml): a workflow does not write it |
| Compression | `zstd`, level 9 (in the action's default `cache` URL) |
| Public hostname | `nix-cache.firefly.engineering` (also in [`substituter/action.yml`](../substituter/action.yml), for workflows) |
| Public key | `nix-cache.firefly.engineering-1:1fSDm8pYmZv1D3Lh01rjH98hF1cXShcpRJwyLa2FDLQ=` (also there) |

The bucket and its hostname are Pulumi resources in
[`.org`](https://github.com/firefly-engineering/.org/blob/main/src/r2.ts). The tokens, the signing
key and `nix-cache-info` were made by hand: a token's secret would be in that repository's state.

## Secrets

Organisation secrets of firefly-engineering, each visible only to the repositories named.

| Secret | Holds | Visible to |
|---|---|---|
| `NIX_CACHE_PUSH_ACCESS_KEY_ID` | the push token's id | `devbox`, `nix-cache`, `playpen`, `quartermaster`, `src`, `teller`, `toolbox`, `turnkey` |
| `NIX_CACHE_PUSH_SECRET_ACCESS_KEY` | the push token's secret | `devbox`, `nix-cache`, `playpen`, `quartermaster`, `src`, `teller`, `toolbox`, `turnkey` |
| `NIX_CACHE_SIGNING_KEY` | the secret half of the signing key | `devbox`, `nix-cache`, `playpen`, `quartermaster`, `src`, `teller`, `toolbox`, `turnkey` |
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

## Compression

The action's default `cache` URL sets `compression=zstd&compression-level=9` (Nix enables
parallel compression for `zstd` by default). Nix's own default, single-threaded `xz`, took an
hour or more on a first push of a whole `toolbox` system.

On the `aarch64-linux` `lean4-mathlib` archive (6.58 GB uncompressed), `zstd -9` used roughly
1/20 of the CPU time of `xz -6` at 1.70 GB instead of 1.32 GB (+29%). If that ratio holds across
`toolbox`, one generation grows from about 18 GB to about 23 GB (see the storage price table in
[spec, section 8](spec.md#8-costs)), and consumers download about 29% more.

Objects already in the bucket stay compressed as they were pushed: a bucket holding both `xz`
and `zstd` archives is valid, and sweeps handle both.

## Sweep

[`.github/workflows/sweep.yml`](../.github/workflows/sweep.yml) runs `nix-cache sweep` against the
bucket every Sunday at 04:00 UTC and on manual dispatch, with the sweep secrets above. Only one
sweep runs at a time (`concurrency`, without cancelling an in-progress run), and the job time limit
(300 minutes) stays under the 6-hour stale-lock age.

Manual dispatch accepts three inputs:

- `dry-run` (default `true`): runs with `--dry-run` even when `SWEEP_DELETES` is `true`. Uncheck it
  to remove objects when `SWEEP_DELETES` is `true`.
- `retention` (default `30d`): how long a roots file keeps its roots once it is no longer the newest,
  or the newest complete one, of its ref and job.
- `grace` (default `7d`): age under which nothing is removed.

### Reading a report

Each run writes its report to the job log and a summary to the workflow's job summary. This is
where to read the cache's size, week after week: the public hostname does not list, and no bucket
token sits on a developer's machine.

- **Mode, retention and grace**: the heading says `Sweep (dry run)` when `--dry-run` was passed,
  and `Sweep` when the run may remove objects to `trash/`.
- **Cache objects**: total objects and bytes the sweep saw in the cache before removing anything,
  followed by the breakdown by kind (`NARs`, `narinfos`, `roots files`, `locks`, `trash`, and
  `other`), each with exact bytes and a human-readable figure (for example `18.4 GiB`). `trash`
  is shown apart from live NARs and narinfos; objects there are still billed until the 7-day
  lifecycle rule deletes them.
- **Roots kept**: distinct roots across the kept roots files (`roots kept: <R>, in <F> roots files`).
- **Paths marked**: store paths in the cache reached from those kept roots.
- **Removed / would remove to `trash/`**: count and total bytes of objects moved to `trash/` (or
  that a real sweep would move). Bytes stop being billed 7 days later, when the bucket's lifecycle
  rule empties `trash/`.
- **Incomplete roots files**: kept roots files that list no root, or a root whose `.narinfo` is
  absent from the cache: what a failed or cancelled push leaves. They do not fail the job.
- **Missing references**: paths named by a marked path's `References` whose `.narinfo` is absent
  from the cache. The sweep still completes, and the workflow fails the job afterward so missing
  references are seen.

In the job log (and up to 200 lines in the job summary):

- `remove <bytes> <key> [<store path>]`: an object removed to `trash/<key>` (or that a dry run
  would remove). Narinfos include their store path.
- `incomplete <key> <absent> of <roots> roots absent`: each incomplete roots file.
- `missing <store path> named by <referrer>`: each missing reference and the store path that named
  it.

If a dry run marks zero paths while narinfos would be removed, the summary shows a warning that a
real sweep would refuse without `--delete-unrooted`. The workflow never passes `--delete-unrooted`.

### Switching deletion on

With no configuration, the workflow always passes `--dry-run` and removes nothing.

1. Run a manual dry run (`gh workflow run sweep.yml`) and read its job summary and log to confirm
   that kept roots, marked paths, and the objects that would move to `trash/` look right.
2. Confirm the bucket's 7-day lifecycle rule on `trash/` is in place, so moved objects are freed.
3. Set the repository variable `SWEEP_DELETES` to `true` (Settings → Secrets and variables →
   Actions → Variables, or `gh variable set SWEEP_DELETES --body true`).

Any value other than `true`, or deleting the variable (`gh variable delete SWEEP_DELETES`), puts
scheduled and manual runs back into dry-run mode. Even with `SWEEP_DELETES` set to `true`, a manual
dispatch defaults `dry-run` to `true` so you can still preview a run before unchecking it.

If a real sweep removes something it should not have, see [Undo a sweep](#undo-a-sweep).

## Undo a sweep

A sweep moves what it removes from `<key>` to `trash/<key>`, and lists the keys in its report (the
full list is in the workflow's job log, and the first 200 lines are in the job summary). One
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
