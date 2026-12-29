#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

render() {
  python3 scripts/homebrew_formula.py "$1" "$tmp/checksums.txt" > "$tmp/moomux.rb"
}

# Each URL must get its own checksum, independent of manifest order.
archives=(linux_arm64 darwin_amd64 darwin_arm64 linux_amd64)
printf '%064d  moomux_1.2.3_arm64.deb\n' 9 > "$tmp/checksums.txt"
for i in "${!archives[@]}"; do
  printf '%064d  moomux_%s.tar.gz\n' "$i" "${archives[$i]}" >> "$tmp/checksums.txt"
done
render v1.2.3
ruby -c "$tmp/moomux.rb"
grep -Fq 'version "1.2.3"' "$tmp/moomux.rb"
for i in "${!archives[@]}"; do
  url="https://github.com/erickgnclvs/moomux/releases/download/v1.2.3/moomux_${archives[$i]}.tar.gz"
  entry=$(grep -F -A1 "url \"$url\"" "$tmp/moomux.rb")
  grep -Fq "sha256 \"$(printf '%064d' "$i")\"" <<< "$entry"
done

if render v1.2; then echo "accepted an invalid tag" >&2; exit 1; fi
printf '%064d  moomux_linux_arm64.tar.gz\n' 8 >> "$tmp/checksums.txt"
if render v1.2.3; then echo "accepted a duplicate digest" >&2; exit 1; fi
sed -i.bak '/linux_arm64/d' "$tmp/checksums.txt"
if render v1.2.3; then echo "accepted a missing archive" >&2; exit 1; fi
printf 'bad  moomux_linux_arm64.tar.gz\n' >> "$tmp/checksums.txt"
if render v1.2.3; then echo "accepted a malformed digest" >&2; exit 1; fi
