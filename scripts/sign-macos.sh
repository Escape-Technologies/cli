#!/usr/bin/env bash
# Only return a release binary to GoReleaser after Apple accepts its signature.
set -euo pipefail

binary=${1:?expected the path to escape-cli}
identity='Developer ID Application: Escape Technologies (RV5QWCVRL2)'
codesign --force --sign "$identity" --identifier tech.escape.cli --options runtime --timestamp "$binary"
codesign --verify --strict --verbose=2 "$binary"

# Apple accepts ZIP submissions. The ticket follows the executable's code hash
# when GoReleaser repackages it in the tarball used by Homebrew.
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
zip -qj "$work/escape-cli.zip" "$binary"
xcrun notarytool submit "$work/escape-cli.zip" \
  --key "${MACOS_NOTARY_KEY:?}" --key-id "${MACOS_NOTARY_KEY_ID:?}" --issuer "${MACOS_NOTARY_ISSUER_ID:?}" \
  --wait --timeout 30m --output-format json | tee "$work/submission.json"
jq -e '.status == "Accepted"' "$work/submission.json" >/dev/null
