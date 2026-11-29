#!/usr/bin/env bash
# Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT
#
# Builds the ARM64 Linux guest assets for amdl-vz into vz/dist/:
#   - dist/Image                     (uncompressed ARM64 Linux kernel)
#   - dist/amdl-vz-initramfs.cpio.gz (Alpine busybox + virtio/vsock/binfmt_misc
#                                     modules + ARM64 wrapper-manager +
#                                     vsock-bridge + x86_64 wrapper-lite payload)
#
# Runs natively on macOS (Apple Silicon) or Linux with no Docker and no
# squashfs tools required: Alpine .apk packages are plain gzipped tarballs.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
DIST_DIR="${DIST_DIR:-$SCRIPT_DIR/dist}"
CACHE_DIR="${CACHE_DIR:-$SCRIPT_DIR/.cache}"

ALPINE_MIRROR="${ALPINE_MIRROR:-https://dl-cdn.alpinelinux.org/alpine/v3.21/main/aarch64}"
PAYLOAD_URL="${PAYLOAD_URL:-https://github.com/AMDL-Web/wrapper/releases/download/lite-8885e67ac96b/wrapper-lite-linux-x86_64.zip}"
PAYLOAD_SHA256="${PAYLOAD_SHA256:-10e16cdce9ee2648e1bfcbd3b8b138737bb90041e7a27e7971830c6a6aefe290}"
BAKE_PAYLOAD="${BAKE_PAYLOAD:-1}"

mkdir -p "$DIST_DIR" "$CACHE_DIR"

sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    sha256sum "$1" | awk '{print $1}'
  fi
}

fetch_alpine_apk() {
  local pkg="$1"
  local existing
  existing="$(find "$CACHE_DIR" -maxdepth 1 -name "${pkg}-*.apk" | sort | tail -n 1 || true)"
  if [ -n "$existing" ] && [ -s "$existing" ]; then
    echo "$existing"
    return 0
  fi
  local index="$CACHE_DIR/APKINDEX.tar.gz"
  if [ ! -s "$index" ]; then
    echo "[build-guest] downloading Alpine v3.21 aarch64 APKINDEX..." >&2
    curl -fsSL "$ALPINE_MIRROR/APKINDEX.tar.gz" -o "$index.tmp"
    mv "$index.tmp" "$index"
  fi
  local ver
  ver="$(tar -xzO -f "$index" APKINDEX | awk -v target="$pkg" '
    /^P:/ { p=substr($0,3) }
    /^V:/ { if (p == target && found == "") { found=substr($0,3) } }
    END { print found }
  ')"
  if [ -z "$ver" ]; then
    echo "[build-guest] ERROR: package $pkg not found in APKINDEX" >&2
    exit 1
  fi
  local fname="${pkg}-${ver}.apk"
  local dest="$CACHE_DIR/$fname"
  echo "[build-guest] downloading $fname..." >&2
  curl -fsSL "$ALPINE_MIRROR/$fname" -o "$dest.tmp"
  mv "$dest.tmp" "$dest"
  echo "$dest"
}

ensure_payload_zip() {
  local dest="$CACHE_DIR/wrapper-lite-linux-x86_64.zip"
  if [ ! -s "$dest" ] && [ -n "${PAYLOAD_ZIP:-}" ] && [ -s "$PAYLOAD_ZIP" ]; then
    cp "$PAYLOAD_ZIP" "$dest"
  fi
  if [ ! -s "$dest" ]; then
    echo "[build-guest] downloading wrapper-lite payload..." >&2
    curl -fsSL "$PAYLOAD_URL" -o "$dest.tmp"
    mv "$dest.tmp" "$dest"
  fi
  local got
  got="$(sha256_file "$dest")"
  if [ "$got" != "$PAYLOAD_SHA256" ]; then
    echo "[build-guest] ERROR: payload sha256 mismatch: got $got, want $PAYLOAD_SHA256" >&2
    exit 1
  fi
  echo "$dest"
}

