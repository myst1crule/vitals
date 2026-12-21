#!/bin/sh
# The container's entrypoint: installs Netdata's plugins if
# VITALS_NETDATA_PLUGINS asks for them, then starts Vitals.
#
#   VITALS_NETDATA_PLUGINS  "go.d", a list such as "go.d,python.d", or "all".
#                           Empty: none (and removes plugins installed before,
#                           keeping their configuration).
#   VITALS_NETDATA_VERSION  the Netdata release to take them from, such as
#                           "v2.13.0". Empty: the latest, checked at each start.
#
# The plugins are downloaded from Netdata's GitHub releases by
# netdata-plugins.sh into the data volume, so they stay across restarts and
# image updates; a start only downloads again when the choice changes or a
# newer release is out. Vitals starts once they are in place, so Netdata's
# alerts load with them. If the download fails, Vitals starts with whatever
# was installed before.
set -u

dest=/var/lib/vitals/netdata-plugins
releases=https://github.com/netdata/netdata/releases

log() { echo "vitals-entrypoint: $*"; }

# The newest release's tag, or nothing when GitHub cannot be reached.
latest_tag() {
  curl -s -o /dev/null --max-time 20 -w '%{redirect_url}' "$releases/latest/download/sha256sums.txt" 2>/dev/null |
    sed -n 's#.*/download/\(v[0-9][0-9.]*\)/sha256sums\.txt$#\1#p'
}

install_plugins() {
  # The same normal form netdata-plugins.sh records in PLUGINS.
  want=$(printf '%s' "${VITALS_NETDATA_PLUGINS:-}" | tr ', ' '\n\n' | sed '/^$/d' | sort -u | tr '\n' ',' | sed 's/,$//')
  case ",$want," in *,all,*) want=all ;; esac

  if [ -z "$want" ]; then
    if [ -d "$dest/usr" ]; then
      log "VITALS_NETDATA_PLUGINS is empty: removing the Netdata plugins installed before (their configuration in $dest/etc/netdata stays)"
      rm -rf "$dest/usr" "$dest/PLUGINS" "$dest/VERSION"
    fi
    return 0
  fi
  if [ -d /opt/vitals/netdata ]; then
    log "this image was built with Netdata's plugins; VITALS_NETDATA_PLUGINS is not used"
    return 0
  fi

  version=${VITALS_NETDATA_VERSION:-}
  case "$version" in [0-9]*) version=v$version ;; esac
  target=$version
  [ -n "$target" ] || target=$(latest_tag)

  have=$(cat "$dest/PLUGINS" 2>/dev/null)
  have_version=$(cat "$dest/VERSION" 2>/dev/null)
  if [ "$have" = "$want" ] && [ -d "$dest/usr/libexec/netdata/plugins.d" ]; then
    if [ -z "$target" ]; then
      log "keeping Netdata $have_version plugins ($have); could not check for a newer release"
      return 0
    fi
    if [ "$have_version" = "$target" ]; then
      log "Netdata $have_version plugins are installed ($have)"
      return 0
    fi
  fi

  if [ -n "$have" ]; then
    log "installing Netdata's plugins ($want, ${target:-latest}) in place of $have_version ($have)"
  else
    log "installing Netdata's plugins ($want, ${target:-latest}); the first download takes a minute or two"
  fi
  tmp=$dest.tmp
  rm -rf "$tmp"
  mkdir -p "$tmp"
  if TMPDIR=$tmp VITALS_NETDATA_DIR=$dest /usr/local/bin/netdata-plugins --only "$want" "${target:-latest}"; then
    :
  else
    log "could not install Netdata's plugins; starting Vitals without the change (the next start tries again)"
  fi
  rm -rf "$tmp"
}

# What some plugins need besides themselves. Packages are not in the data
# volume, so a new container installs them again.
install_runtimes() {
  case ",$(cat "$dest/PLUGINS" 2>/dev/null)," in
    ,,) return 0 ;;
  esac
  pkgs=
  case ",$(cat "$dest/PLUGINS")," in
    *,all,* | *,python.d,*) command -v python3 >/dev/null 2>&1 || pkgs="$pkgs python3" ;;
  esac
  case ",$(cat "$dest/PLUGINS")," in
    *,all,* | *,charts.d,* | *,ioping,*) command -v bash >/dev/null 2>&1 || pkgs="$pkgs bash" ;;
  esac
  if [ -n "$pkgs" ]; then
    log "installing what the plugins need:$pkgs"
    # shellcheck disable=SC2086
    apk add --no-cache --quiet $pkgs || log "could not install$pkgs; the plugins that need them will not run"
  fi
}

# Only when starting the agent, not for "reset-password", "mcp" or "-version".
case " $* " in
  *" reset-password "* | *" mcp "* | *" -version "* | *" --version "* | *" -h "* | *" -help "* | *" --help "*) ;;
  *)
    install_plugins
    install_runtimes
    ;;
esac

exec /usr/local/bin/vitals -config /etc/vitals/vitals.yaml "$@"
