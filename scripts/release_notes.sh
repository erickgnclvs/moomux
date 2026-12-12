#!/usr/bin/env bash
# Writes the release notes for <tag> into <dir>:
#   notes.md     GitHub's generated notes for the tag, with PR title prefixes
#                filling in categories for unlabeled PRs.
#   WhatsNew.md  those plus the last nine releases', each under "# vX.Y.Z",
#                newest first: what the build bakes in (internal/whatsnew).
#                Every merge is its own release, so an upgrade that skips a
#                few would otherwise show only the last PR.
# Needs GH_TOKEN and GITHUB_REPOSITORY, which every Actions job has.
set -euo pipefail
tag=$1 dir=$2

# GitHub selects the merged PRs and applies label-based exclusions and
# categories. Group the remaining conventional titles without editing the PRs.
gh api "repos/${GITHUB_REPOSITORY}/releases/generate-notes" \
  -f tag_name="$tag" -q .body |
  awk -v heading="## What's Changed" '
    function section(title) {
      if (title in entries) {
        print "### " title
        printf "%s", entries[title]
      }
    }
    function finish_changes() {
      if (!category || included) {
        print heading
        section("New")
        section("Fixed")
        section("Other changes")
        printf "%s", spacing
      }
      in_changes = 0
    }

    $0 == heading { in_changes = 1; next }
    in_changes && /^### (New|Fixed|Other changes)$/ {
      category = substr($0, 5)
      spacing = ""
      next
    }
    in_changes && category && /^[*-] / {
      spacing = ""
      if (/^[*-] docs(\([^)]*\))?!?:/) next

      group = category
      if (category == "Other changes") {
        if (/^[*-] feat(\([^)]*\))?!?:/) group = "New"
        if (/^[*-] fix(\([^)]*\))?!?:/) group = "Fixed"
      }
      entries[group] = entries[group] $0 "\n"
      included = 1
      next
    }
    in_changes && /^[[:space:]]*$/ { spacing = spacing $0 "\n"; next }
    in_changes { finish_changes() }
    { print }
    END { if (in_changes) finish_changes() }
  ' > "$dir/notes.md"
{
  echo "# $tag"
  cat "$dir/notes.md"
  # Not this tag: once its release exists (a re-run of Release) it would be
  # listed twice.
  for t in $(gh release list --limit 10 --json tagName \
               -q ".[] | select(.tagName != \"$tag\") | .tagName" | head -n 9); do
    printf '\n# %s\n' "$t"
    gh release view "$t" --json body -q .body
  done
} > "$dir/WhatsNew.md"
