#!/usr/bin/env bash
# Runs `nix-cache sweep` for .github/workflows/sweep.yml, writes its report to the job summary,
# and fails the job if any missing reference was found. An incomplete roots file does not fail it.
set -euo pipefail

: "${NIX_CACHE_BIN:?NIX_CACHE_BIN is empty}"
: "${SWEEP_CACHE:?SWEEP_CACHE is empty}"

# One the job got for something else would not go with the sweep's key.
unset AWS_SESSION_TOKEN

retention="${SWEEP_RETENTION:-30d}"
grace="${SWEEP_GRACE:-7d}"

# Dry run unless the repository variable SWEEP_DELETES is literally "true" and manual dispatch
# did not ask for a dry run.
dry_run=true
if [ "${SWEEP_DELETES:-}" = "true" ] && { [ -z "${SWEEP_DRY_RUN:-}" ] || [ "${SWEEP_DRY_RUN:-}" = "false" ]; }; then
    dry_run=false
fi

args=(
    --retention "$retention"
    --grace "$grace"
)
if [ "$dry_run" = true ]; then
    args+=(--dry-run)
fi
args+=("$SWEEP_CACHE")

printf 'running:' >&2
printf ' %q' "$NIX_CACHE_BIN" sweep "${args[@]}" >&2
printf '\n' >&2

tmp_base="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
tmp_dir=$(mktemp -d "${tmp_base%/}/nix-cache-sweep.XXXXXX")
out_file="$tmp_dir/out"
err_file="$tmp_dir/err"
child=""

cleanup() {
    rm -rf "$tmp_dir"
}
forward_signal() {
    if [ -n "$child" ]; then
        kill -TERM "$child" 2>/dev/null || true
    fi
}
trap cleanup EXIT
trap forward_signal INT TERM HUP

"$NIX_CACHE_BIN" sweep "${args[@]}" >"$out_file" 2>"$err_file" &
child=$!
set +e
wait "$child"
status=$?
while kill -0 "$child" 2>/dev/null; do
    wait "$child"
    status=$?
done
set -e
child=""

cat "$out_file"
cat "$err_file" >&2

readonly max_summary_lines=200
tab=$'\t'
cache_objects=""
cache_nars=""
cache_narinfos=""
cache_roots_files=""
cache_locks=""
cache_trash=""
cache_other=""
roots_kept=""
paths_marked=""
objects_removed=""
incomplete_files=""
missing_refs=""
removed_count=0
incomplete_count=0
missing_count=0
removed_sample=()
incomplete_sample=()
missing_sample=()

while IFS= read -r line; do
    case "$line" in
        "remove${tab}"*)
            removed_count=$((removed_count + 1))
            if [ "$removed_count" -le "$max_summary_lines" ]; then
                removed_sample+=("$line")
            fi
            ;;
        "incomplete${tab}"*)
            incomplete_count=$((incomplete_count + 1))
            if [ "$incomplete_count" -le "$max_summary_lines" ]; then
                incomplete_sample+=("$line")
            fi
            ;;
        "missing${tab}"*)
            missing_count=$((missing_count + 1))
            if [ "$missing_count" -le "$max_summary_lines" ]; then
                missing_sample+=("$line")
            fi
            ;;
        "cache objects: "*)
            cache_objects="${line#cache objects: }"
            ;;
        "  NARs: "*)
            cache_nars="${line#  NARs: }"
            ;;
        "  narinfos: "*)
            cache_narinfos="${line#  narinfos: }"
            ;;
        "  roots files: "*)
            cache_roots_files="${line#  roots files: }"
            ;;
        "  locks: "*)
            cache_locks="${line#  locks: }"
            ;;
        "  trash: "*)
            cache_trash="${line#  trash: }"
            ;;
        "  other: "*)
            cache_other="${line#  other: }"
            ;;
        "roots kept: "*)
            roots_kept="${line#roots kept: }"
            ;;
        "paths marked: "*)
            paths_marked="${line#paths marked: }"
            ;;
        "objects removed to "*)
            objects_removed="${line#*: }"
            ;;
        "incomplete roots files: "*)
            incomplete_files="${line#incomplete roots files: }"
            ;;
        "missing references: "*)
            missing_refs="${line#missing references: }"
            ;;
    esac
