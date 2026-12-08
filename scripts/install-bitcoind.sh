#!/usr/bin/env bash
# Installs an official Bitcoin Core release into <dest-dir>/bitcoin-<version>/ and verifies it:
#   1. the tarball's SHA256 must equal the pinned BITCOIN_TARBALL_SHA256;
#   2. the tarball must be listed with that hash in the release's SHA256SUMS;
#   3. when VERIFY_GPG=1 (default), SHA256SUMS.asc must carry at least MIN_GOOD_SIGS good
#      signatures from the builder keys in bitcoin-core/guix.sigs at the pinned commit
#      GUIX_SIGS_COMMIT (a key added or swapped later on that repo does not count).
# The pinned tarball hash is the trust anchor; the signature check guards the pin itself, so
# when bumping the version, take the new hash only from a SHA256SUMS that passed step 3.
# Prints the bin directory as its last line, so callers can add it to PATH.
#
# Usage: scripts/install-bitcoind.sh [dest-dir]   (default: ./.bin)
set -euo pipefail

# The pinned release. Change both values together; take the hash from a SHA256SUMS whose
# builder signatures were verified.
DEFAULT_VERSION="32.1"
DEFAULT_SHA256="61545c17c3120fb7412f896d248b11993af04ec8817aad3649c55b2afb044963"
# bitcoin-core/guix.sigs commit the builder keys are read from.
GUIX_SIGS_COMMIT="${GUIX_SIGS_COMMIT:-15aa366609653998c5254acc697cf04c373ed8c5}"

VERSION="${BITCOIN_VERSION:-$DEFAULT_VERSION}"
ARCH="${BITCOIN_ARCH:-x86_64-linux-gnu}"
MIN_GOOD_SIGS="${MIN_GOOD_SIGS:-3}"
VERIFY_GPG="${VERIFY_GPG:-1}"

if [[ -n "${BITCOIN_TARBALL_SHA256:-}" ]]; then
  WANT_SHA256="$BITCOIN_TARBALL_SHA256"
elif [[ "$VERSION" == "$DEFAULT_VERSION" && "$ARCH" == "x86_64-linux-gnu" ]]; then
  WANT_SHA256="$DEFAULT_SHA256"
else
  echo "BITCOIN_TARBALL_SHA256 is required for version $VERSION / $ARCH" >&2
  exit 2
fi

DEST="$(mkdir -p "${1:-.bin}" && cd "${1:-.bin}" && pwd)"
INSTALL_DIR="$DEST/bitcoin-$VERSION"
TARBALL="bitcoin-$VERSION-$ARCH.tar.gz"
BASE_URL="https://bitcoincore.org/bin/bitcoin-core-$VERSION"

if [[ -x "$INSTALL_DIR/bin/bitcoind" ]]; then
  echo "bitcoind $VERSION already installed in $INSTALL_DIR" >&2
  echo "$INSTALL_DIR/bin"
  exit 0
fi

DL_DIR="$(mktemp -d)"
trap 'rm -rf "$DL_DIR"' EXIT
cd "$DL_DIR"

fetch() { curl --proto '=https' --tlsv1.2 -fsSL --retry 3 "$@"; }

echo "downloading $TARBALL, SHA256SUMS and SHA256SUMS.asc" >&2
fetch -O "$BASE_URL/$TARBALL"
fetch -O "$BASE_URL/SHA256SUMS"
fetch -O "$BASE_URL/SHA256SUMS.asc"

echo "checking $TARBALL against the pinned SHA256" >&2
echo "$WANT_SHA256  $TARBALL" | sha256sum -c - >&2

echo "checking $TARBALL against SHA256SUMS" >&2
grep -q "^$WANT_SHA256  $TARBALL\$" SHA256SUMS || {
  echo "SHA256SUMS does not list $TARBALL with the pinned hash" >&2
  exit 1
}

if [[ "$VERIFY_GPG" == "1" ]]; then
  command -v gpg >/dev/null || { echo "gpg not found; install it or set VERIFY_GPG=0" >&2; exit 1; }
  export GNUPGHOME="$DL_DIR/gnupg"
  mkdir -p "$GNUPGHOME" && chmod 700 "$GNUPGHOME"
  echo "importing builder keys from bitcoin-core/guix.sigs@$GUIX_SIGS_COMMIT" >&2
  AUTH=()
  [[ -n "${GITHUB_TOKEN:-}" ]] && AUTH=(-H "Authorization: Bearer $GITHUB_TOKEN")
  KEYS_JSON="$(fetch "${AUTH[@]}" \
    "https://api.github.com/repos/bitcoin-core/guix.sigs/contents/builder-keys?ref=$GUIX_SIGS_COMMIT")"
  # A builder key that fails to import only lowers the good-signature count, which is checked below.
  grep -o '"download_url": *"[^"]*"' <<<"$KEYS_JSON" | sed 's/.*"\(https[^"]*\)"/\1/' |
    while read -r url; do
      fetch "$url" | gpg --batch --quiet --import 2>/dev/null || echo "WARNING: could not import ${url##*/}" >&2
    done
  GOOD="$(gpg --batch --status-fd 1 --verify SHA256SUMS.asc SHA256SUMS 2>/dev/null | grep -c '^\[GNUPG:\] GOODSIG' || true)"
  echo "good builder signatures over SHA256SUMS: $GOOD (required: $MIN_GOOD_SIGS)" >&2
  if (( GOOD < MIN_GOOD_SIGS )); then
    echo "not enough good signatures; refusing to install" >&2
    exit 1
  fi
else
  echo "WARNING: builder signature check skipped (VERIFY_GPG=0)" >&2
fi

tar -xzf "$TARBALL" -C "$DEST"
echo "installed: $("$INSTALL_DIR/bin/bitcoind" -version | head -1)" >&2
echo "$INSTALL_DIR/bin"
