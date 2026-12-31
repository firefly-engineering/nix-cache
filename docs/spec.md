# nix-cache: specification of the initial scope

A Nix binary cache for firefly-engineering on a plain object-storage bucket, with no server and
no database. It replaces the `firefly-toolbox` cache on Cachix.

Status: proposal. Section 9 lists what is still to decide; nothing is provisioned.

## 1. Why

- One generation of `toolbox` packages is about 18 GB compressed: 9.5 GB for `x86_64-linux` and
  8.4 GB for `aarch64-linux`, measured on 2026-12-29 by walking every package's closure through
  the narinfos of the Cachix cache and of `cache.nixos.org`. The Cachix free tier holds less and
  evicts least-recently-used paths at its limit.
- A cache server with a database (niks3, attic) buys garbage collection and concurrent uploads.
  At this size the storage that collection saves costs less than running the server: see
  section 8.
- Reads need nothing but HTTPS on a bucket, so the read path has no part of ours that can be down.

## 2. Terms

- **Cache**: the bucket, laid out as a Nix binary cache (`nix-cache-info`, `<hash>.narinfo`,
  `nar/<file hash>.nar.<ext>`).
- **Push**: one CI job declaring roots, and copying into the cache the closures it does not hold yet.
- **Root**: a store path a push declares live. A **roots file** is the list of roots of one push.
- **Sweep**: one run of the garbage collection.
- **Lock**: an object in the bucket that makes pushes and a sweep exclude each other.

## 3. Scope

In:

1. The bucket's layout and settings (public reads, a lifecycle rule that empties `trash/`).
2. A signing key, and the `substituters` and `trusted-public-keys` lines consumers add.
3. `push`: a composite GitHub action that copies closures, writes a roots file and respects the lock.
4. `sweep`: a command and a scheduled workflow that delete what no kept root reaches.
5. `toolbox` pushing to it, alongside Cachix until the new cache is proven.

Out, for now:

- Private caches and per-user access. Everything in the cache is public.
- `aarch64-darwin` outputs. They are in no cache today (499 of 509 package outputs are missing
  from both); adding them is a change to `toolbox`'s CI, not to this design.
- Deduplication, a dashboard, pull-through of other caches.
- Leaving out paths `cache.nixos.org` already has. Nix refuses to add a path whose references are
  missing from the destination, so a push copies whole closures. Measured cost: 1.05 GB per
  system, 11% on top.

## 4. Layout of the bucket

| Key | Written by | Holds |
|---|---|---|
| `nix-cache-info` | once, by hand | `StoreDir`, `WantMassQuery: 1`, `Priority` |
| `<hash>.narinfo`, `nar/…` | `nix copy` | the cache |
| `roots/<owner>/<repo>/<ref>/<commit>-<job>` | `push` | one store path per line |
| `locks/push/<run id>` | `push` | who holds it; exists while that push runs |
| `locks/sweep` | `sweep` | who holds it; exists while a sweep runs |
| `trash/<key>` | `sweep` | the object a sweep removed from `<key>`; the bucket deletes it 7 days later |

A lock's first line says who holds it, for a person to read. Its second is random, and tells the
lock from any other: a holder removes only its own.

A roots file's time is its object's creation time. In `<commit>-<job>`, `<commit>` ends at the
first `-` and everything after it is `<job>` (dashes included). `<commit>` also tells run attempts
of the same commit apart, so a re-run does not replace an earlier roots file. `<job>` must be
distinct for each push of a commit, matrix legs included. Nothing else in the bucket is state: a
sweep reads only what this table lists, and not `trash/`.

## 5. Push

Inputs: the store paths to push, the bucket's URL and credentials, the signing key. The credentials
and the key are never on a command line: `nix copy` gets the credentials in its environment, and the
key in a file that is there only while it runs. With no path to push, a push does nothing, or fails
if told that there must be one (`--require-paths`).

1. If `locks/sweep` exists, wait for it to go, up to a limit (`--wait`, 1 hour), then fail.
2. Create `locks/push/<run id>`, then look for `locks/sweep` again: a sweep that began since step 1
   may not have seen this push. If there is one, delete the lock and go back to step 1. The id is of
   one run of one job, so no two pushes share a lock.