done <"$out_file"

warnings=()
while IFS= read -r line; do
    case "$line" in
        "nix-cache: warning: "*)
            warnings+=("$line")
            ;;
    esac
done <"$err_file"

write_sample() {
    local total=$1
    shift
    echo '````text'
    printf '%s\n' "$@"
    echo '````'
    if [ "$total" -gt "$max_summary_lines" ]; then
        echo
        echo "_... and $((total - max_summary_lines)) more in the job log._"
    fi
}

write_summary() {
    local heading removed_label details_title
    if [ "$dry_run" = true ]; then
        heading="## Sweep (dry run)"
        removed_label='Would remove to `trash/`'
        details_title="Objects that would be removed to <code>trash/</code>"
    else
        heading="## Sweep"
        removed_label='Removed to `trash/`'
        details_title="Objects removed to <code>trash/</code>"
    fi

    echo "$heading"
    if [ "$dry_run" = true ]; then
        echo
        echo "Dry run: nothing was removed."
    fi
    echo
    echo "- **Retention:** \`$retention\`"
    echo "- **Grace:** \`$grace\`"

    if [ "$status" -ne 0 ]; then
        echo
        echo "> [!CAUTION]"
        echo "> Sweep failed (exit status $status)."
        if [ -s "$err_file" ]; then
            echo
            echo '````text'
            cat "$err_file"
            echo '````'
        fi
    elif [ "${#warnings[@]}" -gt 0 ]; then
        echo
        echo "> [!WARNING]"
        for w in "${warnings[@]}"; do
            echo "> $w"
        done
    fi

    if [ -n "$cache_objects" ] || [ -n "$roots_kept" ] || [ -n "$paths_marked" ] || [ -n "$objects_removed" ] || [ -n "$incomplete_files" ] || [ -n "$missing_refs" ]; then
        echo
        echo "| Metric | Value |"
        echo "|---|---|"
        if [ -n "$cache_objects" ]; then
            echo "| Cache objects | $cache_objects |"
            echo "| — NARs | $cache_nars |"
            echo "| — narinfos | $cache_narinfos |"
            echo "| — roots files | $cache_roots_files |"
            echo "| — locks | $cache_locks |"
            echo "| — trash | $cache_trash |"
            echo "| — other | $cache_other |"
        fi
        echo "| Roots kept | $roots_kept |"
        echo "| Paths marked | $paths_marked |"
        echo "| $removed_label | $objects_removed |"
        echo "| Incomplete roots files | $incomplete_files |"
        echo "| Missing references | $missing_refs |"
    fi

    if [ "$missing_count" -gt 0 ]; then
        echo
        echo "### Missing references"
        echo
        write_sample "$missing_count" "${missing_sample[@]}"
    fi

    if [ "$incomplete_count" -gt 0 ]; then
        echo
        echo "### Incomplete roots files"
        echo
        write_sample "$incomplete_count" "${incomplete_sample[@]}"
    fi

    if [ "$removed_count" -gt 0 ]; then
        echo
        echo "<details>"
        echo "<summary>$details_title ($removed_count)</summary>"
        echo
        write_sample "$removed_count" "${removed_sample[@]}"
        echo
        echo "</details>"
    fi
}

if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    write_summary >>"$GITHUB_STEP_SUMMARY"
fi

if [ "$status" -ne 0 ]; then
    exit "$status"
fi

if [ -z "$missing_refs" ]; then
    echo "sweep.sh: sweep output lacked a \"missing references:\" summary line" >&2
    exit 1
fi

if [ "$missing_refs" != "0" ]; then
    echo "sweep.sh: failing job: $missing_refs missing reference(s) found" >&2
    exit 1
fi
