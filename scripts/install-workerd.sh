#!/usr/bin/env bash
# Installs workerd, the release the server's image has (WORKERD_VERSION in the Dockerfile), into a
# folder: scripts/install-workerd.sh <dir>. It is npm's @cloudflare/workerd-<system>, checked
# against the SHA-512 the Dockerfile has for it. Linux only, as the Dockerfile's sums are; on a
# Mac, `npm install @cloudflare/workerd-darwin-arm64@<version>` and ACENTRIC_WORKERD_BIN.
set -euo pipefail

dir=${1:?usage: scripts/install-workerd.sh <dir>}
root=$(cd "$(dirname "$0")/.." && pwd)
arg() { sed -n "s/^ARG $1=//p" "$root/Dockerfile" | head -n 1; }

version=$(arg WORKERD_VERSION)
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64) pkg=workerd-linux-64; want=$(arg WORKERD_SHA512_AMD64) ;;
  Linux/aarch64 | Linux/arm64) pkg=workerd-linux-arm64; want=$(arg WORKERD_SHA512_ARM64) ;;
  *) echo "install-workerd.sh: no sum for $(uname -s)/$(uname -m) in the Dockerfile" >&2; exit 1 ;;
esac
[ -n "$version" ] && [ -n "$want" ] || { echo "install-workerd.sh: the Dockerfile has no WORKERD_VERSION or sum" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
(cd "$work" && npm pack --silent "@cloudflare/${pkg}@${version}" >/dev/null)
tgz="$work/cloudflare-${pkg}-${version}.tgz"
got=$(node -e "process.stdout.write(require('crypto').createHash('sha512').update(require('fs').readFileSync(process.argv[1])).digest('base64'))" "$tgz")
if [ "$got" != "$want" ]; then
  echo "install-workerd.sh: workerd ${version} is not what the Dockerfile says it is" >&2
  exit 1
fi
tar -xzf "$tgz" -C "$work"
mkdir -p "$dir"
install -m 0755 "$work/package/bin/workerd" "$dir/workerd"
"$dir/workerd" --version
