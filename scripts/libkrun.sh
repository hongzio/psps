#!/bin/sh
# Builds the libkrun psps runs krun VMs on (third_party/libkrun): upstream at
# the commit UPSTREAM names, patches/ applied, and puts libkrun.dylib in DIR
# (default: the repo's libexec/, where bin/psps looks first). A build is kept
# in the cache under a key of everything that goes into it, so the next one
# with the same inputs only copies it.
# Usage: mise run libkrun [DIR]   (the task brings Rust and zig)
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
dest=${1:-$root/libexec}
src=$root/third_party/libkrun
# shellcheck source=/dev/null
. "$src/UPSTREAM"
# Disks and the network; no GPU, so nothing outside the system is linked.
features=blk,net
die() {
    echo "libkrun: $*" >&2
    exit 1
}
command -v cargo >/dev/null || die "no cargo here: run it as \`mise run libkrun\`"
command -v zig >/dev/null || die "no zig here: run it as \`mise run libkrun\`"

key=$({
    echo "$repo $commit $features"
    cargo --version
    zig version
    cat "$src"/patches/*.patch
} | shasum -a 256 | cut -c1-16)
cache=${XDG_CACHE_HOME:-$HOME/Library/Caches}/psps/libkrun/$key

if [ ! -f "$cache/libkrun.dylib" ]; then
    echo "libkrun: building $branch@$(echo "$commit" | cut -c1-12) with $(ls "$src"/patches | wc -l | tr -d ' ') patch(es)" >&2
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    git -C "$work" init -q
    git -C "$work" fetch -q --depth 1 "$repo" "$commit"
    git -C "$work" checkout -q FETCH_HEAD
    git -C "$work" -c user.name=psps -c user.email=psps@invalid am -q "$src"/patches/*.patch
    # The build scripts' bindgen needs Apple's libclang, which they find
    # only through these: cargo runs here, not under make, as SIP drops
    # DYLD_* on the way through /usr/bin/make.
    clang_lib=$(dirname "$(dirname "$(xcrun --find clang)")")/lib
    [ -f "$clang_lib/libclang.dylib" ] || die "no libclang.dylib in $clang_lib (xcode-select --install)"
    # The init the VM boots is a static Linux binary, built by zig.
    (cd "$work" && LIBCLANG_PATH=$clang_lib DYLD_FALLBACK_LIBRARY_PATH=$clang_lib \
        CC_LINUX="zig cc -target aarch64-linux-musl" \
        cargo build --locked --release --features "$features")
    lib=$work/target/release/libkrun.dylib
    nm -gU "$lib" | grep -q ' _krun_add_vsock_port2$' || die "the build has no krun_add_vsock_port2"
    # Anything but the system's would have to be on every Mac psps runs on.
    others=$(otool -L "$lib" | tail -n +2 | awk '{print $1}' | grep -vE '^(/usr/lib/|/System/Library/|libkrun)' || true)
    [ -z "$others" ] || die "the build links $others"
    mkdir -p "$cache"
    cp "$lib" "$cache/libkrun.dylib.tmp"
    mv "$cache/libkrun.dylib.tmp" "$cache/libkrun.dylib"
fi

mkdir -p "$dest"
cp "$cache/libkrun.dylib" "$dest/libkrun.dylib.tmp"
mv "$dest/libkrun.dylib.tmp" "$dest/libkrun.dylib"
echo "libkrun: $dest/libkrun.dylib" >&2