echo "[build-guest] building static ARM64 wrapper-manager..."
(cd "$REPO_ROOT/manager" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w' -o "$CACHE_DIR/wrapper-manager-arm64" .)

echo "[build-guest] building static ARM64 vsock-bridge..."
(cd "$SCRIPT_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '-s -w' -o "$CACHE_DIR/vsock-bridge-arm64" ./cmd/vsock-bridge)

LINUX_APK="$(fetch_alpine_apk linux-virt)"
BUSYBOX_APK="$(fetch_alpine_apk busybox-static)"
CACERT_APK="$(fetch_alpine_apk ca-certificates-bundle)"

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

echo "[build-guest] extracting Alpine kernel + required modules..."
KERNEL_WORK="$STAGE/kernel-work"
mkdir -p "$KERNEL_WORK"
tar -xzf "$LINUX_APK" -C "$KERNEL_WORK" boot/vmlinuz-virt lib/modules 2>/dev/null || \
  tar -xzf "$LINUX_APK" -C "$KERNEL_WORK" boot/vmlinuz-virt lib/modules

# Uncompress EFI zimg (vmlinuz-virt) -> raw ARM64 Image for Virtualization.framework
python3 - "$KERNEL_WORK/boot/vmlinuz-virt" "$DIST_DIR/Image" <<'PY'
import gzip, io, struct, sys
src, dst = sys.argv[1], sys.argv[2]
data = open(src, "rb").read()
# ARM64 uncompressed Image has "ARM\x64" magic at offset 0x38.
if len(data) > 0x3c and data[0x38:0x3c] == b"ARMd":
    open(dst, "wb").write(data)
    sys.exit(0)
# Linux EFI zboot header: "MZ\x00\x00zimg", uint32 payload_offset, uint32 payload_size
if len(data) > 24 and data[4:8] == b"zimg":
    off, size = struct.unpack_from("<II", data, 8)
    payload = data[off:off + size]
    out = gzip.decompress(payload)
    if len(out) > 0x3c and out[0x38:0x3c] == b"ARMd":
        open(dst, "wb").write(out)
        sys.exit(0)
sys.stderr.write("ERROR: unsupported vmlinuz-virt kernel format\n")
sys.exit(1)
PY

ROOT="$STAGE/root"
mkdir -p "$ROOT/bin" "$ROOT/sbin" "$ROOT/etc/ssl/certs" "$ROOT/lib/modules" \
         "$ROOT/proc" "$ROOT/sys" "$ROOT/dev" "$ROOT/tmp" "$ROOT/work" \
         "$ROOT/mnt/rosetta" "$ROOT/mnt/accounts" "$ROOT/mnt/payload" "$ROOT/mnt/args"

# Busybox static
BB_WORK="$STAGE/bb-work"
mkdir -p "$BB_WORK"
tar -xzf "$BUSYBOX_APK" -C "$BB_WORK" bin/busybox.static 2>/dev/null || \
  tar -xzf "$BUSYBOX_APK" -C "$BB_WORK" bin/busybox.static
cp "$BB_WORK/bin/busybox.static" "$ROOT/bin/busybox"
chmod 755 "$ROOT/bin/busybox"

# Root CA certificates for wrapper-manager outbound HTTPS (amp-api.music.apple.com, etc.)
CA_WORK="$STAGE/ca-work"
mkdir -p "$CA_WORK"
tar -xzf "$CACERT_APK" -C "$CA_WORK" etc/ssl/certs/ca-certificates.crt 2>/dev/null || \
  tar -xzf "$CACERT_APK" -C "$CA_WORK" etc/ssl/certs/ca-certificates.crt
cp "$CA_WORK/etc/ssl/certs/ca-certificates.crt" "$ROOT/etc/ssl/certs/ca-certificates.crt"
ln -sf /etc/ssl/certs/ca-certificates.crt "$ROOT/etc/ssl/cert.pem"

# Minimal kernel modules (virtio-rng, virtiofs, virtio_net, binfmt_misc, vsock)
KVER="$(ls "$KERNEL_WORK/lib/modules" | head -n 1)"
MOD_DST="$ROOT/lib/modules/$KVER"
mkdir -p "$MOD_DST"
for mod in \
  rng-core.ko \
  virtio-rng.ko \
  fuse.ko \
  virtiofs.ko \
  failover.ko \
  net_failover.ko \
  virtio_net.ko \
  af_packet.ko \
  binfmt_misc.ko \
  vsock.ko \
  vmw_vsock_virtio_transport_common.ko \
  vmw_vsock_virtio_transport.ko
do
  found="$(find "$KERNEL_WORK/lib/modules/$KVER" -name "${mod}*" | head -n 1 || true)"
  if [ -z "$found" ]; then
    echo "[build-guest] WARNING: module $mod not found under $KVER" >&2
    continue
  fi
  case "$found" in
    *.gz) gzip -dc "$found" > "$MOD_DST/$mod" ;;
    *)    cp "$found" "$MOD_DST/$mod" ;;
  esac
