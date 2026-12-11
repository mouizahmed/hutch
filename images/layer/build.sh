#!/usr/bin/env bash
# Builds what Hutch adds to images that lack it: terminfo for the terminals people
# attach from.
# usage: images/layer/build.sh <out-dir> [arch]   writes terminfo.tar
set -euo pipefail
out="$(mkdir -p "$1" && cd "$1" && pwd)"
arch="${2:-x86_64}"
platform=$(case $arch in x86_64) echo linux/amd64;; aarch64) echo linux/arm64;; esac)
builder=alpine@sha256:2e0b81d60597f449baa56dc25d355367869d2dca4cd57e866f1e2b52af3eb55f
terms="tmux tmux-256color screen screen-256color xterm xterm-256color xterm-ghostty xterm-kitty wezterm alacritty foot linux vt100 dumb"

docker run --rm --platform "$platform" -v "$out:/out" "$builder" sh -euc "
  apk add -q ncurses-terminfo
  cd /usr/share/terminfo && tar -cf /out/terminfo.tar \$(for t in $terms; do f=\$(echo \$t | cut -c1)/\$t; [ -e \$f ] && echo \$f; done)
  chown $(id -u):$(id -g) /out/terminfo.tar
"
