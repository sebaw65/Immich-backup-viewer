# Sent over SSH by Backup Viewer for Immich. Looks for the place where the given photo paths exist:
# on this system, in a Docker or Podman container, in a Proxmox LXC container, or in a Docker
# container inside one. Changes nothing. Prints one line for each place that has any of them:
# @place|sudo|lxc id|runtime|container id|name|found|writable|device:inode of the first one
export LC_ALL=C PATH="$PATH:/usr/local/bin:/usr/sbin:/sbin"
probe='n=0 w=0 first=
for f in "$@"; do
  [ -f "$f" ] || continue
  n=$((n + 1))
  [ -r "$f" ] && [ -w "${f%/*}" ] && w=$((w + 1))
  [ -n "$first" ] || first=$(stat -c %d:%i "$f" 2>/dev/null)
done
echo "$n|$w|$first"'

sudo=
if [ "$(id -u)" != 0 ] && command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  sudo='sudo -n'
fi

look() { # fields, command prefix, photos
  fields=$1 prefix=$2
  shift 2
  found=$($prefix sh -c "$probe" sh "$@" </dev/null 2>/dev/null)
  case $found in
    '' | 0\|*) ;;
    *) echo "@place|$fields|$found" ;;
  esac
}

containers() { # lxc id, its name, command prefix, photos
  lxc=$1 lxcname=$2 outer=$3
  shift 3
  for runtime in docker podman; do
    $outer $runtime ps --format '{{.ID}} {{.Names}}' </dev/null 2>/dev/null | while read -r id name; do
      look "$sudo|$lxc|$runtime|$id|$lxcname$name" "$outer $runtime exec $id" "$@"
    done
  done
}

set -f
look '||||' '' "$@"
[ -z "$sudo" ] || look "$sudo||||" "$sudo" "$@"
containers '' '' "$sudo" "$@"
if command -v pct >/dev/null 2>&1 || [ -x /usr/sbin/pct ]; then
  $sudo pct list </dev/null 2>/dev/null | while read -r id status rest; do
    [ "$status" = running ] || continue
    name=${rest##* }
    look "$sudo|$id|||$name" "$sudo pct exec $id --" "$@"
    containers "$id" "$name / " "$sudo pct exec $id --" "$@"
  done
fi
echo @end
