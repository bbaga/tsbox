#!/usr/bin/env bash
# Builds the tsbox engine (QuickJS-ng + tsbox_engine.c) into a WebAssembly
# module, from pinned and checksum-verified inputs:
#
#   - wasi-sdk (clang + WASI sysroot)  from github.com/WebAssembly/wasi-sdk
#   - QuickJS-ng amalgamated source    from github.com/quickjs-ng/quickjs
#
# Usage:  engine/build.sh [output path]      (default: engine/build/tsbox-engine.wasm)
# Downloads are cached in engine/.cache (override with TSBOX_BUILD_CACHE).
set -euo pipefail

WASI_SDK_VERSION=34.0
QUICKJS_NG_VERSION=v0.18.0
QUICKJS_NG_AMALGAM_SHA256=6c05066a6b62b483e2ba0f83d7a16688c6958182b214bfd693529434cef84a9e

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
out="${1:-$here/build/tsbox-engine.wasm}"
cache="${TSBOX_BUILD_CACHE:-$here/.cache}"
mkdir -p "$cache" "$(dirname "$out")"

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)   sdk_asset=wasi-sdk-$WASI_SDK_VERSION-x86_64-linux;  sdk_sha=b761e3a0721dbae9c09a0059e5fdb2bf917d1b4a8a7b430fb3b5aafb0984b2c4 ;;
  Linux-aarch64)  sdk_asset=wasi-sdk-$WASI_SDK_VERSION-arm64-linux;   sdk_sha=f7e243dff54d60bcc576e94d6166b69f410f2500ae4a9ceef34315be10e77971 ;;
  Darwin-arm64)   sdk_asset=wasi-sdk-$WASI_SDK_VERSION-arm64-macos;   sdk_sha=9c59398106b417f8f14913380fdf0097a8cc0ff4af9eb3ce0065a859e88d49e9 ;;
  Darwin-x86_64)  sdk_asset=wasi-sdk-$WASI_SDK_VERSION-x86_64-macos;  sdk_sha=87d27fa8adc68dee59bfbf2e22a6d34ef717c34d6bf1d8af2a56fc929d9ce0eb ;;
  *) echo "unsupported build host: $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

fetch() { # url dest sha256
  if [ ! -f "$2" ] || [ "$(sha256 "$2")" != "$3" ]; then
    echo "downloading $1" >&2
    curl -fsSL --retry 3 -o "$2.tmp" "$1"
    mv "$2.tmp" "$2"
  fi
  local got; got="$(sha256 "$2")"
  if [ "$got" != "$3" ]; then
    echo "checksum mismatch for $2: got $got, want $3" >&2; rm -f "$2"; exit 1
  fi
}

sdk_major="${WASI_SDK_VERSION%%.*}"
fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-$sdk_major/$sdk_asset.tar.gz" \
      "$cache/$sdk_asset.tar.gz" "$sdk_sha"
fetch "https://github.com/quickjs-ng/quickjs/releases/download/$QUICKJS_NG_VERSION/quickjs-amalgam.zip" \
      "$cache/quickjs-amalgam-$QUICKJS_NG_VERSION.zip" "$QUICKJS_NG_AMALGAM_SHA256"

sdk="$cache/$sdk_asset"
[ -x "$sdk/bin/clang" ] || tar -xzf "$cache/$sdk_asset.tar.gz" -C "$cache"
src="$cache/quickjs-$QUICKJS_NG_VERSION"
[ -f "$src/quickjs-amalgam.c" ] || { mkdir -p "$src"; unzip -oq "$cache/quickjs-amalgam-$QUICKJS_NG_VERSION.zip" -d "$src"; }

# Deterministic flags: no debug info, no build paths, fixed options.
"$sdk/bin/clang" \
  --target=wasm32-wasip1 --sysroot="$sdk/share/wasi-sysroot" \
  -O2 -g0 -mexec-model=reactor \
  -ffile-prefix-map="$src"=quickjs -ffile-prefix-map="$here"=engine \
  -I "$src" \
  -Wl,-z,stack-size=4194304 -Wl,--strip-all \
  -o "$out" \
  "$src/quickjs-amalgam.c" "$here/tsbox_engine.c"

echo "built $out"
echo "sha256 $(sha256 "$out")"