done

# ARM64 wrapper-manager & vsock-bridge
cp "$CACHE_DIR/wrapper-manager-arm64" "$ROOT/bin/wrapper-manager"
cp "$CACHE_DIR/vsock-bridge-arm64" "$ROOT/bin/vsock-bridge"
chmod 755 "$ROOT/bin/wrapper-manager" "$ROOT/bin/vsock-bridge"

# Optional baked-in x86_64 wrapper-lite payload (default on for single-file distribution)
if [ "$BAKE_PAYLOAD" = "1" ]; then
  PAYLOAD_PATH="$(ensure_payload_zip)"
  echo "[build-guest] unpacking wrapper-lite payload into /opt/wrapper..."
  mkdir -p "$ROOT/opt/wrapper"
  unzip -q "$PAYLOAD_PATH" -d "$ROOT/opt/wrapper"
  chmod 755 "$ROOT/opt/wrapper/wrapper-lite" \
            "$ROOT/opt/wrapper/rootfs/system/bin/linker64" \
            "$ROOT/opt/wrapper/rootfs/system/bin/lite"
fi

# udhcpc script
cat > "$ROOT/etc/udhcpc.script" <<'DHCP'
#!/bin/busybox sh
case "$1" in
  bound|renew)
    ip addr flush dev "$interface" 2>/dev/null || true
    ip addr add "$ip/${mask:-24}" dev "$interface"
    if [ -n "${router:-}" ]; then
      ip route replace default via "${router%% *}" dev "$interface"
    fi
    if [ -n "${dns:-}" ]; then
      : > /etc/resolv.conf
      for d in $dns; do echo "nameserver $d" >> /etc/resolv.conf; done
    fi
    ;;
esac
DHCP
chmod 755 "$ROOT/etc/udhcpc.script"

# Native ARM64 busybox launcher replacing the glibc-linked x86_64 wrapper-lite
# stub so wrapper-manager (-launcher root) spawns unmodified x86_64
# /system/bin/lite inside a private mount+PID namespace chroot under Rosetta 2.
cat > "$ROOT/bin/wrapper-lite-vz" <<'LAUNCHER'
#!/bin/busybox sh
set -eu
BASE_DIR="data"
prev=""
for arg in "$@"; do
  if [ "$prev" = "--base-dir" ]; then
    BASE_DIR="$arg"
    prev=""
  else
    prev="$arg"
  fi
done
exec /bin/busybox unshare -m -p -f /bin/busybox sh -eu -c '
  base="$1"; shift
  mount --make-rprivate / 2>/dev/null || true
  mkdir -p ./rootfs/dev ./rootfs/proc ./rootfs/etc "./rootfs/${base}/mpl_db"
  : > ./rootfs/dev/urandom
  mount --bind /dev/urandom ./rootfs/dev/urandom
  if [ -f /etc/resolv.conf ]; then
    : > ./rootfs/etc/resolv.conf
    mount --bind /etc/resolv.conf ./rootfs/etc/resolv.conf
  fi
  mount -t proc proc ./rootfs/proc
  chmod 755 ./rootfs/system/bin/linker64 ./rootfs/system/bin/lite
  exec chroot ./rootfs /system/bin/lite "$@"
