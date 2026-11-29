#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 ]]; then
  echo "Usage: $0 PACKAGE PUBLIC_KEY OUTPUT_DIRECTORY" >&2
  exit 2
fi

package=$1
public_key=$2
output=$3
filename=${package##*/}
if [[ ! $filename =~ ^polysync-([0-9]+\.[0-9]+\.[0-9]+-[0-9]+)-x86_64\.pkg\.tar\.zst$ ]]; then
  echo "Unexpected Arch package name: $filename" >&2
  exit 1
fi
if [[ $(pacman -Qp -- "$package") != "polysync ${BASH_REMATCH[1]}" || -e $output ]]; then
  echo "Package metadata must match its filename and the output must be new" >&2
  exit 1
fi

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
gpg --batch --homedir "$work" --with-colons --show-keys "$public_key" > "$work/key-info"
fingerprint=$(awk -F: '$1 == "pub" { primaries++; found = 1 } found && $1 == "fpr" { print $10; found = 0 } END { if (primaries != 1) exit 1 }' "$work/key-info")
gpg --batch --homedir "$work" --import "$public_key"
gpg --batch --homedir "$work" --export "$fingerprint" > "$work/trusted.gpg"

install -m 644 -- "$package" "$work/$filename"
(
  cd "$work"
  gpg --batch --local-user "$fingerprint" --detach-sign -- "$filename"
  repo-add --sign --key "$fingerprint" --include-sigs polysync.db.tar.gz "$filename"
  gpgv --keyring "$work/trusted.gpg" "$filename.sig" "$filename"
  gpgv --keyring "$work/trusted.gpg" polysync.db.tar.gz.sig polysync.db.tar.gz
  gpgv --keyring "$work/trusted.gpg" polysync.files.tar.gz.sig polysync.files.tar.gz
)

mkdir -p -- "$output"
install -m 644 -- "$work/$filename" "$work/$filename.sig" "$output/"
# Pages artifacts require ordinary files. Publish the names requested by pacman.
install -m 644 -- "$work/polysync.db.tar.gz" "$output/polysync.db"
install -m 644 -- "$work/polysync.db.tar.gz.sig" "$output/polysync.db.sig"
install -m 644 -- "$work/polysync.files.tar.gz" "$output/polysync.files"
install -m 644 -- "$work/polysync.files.tar.gz.sig" "$output/polysync.files.sig"
