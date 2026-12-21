#!/bin/sh
# Install Netdata's data collection plugins (go.d, python.d, charts.d, apps,
# ebpf, systemd-journal, network-viewer, ...) for Vitals, without the Netdata
# agent itself.
#
#   sudo ./packaging/netdata-plugins.sh                   # every plugin, latest Netdata release
#   sudo ./packaging/netdata-plugins.sh --only go.d       # just the plugins you name
#   sudo ./packaging/netdata-plugins.sh --only go.d,python.d v2.13.0   # ... from a given release
#   sudo ./packaging/netdata-plugins.sh ./netdata-x86_64-v2.13.0.gz.run   # a file you downloaded
#   ./packaging/netdata-plugins.sh --list                 # what each plugin collects, and its size
#   sudo ./packaging/netdata-plugins.sh --uninstall
#
# It downloads Netdata's official static build from GitHub, checks it against
# the release's sha256sums.txt, unpacks it WITHOUT running its installer and
# keeps only the plugins you chose and their stock configuration, in
# /opt/vitals/netdata. Vitals finds the plugins there on its own (within a
# minute, no restart).
#
# The choice is remembered: running the script again (to upgrade) keeps the
# same plugins unless you give --only again ("--only all" for every plugin).
# VITALS_PLUGINS=go.d,apps works like --only.
#
# Configure the collectors as you would for Netdata, in
# /opt/vitals/netdata/etc/netdata (go.d/*.conf, python.d/*.conf, ...).
# That directory is kept when you run this script again.
#
# Netdata is licensed under the GPL-3.0; nothing of it is bundled with Vitals.
set -eu

DEST=${VITALS_NETDATA_DIR:-/opt/vitals/netdata}
REPO=https://github.com/netdata/netdata/releases
PD=usr/libexec/netdata/plugins.d
CONF=usr/lib/netdata/conf.d

die() { echo "netdata-plugins: $*" >&2; exit 1; }

# The plugins, one per line:
#   name | files in plugins.d | other paths it alone uses | what it collects (unpacked size)
# Helpers several plugins share (ndsudo) are listed with each of them.
CATALOG='go.d|go.d.plugin ndsudo local-listeners|usr/lib/netdata/conf.d/go.d usr/lib/netdata/conf.d/go.d.conf|100+ collectors: databases, web servers, queues, SNMP, Kubernetes, DNS, certificates... (210 MB)
python.d|python.d.plugin|usr/libexec/netdata/python.d usr/lib/netdata/conf.d/python.d usr/lib/netdata/conf.d/python.d.conf|the Python collectors not yet in go.d (AM2320, pandas, Traefik, Go expvar); needs python3 (1 MB)
charts.d|charts.d.plugin charts.d.dryrun-helper.sh|usr/libexec/netdata/charts.d usr/lib/netdata/conf.d/charts.d usr/lib/netdata/conf.d/charts.d.conf|shell collectors (Libreswan, OpenSIPS, and your own); needs bash (1 MB)
apps|apps.plugin||processes grouped by application, user and group; Vitals has its own, so it runs only with collectors.apps off (8 MB)
ebpf|ebpf.plugin ebpf.d|usr/lib/netdata/conf.d/ebpf.d usr/lib/netdata/conf.d/ebpf.d.conf|eBPF kernel monitoring: syscalls, file, socket, cache and process activity (87 MB)
ebpf-go|ebpf-go.plugin||the newer Go eBPF collector, with DNS flow records (7 MB)
systemd-journal|systemd-journal.plugin||the systemd-journal log explorer function, including remote journals (10 MB)
network-viewer|network-viewer.plugin||the network-connections function: every socket with its process (17 MB)
debugfs|debugfs.plugin||kernel debugfs: memory fragmentation, zswap, extfrag, power supply (5 MB)
nfacct|nfacct.plugin||netfilter accounting and connection tracking (3 MB)
perf|perf.plugin||CPU hardware and software performance counters (3 MB)
slabinfo|slabinfo.plugin||kernel slab allocator; off unless enabled (3 MB)
ipmi|ipmi.plugin ndsudo|usr/lib/netdata/conf.d/ipmi usr/lib/netdata/conf.d/ipmi.conf|IPMI hardware sensors and the system event log (17 MB)
ioping|ioping.plugin ioping|usr/lib/netdata/conf.d/ioping.conf|disk latency probes; needs bash (1 MB)
scripts.d|scripts.d.plugin ndsudo|usr/lib/netdata/conf.d/scripts.d usr/lib/netdata/conf.d/scripts.d.conf|Nagios-style check scripts as charts and alerts (16 MB)
otel|otel-plugin|usr/lib/netdata/conf.d/otel.d usr/lib/netdata/conf.d/otel.yaml|OpenTelemetry metrics and logs receiver (124 MB)
netflow|netflow-plugin|usr/lib/netdata/conf.d/netflow.yaml usr/share/netdata/topology-ip-intel|NetFlow, IPFIX and sFlow, with IP country and ASN databases (215 MB)
dem|dem.plugin ndsudo|usr/libexec/netdata/netdata-dem-runtime.sh usr/lib/netdata/conf.d/dem usr/lib/netdata/conf.d/dem.conf usr/share/netdata/topology-ip-intel|digital experience monitoring: real-user metrics, browser journeys, Lighthouse (30 MB, plus 132 MB of IP data)'

