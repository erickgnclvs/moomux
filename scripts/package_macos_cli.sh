#!/usr/bin/env bash
set -euo pipefail

binary=$1
bundle=$2
snapshot=$3

mkdir -p "$bundle/Contents/MacOS" "$bundle/Contents/Resources"
cp packaging/macos-cli/Info.plist "$bundle/Contents/"
cp packaging/macos-cli/icon.icns "$bundle/Contents/Resources/"
cp "$binary" "$bundle/Contents/MacOS/moomux"

if [[ "$snapshot" != true ]]; then
  rcodesign sign --p12-file "$SIGN_P12" --p12-password-file "$SIGN_PASS" "$bundle"
fi
