#!/usr/bin/env bash
# Helpers for independent server-side patch releases.
set -euo pipefail

normalize_version() {
  local raw="$1"
  raw="${raw#v}"
  if [[ ! "${raw}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "ERROR: version must be vX.Y.Z (got: $1)" >&2
    exit 1
  fi
  echo "v${raw}"
}

normalize_revision() {
  local raw="$1"
  if [[ "${raw}" =~ ^r?[0-9]+$ ]]; then
    raw="${raw#r}"
    echo "r${raw}"
    return
  fi
  echo "ERROR: revision must be rN (got: $1)" >&2
  exit 1
}

next_revision() {
  local version="$1"
  local max=1
  local tag n
  while IFS= read -r tag; do
    [[ -z "${tag}" ]] && continue
    if [[ "${tag}" =~ ^${version}-r([0-9]+)$ ]]; then
      n="${BASH_REMATCH[1]}"
      if (( n > max )); then
        max="${n}"
      fi
    fi
  done < <(git tag -l "${version}-r*")
  echo "r$((max + 1))"
}

resolve_commit() {
  local ref="$1"
  git rev-parse --verify "${ref}^{commit}"
}

assert_on_release_branch() {
  local version="$1"
  local commit="$2"
  local branch="release-${version}"

  if ! git rev-parse --verify "refs/remotes/origin/${branch}" >/dev/null 2>&1; then
    if ! git rev-parse --verify "refs/heads/${branch}" >/dev/null 2>&1; then
      echo "ERROR: release branch ${branch} not found" >&2
      exit 1
    fi
    git merge-base --is-ancestor "${commit}" "${branch}"
  else
    git merge-base --is-ancestor "${commit}" "origin/${branch}"
  fi
}

assert_product_tag_exists() {
  local version="$1"
  if ! git rev-parse --verify "refs/tags/${version}" >/dev/null 2>&1; then
    echo "ERROR: product tag ${version} does not exist" >&2
    exit 1
  fi
}

assert_revision_tag_absent() {
  local tag="$1"
  if git rev-parse --verify "refs/tags/${tag}" >/dev/null 2>&1; then
    echo "ERROR: revision tag ${tag} already exists; refusing to overwrite" >&2
    exit 1
  fi
}

image_digest() {
  local image="$1"
  docker buildx imagetools inspect "${image}" --format '{{.Manifest.Digest}}' 2>/dev/null || true
}

append_release_notes() {
  local version="$1"
  local revision="$2"
  local commit="$3"
  local source_tag="$4"
  local image_tag="$5"
  local ce_digest="$6"
  local ee_digest="$7"
  local patch_summary="$8"
  local references="${9:-}"
  local date_utc
  date_utc="$(date -u +%Y-%m-%d)"

  local body
  body="$(gh release view "${version}" --json body -q .body 2>/dev/null || true)"
  if [[ -z "${body}" ]]; then
    echo "ERROR: GitHub release ${version} not found or has empty body" >&2
    exit 1
  fi

  if grep -Fq "**Source Tag:** ${source_tag}" <<<"${body}"; then
    echo "Release notes already contain ${source_tag}; skipping append"
    return 0
  fi

  local header=""
  if ! grep -Fq "### Post-Release Server Updates" <<<"${body}"; then
    header=$'\n### Post-Release Server Updates\n'
  fi

  local refs_line=""
  if [[ -n "${references}" ]]; then
    refs_line=$'\n\n**References:** '"${references}"
  fi

  local section
  section=$(cat <<EOF
${header}
#### Server Revision ${revision} — ${date_utc}

${patch_summary}${refs_line}

**Product Version:** ${version}

**Server Revision:** ${revision}

**Source Commit:** ${commit}

**Source Tag:** ${source_tag}

**Container Image:** gravitl/netmaker:${image_tag}

**Image Digest (CE):** ${ce_digest}

**Image Digest (EE):** ${ee_digest}

The existing \`${version}\` / \`${version}-ee\` server container image tags have been updated to reference this build.

Customers should pull and redeploy the updated server image.
EOF
)

  local tmp
  tmp="$(mktemp)"
  printf '%s\n%s\n' "${body}" "${section}" >"${tmp}"
  gh release edit "${version}" --notes-file "${tmp}"
  rm -f "${tmp}"
  echo "Appended release notes for ${source_tag}"
}

append_rollback_notes() {
  local version="$1"
  local revision="$2"
  local ce_digest="$3"
  local ee_digest="$4"
  local date_utc
  date_utc="$(date -u +%Y-%m-%d)"

  local body
  body="$(gh release view "${version}" --json body -q .body)"
  local marker="**Rollback to Server Revision:** ${revision} — ${date_utc}"
  if grep -Fq "${marker}" <<<"${body}"; then
    echo "Rollback note for ${revision} on ${date_utc} already present; skipping"
    return 0
  fi

  local section
  section=$(cat <<EOF

#### Rollback — ${date_utc}

${marker}

Mutable image tags \`${version}\` / \`${version}-ee\` were restored to:

- CE digest: ${ce_digest}
- EE digest: ${ee_digest}
EOF
)

  local tmp
  tmp="$(mktemp)"
  printf '%s\n%s\n' "${body}" "${section}" >"${tmp}"
  gh release edit "${version}" --notes-file "${tmp}"
  rm -f "${tmp}"
}

usage() {
  cat <<'EOF'
Usage:
  server-patch.sh normalize-version <version>
  server-patch.sh normalize-revision <revision>
  server-patch.sh next-revision <version>
  server-patch.sh resolve-commit <ref>
  server-patch.sh assert-on-release-branch <version> <commit>
  server-patch.sh assert-product-tag <version>
  server-patch.sh assert-revision-tag-absent <tag>
  server-patch.sh image-digest <image>
  server-patch.sh append-release-notes <version> <revision> <commit> <source_tag> <image_tag> <ce_digest> <ee_digest> <patch_summary> [references]
  server-patch.sh append-rollback-notes <version> <revision> <ce_digest> <ee_digest>
EOF
}

main() {
  local cmd="${1:-}"
  shift || true
  case "${cmd}" in
    normalize-version) normalize_version "$@" ;;
    normalize-revision) normalize_revision "$@" ;;
    next-revision) next_revision "$@" ;;
    resolve-commit) resolve_commit "$@" ;;
    assert-on-release-branch) assert_on_release_branch "$@" ;;
    assert-product-tag) assert_product_tag_exists "$@" ;;
    assert-revision-tag-absent) assert_revision_tag_absent "$@" ;;
    image-digest) image_digest "$@" ;;
    append-release-notes) append_release_notes "$@" ;;
    append-rollback-notes) append_rollback_notes "$@" ;;
    *) usage; exit 1 ;;
  esac
}

main "$@"
