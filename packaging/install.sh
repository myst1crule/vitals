#!/bin/sh
# Install Vitals as a systemd service from a source checkout.
#   sudo ./packaging/install.sh            # build (needs Go 1.25+) and install
#   sudo ./packaging/install.sh ./vitals   # install a binary you already built
#   sudo ./packaging/install.sh --with-plugins            # ... and Netdata's plugins (all, or those installed before)
#   sudo ./packaging/install.sh --with-plugins=go.d,apps  # ... and just those
#   sudo ./packaging/install.sh --uninstall
# --with-plugins runs packaging/netdata-plugins.sh (see its --list for the plugins).
set -eu

PREFIX=/usr/local/bin
ETC=/etc/vitals
UNIT=/etc/systemd/system/vitals.service
here=$(cd "$(dirname "$0")/.." && pwd)

bin=
plugins=
uninstall=
while [ $# -gt 0 ]; do
  case "$1" in
    --with-plugins) plugins=default; shift ;;
    --with-plugins=*) plugins=${1#--with-plugins=}; [ -n "$plugins" ] || plugins=default; shift ;;
    --uninstall) uninstall=1; shift ;;
    -h | --help) sed -n '2,8p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) echo "unknown option: $1 (see --help)" >&2; exit 1 ;;
    *) bin=$1; shift ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root (sudo $0)" >&2
  exit 1
fi

if [ -n "$uninstall" ]; then
  systemctl disable --now vitals 2>/dev/null || true
  rm -f "$UNIT" "$PREFIX/vitals"
  systemctl daemon-reload 2>/dev/null || true
  echo "Removed the binary and service. Config ($ETC) and data (/var/lib/vitals) were kept."
  if [ -d /opt/vitals/netdata ]; then
    echo "Netdata's plugins are still in /opt/vitals/netdata: sudo $here/packaging/netdata-plugins.sh --uninstall"
  fi
  exit 0
fi

if [ -z "$bin" ]; then
  command -v go >/dev/null 2>&1 || { echo "Go 1.25+ is needed to build (or pass a prebuilt binary)" >&2; exit 1; }
  echo "Building..."
  (cd "$here" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$here/vitals" ./cmd/vitals)
  bin="$here/vitals"
fi

install -m 0755 "$bin" "$PREFIX/vitals"
install -d -m 0755 "$ETC" "$ETC/plugins.d" "$ETC/health.d" /usr/libexec/vitals/plugins.d
install -d -m 0750 /var/lib/vitals
if [ ! -f "$ETC/vitals.yaml" ]; then
  install -m 0640 "$here/vitals.example.yaml" "$ETC/vitals.yaml"
  echo "Wrote $ETC/vitals.yaml"
else
  echo "Kept existing $ETC/vitals.yaml"
fi

if [ -n "$plugins" ]; then
  echo
  echo "Installing Netdata's plugins..."
  if [ "$plugins" = default ]; then set --; else set -- --only "$plugins"; fi
  # A failed download should not undo the agent install: say so and go on.
  if ! sh "$here/packaging/netdata-plugins.sh" "$@"; then
    echo "The plugins were not installed; Vitals runs without them. Try again later with" >&2
    echo "  sudo $here/packaging/netdata-plugins.sh $*" >&2
  fi
  echo
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  install -m 0644 "$here/packaging/systemd/vitals.service" "$UNIT"
  systemctl daemon-reload
  systemctl enable --now vitals
  sleep 2
  systemctl --no-pager --lines=0 status vitals || true
else
  echo "systemd not found: start it yourself with  $PREFIX/vitals -config $ETC/vitals.yaml"
fi

echo
echo "Dashboard: http://$(hostname):19990/"
if [ -f /var/lib/vitals/initial-admin-password ]; then
  echo "Sign in as 'admin' with the password in /var/lib/vitals/initial-admin-password"
fi
if [ -z "$plugins" ] && [ ! -d /opt/vitals/netdata ]; then
  echo "Netdata's collectors (databases, web servers, SNMP...) are optional:"
  echo "  sudo $here/packaging/netdata-plugins.sh --list"
fi