names() { printf '%s\n' "$CATALOG" | cut -d'|' -f1; }
field() { printf '%s\n' "$CATALOG" | awk -F'|' -v n="$1" -v f="$2" '$1 == n { print $f }'; }

usage() {
  sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-0}"
}

list() {
  echo "Plugins (--only takes a comma-separated list, or \"all\"):"
  echo
  for n in $(names); do
    printf '  %-16s %s\n' "$n" "$(field "$n" 4)"
  done
  echo
  echo "Each install also keeps Netdata's stock alerts and shared configuration (about 2 MB)."
}

only=${VITALS_PLUGINS:-}
src=
uninstall=
while [ $# -gt 0 ]; do
  case "$1" in
    --only) [ $# -ge 2 ] || die "--only needs a list of plugins (see --list)"; only=$2; shift 2 ;;
    --only=*) only=${1#--only=}; shift ;;
    --list) list; exit 0 ;;
    --uninstall) uninstall=1; shift ;;
    -h | --help) usage 0 ;;
    -*) die "unknown option: $1 (see --help)" ;;
    *) [ -z "$src" ] || die "give one version or file, not \"$src\" and \"$1\""; src=$1; shift ;;
  esac
done
src=${src:-latest}

[ "$(id -u)" -eq 0 ] || die "run as root (sudo $0)"

if [ -n "$uninstall" ]; then
  rm -rf "$DEST"
  echo "Removed $DEST. Vitals stops the plugins at its next scan (within a minute)."
  exit 0
fi

# Which plugins: --only, else what the last run installed, else all of them.
if [ -z "$only" ] && [ -f "$DEST/PLUGINS" ]; then
  only=$(cat "$DEST/PLUGINS")
  echo "Keeping the plugins installed before: $only (--only all to get every plugin)"
fi
only=$(printf '%s' "${only:-all}" | tr ', ' '\n\n' | sed '/^$/d' | sort -u | tr '\n' ',' | sed 's/,$//')
case ",$only," in
  *,all,*) only=all ;;
  *)
    for n in $(printf '%s' "$only" | tr ',' ' '); do
      names | grep -qxF "$n" || die "unknown plugin \"$n\"; these exist: $(names | tr '\n' ' ')"
    done
    ;;
esac

for t in tar gzip sha256sum awk; do
  command -v "$t" >/dev/null 2>&1 || die "$t is needed"
done
# BusyBox tar cannot pick directories out of an archive.
tar --version 2>/dev/null | grep -q 'GNU tar' || die "GNU tar is needed (e.g. apk add tar)"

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
    # A progress bar only on a terminal; in container logs it is noise.
    if [ -t 2 ]; then progress=--progress-bar; else progress=-sS; fi
    curl -fL --retry 3 "$progress" -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q --show-progress -O "$2" "$1"
  else
    die "curl or wget is needed"
  fi
}

