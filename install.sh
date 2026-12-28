#!/bin/sh
# Installs or updates jam for the current user. No admin rights needed.
#   curl -fsSL https://raw.githubusercontent.com/rubenartus/jam/main/install.sh | sh
# Or from an unpacked copy: ./install.sh
set -e
if [ -t 1 ] && [ -z "$NO_COLOR" ] && [ "$TERM" != dumb ]; then
  e=$(printf '\033'); ok="$e[32m✓$e[0m "; no="$e[31m✗$e[0m "; cmd="$e[1;35m"; dim="$e[2m"; off="$e[0m"
  printf '\n%s\n\n' "$e[1;35m▞▚ jam$off"
else ok=""; no=""; cmd=""; dim=""; off=""; fi
repo=${JAM_REPO:-rubenartus/jam}
site=${JAM_SITE:-https://github.com/$repo/releases/latest/download}
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) echo "jam runs on Linux and macOS, not on $os."; exit 1 ;; esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo "There is no ready-made jam for $(uname -m). Build it from the source: go build -o jam ./cmd/jam"; exit 1 ;;
esac
name="jam-$os-$arch"
dir=${JAM_BIN:-$HOME/.local/bin}
mkdir -p "$dir"
new="$dir/.jam.new.$$"
trap 'rm -f "$new" "$new.sums"' EXIT
from=""
case "$0" in
  *install.sh)
    here=$(cd "$(dirname "$0")" && pwd)
    for d in "$here/bin" "$here/dist/bin"; do [ -f "$d/$name" ] && from="$d/$name" && break; done ;;
esac
if [ -n "$from" ]; then
  cp "$from" "$new"
else
  get() { if command -v curl >/dev/null 2>&1; then curl -fsSL "$1" -o "$2"; else wget -qO "$2" "$1"; fi; }
  echo "${dim}Downloading jam ...$off"
  get "$site/$name" "$new" && get "$site/SHA256SUMS" "$new.sums" || { echo "${no}The download from $site did not work."; exit 1; }
  want=$(awk -v n="$name" '$2 == n || $2 == "*" n {print $1}' "$new.sums")
  if command -v sha256sum >/dev/null 2>&1; then have=$(sha256sum "$new" | cut -d' ' -f1); else have=$(shasum -a 256 "$new" | cut -d' ' -f1); fi
  [ -n "$want" ] && [ "$want" = "$have" ] || { echo "${no}The downloaded file is damaged: its checksum does not match. Nothing was installed."; exit 1; }
fi
chmod 755 "$new"
[ "$os" = darwin ] && xattr -d com.apple.quarantine "$new" 2>/dev/null || true
"$new" version >/dev/null || { echo "${no}This jam does not run on your computer. Nothing was installed."; exit 1; }
mv -f "$new" "$dir/jam"
echo "${ok}Installed $("$dir/jam" version) to $dir/jam"
case ":$PATH:" in
  *":$dir:"*) ;;
  *)
    case "${SHELL##*/}" in zsh) rc="$HOME/.zshrc" ;; bash) rc="$HOME/.bashrc" ;; *) rc="$HOME/.profile" ;; esac
    line="export PATH=\"$dir:\$PATH\""
    if grep -qsF "$line" "$rc"; then
      echo "Open a new terminal, so that it finds jam."
    else
      echo
      echo "Your terminal does not look for programs in $dir yet, so it would not find jam."
      echo "This line in $rc changes that:  $line"
      yes=n
      if [ -r /dev/tty ] && [ -w /dev/tty ] && (: </dev/tty) 2>/dev/null; then
        printf 'Add it? [Y/n] ' >/dev/tty
        read -r yes </dev/tty || yes=n
      fi
      case "$yes" in
        ""|y|Y|yes|j|J|ja) printf '\n# added by the jam installer\n%s\n' "$line" >> "$rc"; echo "${ok}Added. Open a new terminal, or run: $line" ;;
        *) echo "Nothing was changed. Add it yourself, or start jam with: $dir/jam" ;;
      esac
    fi ;;
esac
v=$(git version 2>/dev/null | sed 's/[^0-9]*\([0-9]*\)\.\([0-9]*\).*/\1 \2/') || true
set -- $v
if [ -z "$1" ]; then echo "Git is missing. Install it before you run jam."
elif [ "$1" -lt 2 ] || { [ "$1" -eq 2 ] && [ "$2" -lt 38 ]; }; then echo "Your git ($1.$2) is too old; jam needs 2.38 or newer. On a Mac: brew install git"; fi
echo; echo "Next: go into your game's folder and run  ${cmd}jam$off"
