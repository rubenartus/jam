#!/bin/sh
# Installs or updates jam for the current user. No admin rights needed.
#   curl -fsSL https://raw.githubusercontent.com/rubenartus/jam/main/install.sh | sh
# Or from an unpacked copy: ./install.sh
#
# The checksum finds a damaged or cut off download. It comes from the same
# place as jam itself, so it does not help if that place was taken over.
set -e

fail() { echo "${no}$1" >&2; exit 1; }

get() { # address, file. The shell writes the file: some curls may not.
  case "$1" in https://*) only="--proto =https" ;; *) only="" ;; esac
  if command -v curl >/dev/null 2>&1; then curl -fsSL $only "$1" > "$2"
  elif command -v wget >/dev/null 2>&1; then wget -qO - "$1" > "$2"
  else fail "curl or wget is needed to download jam. Install one of them first."; fi
}

sum() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum < "$1"
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 < "$1"
  elif command -v openssl >/dev/null 2>&1; then openssl dgst -sha256 -r < "$1"
  else fail "sha256sum, shasum or openssl is needed to check the download. Nothing was installed."; fi | cut -d' ' -f1
}

# Where this person's terminal looks for its settings, and the line for it.
settings() {
  line="export PATH=\"$dir:\$PATH\""
  case "${SHELL##*/}" in
    zsh) rc="${ZDOTDIR:-$HOME}/.zshrc" ;;
    fish) rc="${XDG_CONFIG_HOME:-$HOME/.config}/fish/conf.d/jam.fish"; line="set -gx PATH \"$dir\" \$PATH" ;;
    bash)
      rc="$HOME/.bashrc"
      if [ "$os" = darwin ]; then # its terminals read only the first of these
        rc="$HOME/.bash_profile"
        for f in "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile"; do
          if [ -f "$f" ]; then rc=$f; break; fi
        done
      fi ;;
    *) rc="$HOME/.profile" ;;
  esac
}

path() {
  case ":$PATH:" in *":$dir:"*) return 0 ;; esac
  case "$dir" in
    *[:\"\\\$\`]*) echo "Start jam with its full name: $dir/jam"; return 0 ;;
  esac
  settings
  if grep -qsF "$line" "$rc"; then
    echo "Open a new terminal, so that it finds jam."
    return 0
  fi
  echo
  echo "Your terminal does not look for programs in $dir yet, so it would not find jam."
  echo "This line in $rc changes that:  $line"
  yes=n
  if [ -r /dev/tty ] && [ -w /dev/tty ] && (: </dev/tty) 2>/dev/null; then
    printf 'Add it? [Y/n] ' >/dev/tty
    read -r yes </dev/tty || yes=n
  fi
  case "$yes" in
    ""|y|Y|yes|j|J|ja)
      if mkdir -p "$(dirname "$rc")" 2>/dev/null && { printf '\n# added by the jam installer\n%s\n' "$line" >> "$rc"; } 2>/dev/null; then
        echo "${ok}Added. Open a new terminal, or run: $line"
      else
        echo "$rc cannot be changed. Add the line yourself, or start jam with: $dir/jam"
      fi ;;
    *) echo "Nothing was changed. Add it yourself, or start jam with: $dir/jam" ;;
  esac
}

main() {
  if [ -t 1 ] && [ -z "$NO_COLOR" ] && [ "$TERM" != dumb ]; then
    e=$(printf '\033'); ok="$e[32m✓$e[0m "; no="$e[31m✗$e[0m "; cmd="$e[1;35m"; dim="$e[2m"; off="$e[0m"
    printf '\n%s\n\n' "$e[1;35m▞▚ jam$off"
  else ok=""; no=""; cmd=""; dim=""; off=""; fi
  umask go-w # nobody else may ever replace the program
  repo=${JAM_REPO:-rubenartus/jam}
  site=${JAM_SITE:-https://github.com/$repo/releases/latest/download}
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$os" in linux|darwin) ;; *) fail "jam runs on Linux and macOS, not on $os." ;; esac
  cpu=$(uname -m)
  # A terminal that runs under Rosetta says x86_64 on an Apple chip.
  if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then cpu=arm64; fi
  case "$cpu" in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) fail "There is no ready-made jam for $cpu. Build it from the source: go build -o jam ./cmd/jam" ;;
  esac
  name="jam-$os-$arch"
  if [ -z "$JAM_BIN" ] && [ -z "$HOME" ]; then fail "HOME is not set, so there is no place for jam. Say where: JAM_BIN=/some/folder"; fi
  dir=${JAM_BIN:-$HOME/.local/bin}
  case "$dir" in /*) ;; *) dir="$(pwd)/$dir" ;; esac
  mkdir -p "$dir" 2>/dev/null || fail "The folder $dir cannot be made. Choose another one: JAM_BIN=/some/folder"
  if [ -d "$dir/jam" ]; then fail "$dir/jam is a folder. Move it away, or choose another place: JAM_BIN=/some/folder"; fi
  new="$dir/.jam.new.$$"
  trap 'rm -f "$new" "$new.sums"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' HUP TERM
  (: > "$new") 2>/dev/null || fail "You may not write to $dir. Choose another folder: JAM_BIN=/some/folder"
  from=""
  case "$0" in
    *install.sh)
      here=$(cd "$(dirname "$0")" && pwd)
      for d in "$here/bin" "$here/dist/bin"; do
        if [ -f "$d/$name" ]; then from="$d/$name"; break; fi
      done ;;
  esac
  if [ -n "$from" ]; then
    cp "$from" "$new"
  else
    echo "${dim}Downloading jam ...$off"
    { get "$site/$name" "$new" && get "$site/SHA256SUMS" "$new.sums"; } || fail "The download from $site did not work. Nothing was installed."
    want=$(awk -v n="$name" '$2 == n || $2 == "*" n {print $1}' "$new.sums")
    have=$(sum "$new")
    [ -n "$have" ] || exit 1
    if [ -z "$want" ] || [ "$want" != "$have" ]; then fail "The downloaded file is damaged: its checksum does not match. Nothing was installed."; fi
  fi
  chmod 755 "$new"
  if [ "$os" = darwin ]; then xattr -d com.apple.quarantine "$new" 2>/dev/null || true; fi
  "$new" version >/dev/null 2>&1 || fail "This jam does not run on your computer. Nothing was installed."
  # A new file takes the place of the old one, which may be running.
  mv -f "$new" "$dir/jam" || fail "$dir/jam could not be replaced. Does it belong to someone else? Choose another folder: JAM_BIN=/some/folder"
  echo "${ok}Installed $("$dir/jam" version) to $dir/jam"
  path
  other=$(command -v jam 2>/dev/null) || other=""
  case "$other" in
    ""|"$dir/jam") ;;
    /*) echo "Careful: there is another program called jam, $other. Check with: jam version" ;;
  esac
  v=$(git version 2>/dev/null | sed 's/[^0-9]*\([0-9]*\)\.\([0-9]*\).*/\1 \2/') || true
  set -- $v
  if [ -z "$1" ]; then echo "Git is missing. Install it before you run jam."
  elif [ "$1" -lt 2 ] || { [ "$1" -eq 2 ] && [ "$2" -lt 38 ]; }; then echo "Your git ($1.$2) is too old; jam needs 2.38 or newer. On a Mac: brew install git"; fi
  echo; echo "Next: go into your game's folder and run  ${cmd}jam$off"
}

# All of it stands in functions, so that a download of this script that was
# cut off does nothing at all.
main "$@"
