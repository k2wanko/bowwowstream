#!/bin/sh
# Installs bowwowstream from a release on GitHub on Linux (x86-64 or arm64), or updates it when run again. It checks
# the release's archive against its SHA256SUMS, unpacks it into ~/.local/share/bowwowstream/<version>/, checks that
# bowwowstream starts, links ~/.local/bin/bowwowstream to it and removes the other versions there. When ~/.local/bin
# is not on PATH, it adds it in the shell's startup file and says which, unless --no-modify-path is given. The binary is
# static: it needs no glibc of any version. ffmpeg is not installed; most systems, Muse's VM included, have it.
#
# Adapted from the installer of nyosegawa/irodori-cpu (Apache License 2.0).
#
# usage: curl -fsSL https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh | sh
#        sh install.sh [--version X.Y.Z] [--no-modify-path]

set -eu

repository=k2wanko/bowwowstream
version=
modify_path=yes

fail() {
    printf 'bowwowstream installer: %s\n' "$1" >&2
    exit 1
}

say() {
    printf '%s\n' "$1" >&2
}

home() {
    case "$1" in
        "$HOME"/*) printf '~/%s' "${1#"$HOME"/}" ;;
        *) printf '%s' "$1" ;;
    esac
}

value() {
    [ $# -ge 2 ] || fail "$1 needs a value"
    printf '%s' "$2"
}

while [ $# -gt 0 ]; do
    case "$1" in
        --version) version=$(value "$@"); shift 2 ;;
        --version=*) version=${1#*=}; shift ;;
        --no-modify-path) modify_path=no; shift ;;
        -h | --help)
            say "usage: install.sh [--version X.Y.Z] [--no-modify-path]"
            say "Installs bowwowstream's latest release, or X.Y.Z, into $HOME/.local/share/bowwowstream, links"
            say "$HOME/.local/bin/bowwowstream to it, and adds $HOME/.local/bin to PATH in the shell's startup file unless"
            say "--no-modify-path is given."
            exit 0
            ;;
        *) fail "there is no option $1; the options are --version and --no-modify-path" ;;
    esac
done

[ "$(uname -s)" = Linux ] || fail "the releases are for Linux, not $(uname -s); build bowwowstream from source as its README says"
case "$(uname -m)" in
    x86_64 | amd64) arch=x64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "the releases are for x86-64 and arm64, not $(uname -m); build bowwowstream from source as its README says" ;;
esac
command -v ffmpeg >/dev/null 2>&1 || say "ffmpeg is not on PATH: bowwowstream needs it to encode (or FLV piped in with --flv -)."
command -v curl >/dev/null 2>&1 || fail "curl is needed to download the release"
command -v tar >/dev/null 2>&1 || fail "tar is needed to unpack the release"

# The latest release is where /releases/latest redirects, which needs no API and no token.
if [ -z "$version" ]; then
    latest=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$repository/releases/latest") ||
        fail "cannot reach https://github.com/$repository/releases/latest"
    version=${latest##*/v}
fi
version=${version#v}
case "$version" in
    [0-9]*.[0-9]*.[0-9]*) ;;
    *) fail "\"$version\" is not a release's version, such as 0.1.0" ;;
esac

root=$HOME/.local/share/bowwowstream
bin=$HOME/.local/bin
target=$root/$version/bowwowstream
link=$bin/bowwowstream
archive=bowwowstream-$version-linux-$arch.tar.gz
if [ -e "$link" ] || [ -L "$link" ]; then
    case "$(readlink "$link" 2>/dev/null || true)" in
        "$root"/*) ;;
        *) fail "$(home "$link") is there and is not this installer's link; move it away and run this again" ;;
    esac
fi

if [ "$(readlink "$link" 2>/dev/null || true)" = "$target" ] && [ -x "$target" ]; then
    say "bowwowstream $version is installed already, in $(home "$root/$version")."
else
    # Nothing goes under the home folder until the archive is checked and its bowwowstream starts.
    work=$(mktemp -d "${TMPDIR:-/tmp}/bowwowstream-install.XXXXXX")
    trap 'rm -rf "$work"' EXIT
    trap 'rm -rf "$work"; exit 1' INT TERM
    base=https://github.com/$repository/releases/download/v$version
    say "Downloading $base/$archive"
    curl -fsSL -o "$work/$archive" "$base/$archive" || fail "cannot download $base/$archive; check that release $version exists and has it"
    curl -fsSL -o "$work/SHA256SUMS" "$base/SHA256SUMS" || fail "cannot download $base/SHA256SUMS"
    sha256=$(awk -v name="$archive" '$2 == name || $2 == "*" name { print $1 }' "$work/SHA256SUMS")
    [ -n "$sha256" ] || fail "SHA256SUMS lists no $archive"
    if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum "$work/$archive" | cut -d' ' -f1)
    else
        actual=$(shasum -a 256 "$work/$archive" | cut -d' ' -f1)
    fi
    [ "$actual" = "$sha256" ] || fail "the SHA-256 of $archive is $actual, not $sha256; nothing was installed"
    tar -xzf "$work/$archive" -C "$work" || fail "cannot unpack $archive"
    unpacked=$work/bowwowstream-$version-linux-$arch
    started=$("$unpacked/bowwowstream" --version 2>&1) || fail "the unpacked bowwowstream does not start: $started"
    [ "$started" = "bowwowstream $version" ] || fail "the unpacked bowwowstream says \"$started\", not bowwowstream $version"
    mkdir -p "$root" "$bin"
    rm -rf "${root:?}/$version"
    mv "$unpacked" "$root/$version"
    # The link is made beside the old one and renamed over it, so that bowwowstream is never missing from PATH.
    ln -sf "$target" "$bin/.bowwowstream.$$"
    mv -f "$bin/.bowwowstream.$$" "$link"
    for old in "$root"/[0-9]*.[0-9]*.[0-9]*; do
        if [ -d "$old" ] && [ "$old" != "$root/$version" ]; then
            rm -rf "$old"
            say "Removed ${old##*/}, which $version replaces."
        fi
    done
    say "Installed bowwowstream $version in $(home "$root/$version"), linked from $(home "$link")."
fi

case ":${PATH:-}:" in
    *":$bin:"*)
        say "Run: bowwowstream --help"
        exit 0
        ;;
esac
line='export PATH="$HOME/.local/bin:$PATH"'
case "${SHELL:-}" in
    */zsh) profile=${ZDOTDIR:-$HOME}/.zshrc ;;
    */bash) profile=$HOME/.bashrc ;;
    */fish)
        profile=$HOME/.config/fish/conf.d/bowwowstream.fish
        line='fish_add_path -g "$HOME/.local/bin"'
        ;;
    *) profile=$HOME/.profile ;;
esac
if [ "$modify_path" = no ]; then
    say "$(home "$bin") is not on PATH, and --no-modify-path changed nothing. Add it with this line in your shell's startup file:"
    say "  $line"
    say "or run $(home "$link") directly."
elif [ -f "$profile" ] && grep -qxF "$line" "$profile"; then
    say "$(home "$profile") adds $(home "$bin") to PATH already; open a new terminal, then run: bowwowstream --help"
else
    mkdir -p "$(dirname "$profile")"
    printf '\n# Added by bowwowstream'"'"'s installer\n%s\n' "$line" >>"$profile"
    say "Added $(home "$bin") to PATH in $(home "$profile"), with the line"
    say "  $line"
    say "Open a new terminal, or run that line, then run: bowwowstream --help"
fi
