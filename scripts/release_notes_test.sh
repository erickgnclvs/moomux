#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

cat > "$tmp/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
  "api repos/example/project/releases/generate-notes") cat "$NOTES_FIXTURE" ;;
  "release list") printf 'v1.0.0\n' ;;
  "release view") printf "## What's Changed\n* Earlier change\n" ;;
  *) exit 1 ;;
esac
EOF
chmod +x "$tmp/gh"
export PATH="$tmp:$PATH" GITHUB_REPOSITORY=example/project NOTES_FIXTURE="$tmp/generated"

cat > "$NOTES_FIXTURE" <<'EOF'
<!-- Release notes generated using configuration in .github/release.yml at v1.0.1 -->

## What's Changed
### New
* Manually labeled feature by @contributor in https://github.com/example/project/pull/1
### Fixed
* Manually labeled bug by @contributor in https://github.com/example/project/pull/2
### Other changes
* feat(ui)!: add a widget by @contributor in https://github.com/example/project/pull/3
* fix: repair a crash by @contributor in https://github.com/example/project/pull/4
* docs(install): update setup by @contributor in https://github.com/example/project/pull/5
* fixtures: refresh examples by @contributor in https://github.com/example/project/pull/6

## New Contributors
* @contributor made their first contribution in https://github.com/example/project/pull/1

**Full Changelog**: https://github.com/example/project/compare/v1.0.0...v1.0.1
EOF
cat > "$tmp/expected" <<'EOF'
<!-- Release notes generated using configuration in .github/release.yml at v1.0.1 -->

## What's Changed
### New
* Manually labeled feature by @contributor in https://github.com/example/project/pull/1
* feat(ui)!: add a widget by @contributor in https://github.com/example/project/pull/3
### Fixed
* Manually labeled bug by @contributor in https://github.com/example/project/pull/2
* fix: repair a crash by @contributor in https://github.com/example/project/pull/4
### Other changes
* fixtures: refresh examples by @contributor in https://github.com/example/project/pull/6

## New Contributors
* @contributor made their first contribution in https://github.com/example/project/pull/1

**Full Changelog**: https://github.com/example/project/compare/v1.0.0...v1.0.1
EOF

"$script_dir/release_notes.sh" v1.0.1 "$tmp"
diff -u "$tmp/expected" "$tmp/notes.md"

{
  echo '# v1.0.1'
  cat "$tmp/expected"
  printf "\n# v1.0.0\n## What's Changed\n* Earlier change\n"
} > "$tmp/expected-history"
diff -u "$tmp/expected-history" "$tmp/WhatsNew.md"

cat > "$NOTES_FIXTURE" <<'EOF'
## What's Changed
### Other changes
* docs: update setup by @contributor in https://github.com/example/project/pull/5

**Full Changelog**: https://github.com/example/project/compare/v1.0.0...v1.0.1
EOF
tail -n 1 "$NOTES_FIXTURE" > "$tmp/expected"
"$script_dir/release_notes.sh" v1.0.1 "$tmp"
diff -u "$tmp/expected" "$tmp/notes.md"

cat > "$NOTES_FIXTURE" <<'EOF'
## What's Changed
* A change outside a category by @contributor in https://github.com/example/project/pull/7
EOF
"$script_dir/release_notes.sh" v1.0.1 "$tmp"
diff -u "$NOTES_FIXTURE" "$tmp/notes.md"