3. Write the roots file. It is written before the copy, so a sweep that starts later already
   sees these roots. `<job>` has no slash, differs between any two pushes of a commit, and is the
   same at the next commit. GitHub's own `github.job` is not enough: every leg of a matrix has the
   same. The action adds the system and a digest of the workflow, the job, the matrix values and an
   optional name. `<commit>` has no dash, so the first one ends it; the action appends the run id
   and attempt (`<commit>.<run id>.<attempt>`) so each attempt writes its own roots file instead of
   replacing an earlier one. `<ref>` is the full one, `refs/heads/main`: a branch and a tag may
   share a short name.
4. Leave out of the copy every root whose whole closure is in the cache: each narinfo reached from
   it through `References` is there. Its own narinfo is not enough, as a sweep that stopped partway
   may have removed a reference's. Such a root need not be in the local store, so a job can root
   all its outputs without downloading those it did not build. The push's lock keeps a sweep from
   removing the closure meanwhile. A narinfo that cannot be read, or that is of another path,
   fails the push.
5. `nix copy --to 's3://…?secret-key=…'` the closures of the other roots, with Nix's memory of what
   the cache has turned off (`narinfo-cache-positive-ttl`): a sweep may have deleted it since. Nix
   first fetches a root that is not in the local store from the job's substituters; one that is
   nowhere fails the push. With no root left to copy, Nix is not run.
6. Delete `locks/push/<run id>`, on failure and on a signal too.

A push whose job is killed leaves its lock. A lock older than the longest allowed job (`--stale`,
6 hours) is stale, and a sweep ignores and removes it.

Pushes and the sweep each have their own bucket credential, so either can be revoked alone. Both
may delete objects: the bucket host has no long-lived token that writes without deleting, and a
push deletes its own lock. Only the sweep removes cache objects and roots files, as a rule of the
code and not of the key. A leaked push key can write, overwrite and delete any object in the
bucket, but not sign a path.

## 6. Sweep

1. Create `locks/sweep` only if it does not exist (a conditional write); stop if it does, and say
   who holds it. One that is stale is removed only with `--break-lock`, by a person who knows that
   its holder is dead, for one sweep at a time: two that break the same lock at the same moment can
   both run.
2. Wait until no fresh `locks/push/*` remains, up to a limit (`--wait`, 1 hour); give up and remove
   the lock if pushes never drain.
3. Choose the kept roots: for each `<owner>/<repo>/<ref>` and `<job>`, the newest roots file,
   the newest complete roots file, and every roots file younger than the retention. A roots file is
   complete when it lists at least one root and every root has a narinfo in the cache (Nix adds a
   path only after its references, so a root's narinfo means its closure was copied; a sweep that
   stopped partway since may have left a hole in it, which the next push of the root fills). Files of one
   ref and job with the same creation time are treated alike.
4. Mark: follow `References` from the kept roots through the narinfos. A reference whose narinfo
   is missing is reported, never fatal to the sweep; the scheduled workflow fails its job for it,
   as the cache is damaged.

   A kept roots file that is not complete is no damage, but what a failed or cancelled push leaves.
   The report has one line for it, with its key and how many of its roots are absent, and counts it
   in `incomplete roots files`; it does not fail the job. Its roots that are in the cache are kept
   like any other. An absent root is a missing reference only if a marked path names it too. A root
   whose narinfo was lost after a complete push looks the same as one never copied, and is reported
   the same way.
5. Remove, among objects older than the grace period: every narinfo not marked, then every NAR
   that no remaining narinfo names, then every roots file not kept. If no path was marked and at
   least one narinfo would be removed, refuse and remove nothing unless `--delete-unrooted` is
   given. To remove an object is to copy it to `trash/<key>` and then delete it: an object whose
   copy fails stays where it is.
6. Remove `locks/sweep`: on a failure and on a signal too, whatever the step.

`--dry-run` does steps 3 to 5 without removing and prints the paths and bytes it would free,
warning if a real sweep would refuse. It takes no lock.

