#!/usr/bin/env bash
set -euo pipefail

# Use a dedicated upstream checkout; this applies only the reviewed build patches.
recipe_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
pins="$recipe_dir"
jit_dir=luajit
channel=compatibility
if [[ ${1:-} == --preview ]]; then
  pins="$recipe_dir/preview"
  jit_dir=3rd/luajit
  channel=preview
  shift
fi
source_dir="$(cd "${1:?usage: build.sh [--preview] UPSTREAM_CHECKOUT OUTPUT_ZIP}" && pwd)"
output_zip=${2:?output ZIP is required}
image_name=dst-admin-luajit-builder:debian12

read_pin() {
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))[sys.argv[2]])' \
    "$pins/source.json" "$1"
}
check_commit() {
  local actual
  actual=$(git -C "$source_dir/$1" rev-parse HEAD)
  if [[ "$actual" != "$(read_pin "$2")" ]]; then
    echo "Unexpected source commit at $1: $actual" >&2
    exit 1
  fi
}
check_commit . commit
check_commit "$jit_dir" luajitCommit
check_commit vcpkg vcpkgCommit
check_commit 3rd/frida-gum-src fridaCommit

apply_patch_once() {
  local checkout=$1 patch=$2
  if git -C "$checkout" apply --reverse --check "$patch" 2>/dev/null; then
    return
  fi
  git -C "$checkout" diff --exit-code --quiet
  git -C "$checkout" apply --check "$patch"
  git -C "$checkout" apply "$patch"
}
apply_patch_once "$source_dir" "$pins/debian12.patch"
apply_patch_once "$source_dir/$jit_dir" "$recipe_dir/luajit-source-date.patch"

frida_version=
frida_sha256=
if [[ "$channel" == preview ]]; then
  frida_version=$(read_pin fridaVersion)
  frida_sha256=$(read_pin fridaDevkitSHA256)
fi

docker build --platform linux/amd64 -t "$image_name" "$recipe_dir"
docker run --rm --platform linux/amd64 \
  -e CI=1 -e GITHUB_ACTIONS=1 \
  -e "SOURCE_DATE_EPOCH=$(read_pin sourceDateEpoch)" \
  -e "JIT_DIR=$jit_dir" -e XDG_CACHE_HOME=/workspace/.linux-cache \
  -e "FRIDA_VERSION=$frida_version" -e "FRIDA_SHA256=$frida_sha256" \
  -e "VCPKG_MAX_CONCURRENCY=${VCPKG_MAX_CONCURRENCY:-4}" \
  -e "CMAKE_BUILD_PARALLEL_LEVEL=${CMAKE_BUILD_PARALLEL_LEVEL:-4}" \
  -e VCPKG_DEFAULT_BINARY_CACHE=/workspace/.vcpkg-bincache \
  -e 'VCPKG_BINARY_SOURCES=clear;files,/workspace/.vcpkg-bincache,readwrite' \
  -v "$source_dir:/workspace" -w /workspace "$image_name" bash -lc '
    set -euo pipefail
    mkdir -p .vcpkg-bincache .linux-cache
    ./vcpkg/bootstrap-vcpkg.sh -disableMetrics
    if [[ -n "$FRIDA_VERSION" ]]; then
      # Use the pinned static devkit. Upstream links its shared wrapper on Debian 12.
      devkit="frida-gum-devkit-$FRIDA_VERSION-linux-x86_64.tar.xz"
      if [[ ! -f ".linux-cache/$devkit" ]]; then
        curl --fail --location --retry 3 --output ".linux-cache/$devkit.part" \
          "https://github.com/frida/frida/releases/download/$FRIDA_VERSION/$devkit"
        mv ".linux-cache/$devkit.part" ".linux-cache/$devkit"
      fi
      echo "$FRIDA_SHA256  .linux-cache/$devkit" | sha256sum --check -
      mkdir -p 3rd/frida-gum-build/input
      tar -xf ".linux-cache/$devkit" -C 3rd/frida-gum-build/input ./frida-gum.h ./libfrida-gum.a
      # Avoid embedding debug sections in both the panel and the Agent.
      cmake --preset ninja-multi-vcpkg -DCMAKE_CXX_FLAGS_RELWITHDEBINFO="-O2 -g0 -DNDEBUG" \
        -DCMAKE_C_FLAGS_RELWITHDEBINFO="-O2 -g0 -DNDEBUG"
    else
      cmake --preset ninja-multi-vcpkg
    fi
    cmake --build builds/ninja-multi-vcpkg --config RelWithDebInfo
    cmake --build builds/ninja-multi-vcpkg --config RelWithDebInfo --target install
    export LUA_BIN="/workspace/builds/ninja-multi-vcpkg/$JIT_DIR/RelWithDebInfo/luajit"
    if [[ "$JIT_DIR" == 3rd/luajit ]]; then
      ctest --preset offline -C RelWithDebInfo --timeout 120
    else
      ctest --test-dir builds/ninja-multi-vcpkg -C RelWithDebInfo \
        --output-on-failure --timeout 60 \
        -E "^(plugin_dedicated_sim_pause|plugin_client_inject_smoke|plugin_client_host_smoke|game_performance_.*|game_mod_throw_abort)$"
    fi
  '
python3 "$recipe_dir/package.py" --channel "$channel" --source "$source_dir" --output "$output_zip"
