#!/bin/sh
# Install Netdata's data collection plugins (go.d, python.d, charts.d, apps,
# ebpf, systemd-journal, network-viewer, ...) for Vitals, without the Netdata
# agent itself.
#
#   sudo ./packaging/netdata-plugins.sh                   # latest Netdata release
#   sudo ./packaging/netdata-plugins.sh v2.13.0           # a given release
#   sudo ./packaging/netdata-plugins.sh ./netdata-x86_64-v2.13.0.gz.run   # a file you downloaded
#   sudo ./packaging/netdata-plugins.sh --uninstall
#
# It downloads Netdata's official static build from GitHub, checks it against
# the release's sha256sums.txt, unpacks it WITHOUT running its installer and
# keeps only the plugins and their stock configuration, in /opt/vitals/netdata.
# Vitals finds the plugins there on its own (within a minute, no restart).
#
# Configure the collectors as you would for Netdata, in
# /opt/vitals/netdata/etc/netdata (go.d/*.conf, python.d/*.conf, ...).
# That directory is kept when you run this script again to upgrade.
#
# Netdata is licensed under the GPL-3.0; nothing of it is bundled with Vitals.
set -eu

DEST=${VITALS_NETDATA_DIR:-/opt/vitals/netdata}
REPO=https://github.com/netdata/netdata/releases

die() { echo "netdata-plugins: $*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0 $*)"

if [ "${1:-}" = "--uninstall" ]; then
  rm -rf "$DEST"
  echo "Removed $DEST. Vitals stops the plugins at its next scan (within a minute)."
  exit 0
fi

for t in tar gzip sha256sum; do
  command -v "$t" >/dev/null 2>&1 || die "$t is needed"
done

case "$(uname -m)" in
  x86_64 | amd64) arch=x86_64 ;;
  aarch64 | arm64) arch=aarch64 ;;
  armv7*) arch=armv7l ;;
  armv6*) arch=armv6l ;;
  *) die "no Netdata static build for $(uname -m); install Netdata's packages instead, Vitals finds their plugins too" ;;
esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

fetch() { # url file
  if command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --progress-bar -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q --show-progress -O "$2" "$1"
  else
    die "curl or wget is needed"
  fi
}

src=${1:-latest}
if [ -f "$src" ]; then
  run=$src
  version=$(basename "$src" | sed -n 's/^netdata-[a-z0-9_]*-\(v[0-9][0-9.]*\)\.gz\.run$/\1/p')
  [ -n "$version" ] || version=unknown
  echo "Using $run (no checksum check for a local file)"
else
  case "$src" in
    latest) base=$REPO/latest/download ;;
    v[0-9]*) base=$REPO/download/$src ;;
    [0-9]*) src=v$src; base=$REPO/download/$src ;;
    *) die "unknown argument: $src" ;;
  esac
  file=netdata-$arch-$src.gz.run
  run=$work/$file
  echo "Downloading $file..."
  fetch "$base/$file" "$run"
  fetch "$base/sha256sums.txt" "$work/sha256sums.txt" 2>/dev/null
  want=$(grep " \*\./$file\$" "$work/sha256sums.txt" | cut -d' ' -f1)
  [ -n "$want" ] || die "$file is not listed in the release's sha256sums.txt"
  got=$(sha256sum "$run" | cut -d' ' -f1)
  [ "$want" = "$got" ] || die "checksum mismatch for $file (expected $want, got $got)"
  echo "Checksum OK"
  version=$src
fi

# The .gz.run file is a shell script followed by a gzip'd tar archive. Read
# how many lines the script has instead of running it.
skip=$(head -c 65536 "$run" | sed -n 's/^skip="\([0-9][0-9]*\)"$/\1/p' | head -n 1)
[ -n "$skip" ] || die "$run does not look like a Netdata static build"
offset=$(head -n "$skip" "$run" | wc -c | tr -d ' ')

stage=$work/root
mkdir -p "$stage"
echo "Unpacking the plugins..."
tail -c +"$((offset + 1))" "$run" | gzip -dc | tar -xf - -C "$stage" --no-same-owner \
  --exclude='./usr/share/netdata/web' --exclude='./etc/netdata/orig' \
  ./usr/libexec/netdata/plugins.d ./usr/libexec/netdata/python.d ./usr/libexec/netdata/charts.d \
  ./usr/lib/netdata/conf.d ./usr/share/netdata ./etc/netdata
[ -x "$stage/usr/libexec/netdata/plugins.d/go.d.plugin" ] || die "the archive has no plugins"
# etc/netdata/orig points at the stock configuration, as in a Netdata install.
ln -s "$DEST/usr/lib/netdata/conf.d" "$stage/etc/netdata/orig"

# Vitals runs as root, so the plugins need no setuid bits; drop them all.
find "$stage" -type f -perm /6000 -exec chmod ug-s {} +
chown -R root:root "$stage"
chmod 0755 "$stage/usr/libexec/netdata/plugins.d"
echo "$version" >"$stage/VERSION"

# Swap the new copy in, keeping the user's collector configuration.
mkdir -p "$(dirname "$DEST")"
rm -rf "$DEST.old"
if [ -d "$DEST" ]; then
  mv "$DEST" "$DEST.old"
fi
mv "$stage" "$DEST"
if [ -d "$DEST.old/etc/netdata" ]; then
  rm -rf "$DEST/etc/netdata"
  mv "$DEST.old/etc/netdata" "$DEST/etc/netdata"
fi
rm -rf "$DEST.old"

echo
echo "Installed Netdata $version plugins in $DEST."
echo "Configure collectors in $DEST/etc/netdata (stock examples: $DEST/usr/lib/netdata/conf.d)."
echo "Vitals starts them within a minute; see Settings > Plugins in the dashboard."
if command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet netdata 2>/dev/null; then
  echo
  echo "Note: a Netdata agent is running on this machine. Vitals uses its plugins too,"
  echo "so stop it (systemctl disable --now netdata) to avoid collecting everything twice."
fi