' wrapper-lite "$BASE_DIR" "$@"
LAUNCHER
chmod 755 "$ROOT/bin/wrapper-lite-vz"

# Guest /init
cat > "$ROOT/init" <<'INIT'
#!/bin/busybox sh
/bin/busybox --install -s /bin
export PATH=/bin:/sbin:/usr/bin:/usr/sbin

log() { echo "[init] $*"; }

poweroff_now() {
  sync
  poweroff -f
  while :; do sleep 60; done
}

mkdir -p /proc /sys /dev /dev/pts /tmp /work /etc /mnt/rosetta /mnt/accounts /mnt/payload /mnt/args
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mount -t devpts devpts /dev/pts 2>/dev/null || true
mount -t tmpfs tmpfs /tmp
hostname wrapper-manager

GUEST_PORT=12340
USE_ROSETTA=0
USE_ACCOUNTS=0
USE_PAYLOAD=0
USE_ARGS=0
for tok in $(cat /proc/cmdline); do
  case "$tok" in
    amdl_guest_port=*) GUEST_PORT="${tok#amdl_guest_port=}" ;;
    amdl_rosetta=1)    USE_ROSETTA=1 ;;
    amdl_accounts=1)   USE_ACCOUNTS=1 ;;
    amdl_payload=1)    USE_PAYLOAD=1 ;;
    amdl_args=1)       USE_ARGS=1 ;;
  esac
done

KVER="$(uname -r)"
MODDIR="/lib/modules/$KVER"
for mod in \
  rng-core.ko \
  virtio-rng.ko \
  fuse.ko \
  virtiofs.ko \
  failover.ko \
  net_failover.ko \
  virtio_net.ko \
  af_packet.ko \
  binfmt_misc.ko \
  vsock.ko \
  vmw_vsock_virtio_transport_common.ko \
  vmw_vsock_virtio_transport.ko
do
  if [ -f "$MODDIR/$mod" ]; then
    insmod "$MODDIR/$mod" 2>&1 || log "insmod $mod failed"
  fi
done

ip link set lo up
i=0
while [ ! -e /sys/class/net/eth0 ] && [ "$i" -lt 20 ]; do
  usleep 50000 2>/dev/null || sleep 1
  i=$((i + 1))
done
ip link set eth0 up 2>/dev/null || true
udhcpc -i eth0 -n -q -t 5 -T 1 -s /etc/udhcpc.script 2>&1 || log "udhcpc did not obtain lease"

# Register Rosetta 2 (OCF flags preserve interpreter fd across wrapper-lite chroot)
if [ "$USE_ROSETTA" = "1" ]; then
  mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc 2>&1 || log "binfmt_misc mount failed"
  mount -t virtiofs rosetta /mnt/rosetta 2>&1 || log "rosetta virtiofs mount failed"
  if [ -x /mnt/rosetta/rosetta ]; then
    printf '%s\n' ':rosetta:M::\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00:\xff\xff\xff\xff\xff\xfe\xfe\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff:/mnt/rosetta/rosetta:OCF' > /proc/sys/fs/binfmt_misc/register
  else
    log "WARNING: /mnt/rosetta/rosetta missing"
  fi
fi

# Stage wrapper-lite payload on tmpfs so chroot/dev/urandom mounts never touch host VirtioFS
mkdir -p /tmp/wrapper
if [ "$USE_PAYLOAD" = "1" ]; then
  mount -t virtiofs payload /mnt/payload 2>&1 || log "payload virtiofs mount failed"
  cp -a /mnt/payload/. /tmp/wrapper/
elif [ -d /opt/wrapper ]; then
  cp -a /opt/wrapper/. /tmp/wrapper/
else
  log "ERROR: no wrapper-lite payload available (neither baked nor -payload-dir)"
  poweroff_now