if [ -f "$src" ]; then
  run=$src
  version=$(basename "$src" | sed -n 's/^netdata-[a-z0-9_]*-\(v[0-9][0-9.]*\)\.gz\.run$/\1/p')
  [ -n "$version" ] || version=unknown
  echo "Using $run (no checksum check for a local file)"
else
  # Name the release "latest" points at, so VERSION says what is installed.
  if [ "$src" = latest ] && command -v curl >/dev/null 2>&1; then
    tag=$(curl -s -o /dev/null -w '%{redirect_url}' "$REPO/latest/download/sha256sums.txt" 2>/dev/null |
      sed -n 's#.*/download/\(v[0-9][0-9.]*\)/sha256sums\.txt$#\1#p')
    [ -z "$tag" ] || src=$tag
  fi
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
  ./usr/libexec/netdata ./$CONF ./usr/share/netdata ./etc/netdata
[ -x "$stage/$PD/go.d.plugin" ] || die "the archive has no plugins"
# Netdata's installer, updater and uninstaller are of no use here.
rm -f "$stage/usr/libexec/netdata/install-service.sh" "$stage/usr/libexec/netdata/netdata-updater.sh" \
  "$stage/usr/libexec/netdata/netdata-uninstaller.sh"

# Drop what the plugins not chosen use, unless a chosen one needs it too.
if [ "$only" != all ]; then
  keep=$work/keep
  : >"$keep"
  for n in $(printf '%s' "$only" | tr ',' ' '); do
    for f in $(field "$n" 2); do echo "$PD/$f"; done >>"$keep"
    for p in $(field "$n" 3); do echo "$p"; done >>"$keep"
  done
  for n in $(names); do
    for f in $(field "$n" 2); do echo "$PD/$f"; done
    for p in $(field "$n" 3); do echo "$p"; done
  done | sort -u | while read -r p; do
    grep -qxF "$p" "$keep" || rm -rf "${stage:?}/$p"
  done
  # Programs in plugins.d that no chosen plugin uses (Netdata's own cgroup
  # helpers, tools); the small shell helpers stay.
  for f in "$stage/$PD"/*; do
    b=$(basename "$f")
    case "$b" in *.sh | *.sh.inc) continue ;; esac
    grep -qxF "$PD/$b" "$keep" || rm -rf "$f"
  done
fi

# etc/netdata/orig points at the stock configuration, as in a Netdata install.
ln -s "$DEST/$CONF" "$stage/etc/netdata/orig"

# Vitals runs as root, so the plugins need no setuid bits; drop them all.
find "$stage" -type f -perm /6000 -exec chmod ug-s {} +
chown -R root:root "$stage"
chmod 0755 "$stage/$PD"
echo "$version" >"$stage/VERSION"
echo "$only" >"$stage/PLUGINS"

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

nd="Netdata $version"
[ "$version" != unknown ] || nd=Netdata
size=$(du -sh "$DEST" | cut -f1)
echo
if [ "$only" = all ]; then
  echo "Installed every plugin of $nd in $DEST ($size)."
else
  echo "Installed $(echo "$only" | sed 's/,/, /g') from $nd in $DEST ($size)."
fi
echo "Configure collectors in $DEST/etc/netdata (stock examples: $DEST/$CONF)."
echo "Vitals starts them within a minute; see Settings > Plugins in the dashboard."
case ",$only," in
  *,all,* | *,python.d,*) command -v python3 >/dev/null 2>&1 || echo "Note: python.d.plugin needs python3, which is not installed." ;;
esac
case ",$only," in
  *,all,* | *,charts.d,* | *,ioping,*) command -v bash >/dev/null 2>&1 || echo "Note: charts.d.plugin and ioping.plugin need bash, which is not installed." ;;
esac
if command -v systemctl >/dev/null 2>&1 && systemctl is-active --quiet netdata 2>/dev/null; then
  echo
  echo "Note: a Netdata agent is running on this machine. Vitals uses its plugins too,"
  echo "so stop it (systemctl disable --now netdata) to avoid collecting everything twice."
fi