The report's totals include what the sweep saw in the cache before removing anything, taken from
the single listing it already makes: total objects and bytes (`cache objects`), and the same for
each kind from section 4 (`NARs`, `narinfos`, `roots files`, `locks`, `trash`, and `other`), with
each byte count printed as a plain integer and a human-readable figure beside it (for example
`18.4 GiB`). A real sweep leaves its own `locks/sweep` out of those totals so it reports the same
holdings as a dry run.

The bucket's host keeps no deleted object and no earlier version of one (Cloudflare R2 has neither
soft delete nor versioning), so the sweep keeps them itself. A lifecycle rule of the bucket deletes
an object under `trash/` 7 days after it got there; the copy is a new object, so the days count
from the sweep. The sweep lists `trash/` only to count its objects and bytes, and never reads or
removes anything under it. Until the rule acts, a person undoes a sweep by copying `trash/<key>`
back to `<key>`. The bytes are freed, and stop being billed, only then.

Defaults: retention 30 days, grace 7 days. Both are arguments.

What can still go wrong, and what covers it:

| Risk | Cover |
|---|---|
| A sweep deletes what a concurrent push skipped as present | the two locks |
| A sweep runs against a bucket whose roots are missing or empty | it refuses to delete narinfos when no path is marked, unless `--delete-unrooted` is given |
| A failed push leaves a roots file whose roots are missing from the cache | each run attempt writes its own roots key, and the sweep also keeps the newest complete roots file of the ref and job; it reports the incomplete one apart from missing references, and the job does not fail |
| A wrong sweep | removed objects stay under `trash/` for 7 days, and are copied back by hand |
| A client remembers a deleted path (Nix caches a narinfo lookup for up to 30 days) and fails to fetch it | it builds locally with `fallback = true`; retention keeps this to paths nobody has built for a month |

## 7. Tests

- `sweep` against a bucket on local disk (the same code over a filesystem), built by real
  `nix copy --to file://…` of small closures: an unreachable path goes, a shared dependency of a
  kept root stays, a young object stays, a shared NAR stays while one narinfo names it.
- The lock: a sweep that finds a fresh push lock deletes nothing; a stale one is removed.
- `push` with the real `nix`, to a directory and to an S3 server in process; with a fake one, that
  the roots file and the lock are there when the copy starts. A root the cache holds, a closure
  with a hole, a root only a substituter has, and one that is nowhere.
- Before the first real sweep: a dry run against the real bucket, its list read by a person.

## 8. Costs

All usage-billed. Unit prices read from the vendors' pages on 2026-12-29; the totals are arithmetic.

| Stored / downloaded a month | Cloudflare R2 | Backblaze B2 | Google Cloud Storage |
|---|---|---|---|
| 25 GB / 50 GB | $0.28 | $0.17 | $8.30 |
| 50 GB / 200 GB | $0.74 | $0.85 | $26.80 |
| 100 GB / 200 GB | $1.67 | $0.70 | $27.80 |

GCS is mostly its download fee ($0.12 per GB); R2 has none. The sweep runs as a scheduled
GitHub Actions workflow, free for a public repository.

## 9. To decide

| # | Question | Proposed |
|---|---|---|
| 1 | Where the bucket lives | Cloudflare R2: no download fee, and Nix's S3 store is commonly used with it. GCS works the same way at about 20 times the cost at 200 GB of downloads; that Nix works with GCS's S3 interface is not confirmed in Google's documentation. |
| 2 | The public hostname | a subdomain of a zone the organisation already has; R2 throttles its default hostname |
| 3 | Where the sweep runs | a weekly workflow in this repository, with a credential of its own separate from the push key; both may delete objects (see section 5) |
| 4 | The language of `sweep` | Go: one static binary, built by the toolchain `toolbox` already provides |
| 5 | Retention and grace | 30 days and 7 days |
| 6 | When Cachix is dropped | after two weeks of both, once a fresh runner substitutes a whole dev shell from the new cache |

## 10. Not verified

- A real `nix copy` to R2 of a closure of more than one path (one path: done, at every commit).
- A copy inside the bucket with the push or the sweep token, and that the lifecycle rule empties
  `trash/`.
- The closures of `turnkey`, and of `toolbox`'s dev shells and integration checks.
- How much of the 18 GB one `flake.lock` bump rebuilds, which sets how fast the bucket grows
  between sweeps.