fi
cp /bin/wrapper-lite-vz /tmp/wrapper/wrapper-lite
chmod 755 /tmp/wrapper/wrapper-lite /tmp/wrapper/rootfs/system/bin/linker64 /tmp/wrapper/rootfs/system/bin/lite 2>/dev/null || true
mkdir -p /tmp/wrapper/rootfs/dev /tmp/wrapper/rootfs/proc /tmp/wrapper/rootfs/data/instances

# Wire /work/data so instances.json and instances/ persist on VirtioFS /mnt/accounts
# while wrapper-lite rootfs stays on fast RAM tmpfs.
if [ "$USE_ACCOUNTS" = "1" ]; then
  mount -t virtiofs accounts /mnt/accounts 2>&1 || { log "accounts virtiofs mount failed"; poweroff_now; }
  mkdir -p /mnt/accounts/instances /mnt/accounts/wrapper
  ln -s /mnt/accounts /work/data
  mount --bind /tmp/wrapper /mnt/accounts/wrapper
  mount --bind /mnt/accounts/instances /mnt/accounts/wrapper/rootfs/data/instances
else
  mkdir -p /work/data
  ln -s /tmp/wrapper /work/data/wrapper
fi

EXTRA_ARGS=""
if [ "$USE_ARGS" = "1" ]; then
  if mount -t virtiofs args /mnt/args 2>&1; then
    if [ -f /mnt/args/api-key ]; then
      API_KEY="$(cat /mnt/args/api-key)"
      export API_KEY
    fi
    if [ -f /mnt/args/manager-args ]; then
      EXTRA_ARGS="$(cat /mnt/args/manager-args)"
    fi
  fi
fi

/bin/vsock-bridge -vsock-port "$GUEST_PORT" -target "127.0.0.1:$GUEST_PORT" &
BRIDGE_PID=$!

cd /work || poweroff_now
log "starting wrapper-manager on 127.0.0.1:$GUEST_PORT (launcher=root guest=1)"
# shellcheck disable=SC2086
WRAPPER_MANAGER_GUEST=1 /bin/wrapper-manager -host 127.0.0.1 -port "$GUEST_PORT" -launcher root $EXTRA_ARGS &
MGR_PID=$!

cleanup_and_poweroff() {
  kill -TERM "$MGR_PID" 2>/dev/null || true
  wait "$MGR_PID" 2>/dev/null || true
  kill "$BRIDGE_PID" 2>/dev/null || true
  cd /
  if [ "$USE_ACCOUNTS" = "1" ]; then
    umount /mnt/accounts/wrapper/rootfs/data/instances 2>/dev/null || true
    umount /mnt/accounts/wrapper 2>/dev/null || true
    rmdir /mnt/accounts/wrapper 2>/dev/null || true
    sync
    umount /mnt/accounts 2>/dev/null || true
  fi
  poweroff_now
}

trap 'cleanup_and_poweroff' INT TERM PWR

wait "$MGR_PID"
STATUS=$?
log "wrapper-manager exited with status $STATUS, syncing and powering off"
kill "$BRIDGE_PID" 2>/dev/null || true
cd /
if [ "$USE_ACCOUNTS" = "1" ]; then
  umount /mnt/accounts/wrapper/rootfs/data/instances 2>/dev/null || true
  umount /mnt/accounts/wrapper 2>/dev/null || true
  rmdir /mnt/accounts/wrapper 2>/dev/null || true
  sync
  umount /mnt/accounts 2>/dev/null || true
fi
poweroff_now
INIT
chmod 755 "$ROOT/init"

echo "[build-guest] packing $DIST_DIR/amdl-vz-initramfs.cpio.gz..."
(cd "$ROOT" && find . -mindepth 1 | LC_ALL=C sort | cpio -o -H newc --quiet) | gzip -1 > "$DIST_DIR/amdl-vz-initramfs.cpio.gz.tmp"
mv "$DIST_DIR/amdl-vz-initramfs.cpio.gz.tmp" "$DIST_DIR/amdl-vz-initramfs.cpio.gz"

echo "[build-guest] done:"
ls -lh "$DIST_DIR/Image" "$DIST_DIR/amdl-vz-initramfs.cpio.gz"
