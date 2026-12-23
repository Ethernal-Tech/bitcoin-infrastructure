#!/usr/bin/env bash
# Installs the official build of ord, the reference indexer of the Runes protocol, into
# <dest-dir>/ord-<version>/. The integration tests compare our rune balances with it (ORD_BINARY).
# The tarball's SHA256 must equal the pinned one; ord publishes no signatures.
# The build needs glibc 2.38 or newer (Ubuntu 24.04).
# Prints the path of the binary as its last line.
#
# Usage: scripts/install-ord.sh [dest-dir]   (default: ./.bin)
set -euo pipefail

# The pinned release. Change both values together.
VERSION="0.29.2"
SHA256="7ca7439add8a521688258b189c5f1ecd0fe32bb83e3eb5557beb81270a21f1ec"

DEST="$(mkdir -p "${1:-.bin}" && cd "${1:-.bin}" && pwd)"
BINARY="$DEST/ord-$VERSION/ord"
TARBALL="ord-$VERSION-x86_64-unknown-linux-gnu.tar.gz"

if [[ -x "$BINARY" ]]; then
  echo "ord $VERSION already installed" >&2
  echo "$BINARY"
  exit 0
fi

DL_DIR="$(mktemp -d)"
trap 'rm -rf "$DL_DIR"' EXIT

echo "downloading $TARBALL" >&2
curl --proto '=https' --tlsv1.2 -fsSL --retry 3 -o "$DL_DIR/$TARBALL" \
  "https://github.com/ordinals/ord/releases/download/$VERSION/$TARBALL"

echo "checking $TARBALL against the pinned SHA256" >&2
(cd "$DL_DIR" && echo "$SHA256  $TARBALL" | sha256sum -c -) >&2

tar -xzf "$DL_DIR/$TARBALL" -C "$DEST"
"$BINARY" --version >&2 # fails when the system is too old for the build
echo "$BINARY"
