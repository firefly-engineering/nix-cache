# Glossary

**Cache**: the bucket, laid out as a Nix binary cache.

**Push**: one CI job declaring roots, and copying into the cache the closures it does not hold yet.
_Avoid_: upload, publish.

**Root**: a store path a push declares live.

**Roots file**: the list of roots of one push, kept in the cache.

**Incomplete roots file**: a roots file that lists no root, or a root with no narinfo in the cache:
what a failed or cancelled push leaves.

**Missing reference**: a path with no narinfo in the cache that a path reached from the kept roots
references: damage. An absent root is one only if such a path references it.

**Sweep**: one run of the garbage collection: it removes what no kept root reaches.
_Avoid_: GC run, cleanup.

**Kept root**: a root a sweep starts from: one of the newest roots file of its ref and job, of the
newest complete roots file of its ref and job (one with at least one root, each with a narinfo in
the cache), or of a roots file younger than the retention.

**Retention**: how long a roots file keeps its roots once it is no longer the newest, or the newest
complete one, of its ref and job.

**Grace period**: the age under which a sweep removes no object, whatever reaches it.

**Trash**: where a sweep puts what it removes, under `trash/` in the cache. The bucket deletes an
object there 7 days later; until then it can be copied back.

**Lock**: an object in the cache that makes pushes and a sweep exclude each other.

**Holder**: the push or the sweep that took a lock. The lock names it.

**Stale lock**: a lock older than the longest a job may run, whose holder is taken for dead.
