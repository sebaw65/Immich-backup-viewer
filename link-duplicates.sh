#!/bin/sh
# Written by Backup Viewer for Immich. Joins identical photos of different Immich accounts: each
# account keeps its own file name, but the names lead to the same data on the disk (hard links).
# Nothing in the Immich database changes. Run it where the paths below are valid: on the server,
# or inside the Immich container.
set -u
export LC_ALL=C

mode=check
case "${1-}" in
  '') ;;
  --polacz) mode=link ;;
  --cofnij) mode=undo ;;
  *)
    echo "Użycie: sh $0             sprawdza pliki i niczego nie zmienia"
    echo "        sh $0 --polacz    łączy identyczne pliki"
    echo "        sh $0 --cofnij    rozdziela je z powrotem na osobne kopie"
    exit 2
    ;;
esac

ready=0 changed=0 already=0 problems=0 bytes=0 tmp=
trap '[ -z "$tmp" ] || rm -f "$tmp"' EXIT
trap 'exit 130' HUP INT TERM

problem() {
  problems=$((problems + 1))
  echo "POMINIĘTE ($1): $2"
}

size() { stat -c %s "$1"; }

# The new file gets its final name in one step, so the photo is never missing.
replace() { # source target
  tmp="$2.backup-viewer-$$"
  if [ -e "$tmp" ]; then
    tmp=
    return 1
  fi
  if [ "$mode" = link ]; then
    ln "$1" "$tmp"
  else
    cp -p "$1" "$tmp" && cmp -s "$1" "$tmp"
  fi && mv -f "$tmp" "$2" && tmp= && return 0
  rm -f "$tmp"
  tmp=
  return 1
}

pair() { # kept duplicate
  for f in "$1" "$2"; do
    if [ ! -f "$f" ] || [ -L "$f" ]; then
      problem "nie ma takiego pliku" "$f"
      return
    fi
  done
  if [ "$1" -ef "$2" ]; then
    if [ "$mode" != undo ]; then
      already=$((already + 1))
    elif replace "$1" "$2"; then
      changed=$((changed + 1))
    else
      problem "nie udało się rozdzielić" "$2"
    fi
    return
  fi
  [ "$mode" != undo ] || return 0
  if [ "$(stat -c %d "$1")" != "$(stat -c %d "$2")" ]; then
    problem "pliki są na różnych systemach plików" "$2"
  elif [ "$(stat -c %u:%g:%a "$1")" != "$(stat -c %u:%g:%a "$2")" ]; then
    problem "pliki mają różnych właścicieli albo uprawnienia" "$2"
  elif ! cmp -s "$1" "$2"; then
    problem "pliki nie są identyczne" "$2"
  else
    n=$(size "$2")
    if [ "$mode" = check ]; then
      ready=$((ready + 1)) bytes=$((bytes + n))
    elif replace "$1" "$2"; then
      changed=$((changed + 1)) bytes=$((bytes + n))
    else
      problem "nie udało się połączyć" "$2"
    fi
  fi
}

#PAIRS#

mb=$((bytes / 1000000))
case $mode in
  check)
    echo "Do połączenia: $ready, już połączone: $already, pominięte: $problems. Do odzyskania: $mb MB."
    echo "Nic nie zostało zmienione. Aby połączyć pliki: sh $0 --polacz"
    ;;
  link) echo "Połączone: $changed, już wcześniej połączone: $already, pominięte: $problems. Odzyskane: $mb MB." ;;
  undo) echo "Rozdzielone: $changed, pominięte: $problems." ;;
esac
[ "$problems" -eq 0 ]
