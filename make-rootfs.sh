#!/usr/bin/env bash
# Build ./rootfs, the root filesystem tiny-docker swaps in for the container.
# It is one program, busybox (a single static binary that implements sh, ls,
# cat, ps and a few hundred more commands), plus empty folders. Alpine Linux's
# whole userland is built the same way. Run as root on Ubuntu or Debian.
set -euo pipefail
cd "$(dirname "$0")"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

(cd "$WORK" && apt-get download busybox-static >/dev/null 2>&1 && dpkg-deb -x busybox-static_*.deb pkg)

rm -rf rootfs
mkdir -p rootfs/bin rootfs/proc rootfs/etc rootfs/tmp rootfs/root rootfs/dev rootfs/sys
cp "$WORK/pkg/usr/bin/busybox" rootfs/bin/busybox
# One symlink per command, e.g. rootfs/bin/ls -> busybox.
(cd rootfs/bin && ./busybox --list | while read -r cmd; do [ "$cmd" = busybox ] || ln -sf busybox "$cmd"; done)
echo "built $(pwd)/rootfs ($(du -sh rootfs | cut -f1), $(ls rootfs/bin | wc -l) commands)"
