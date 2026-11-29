# `amdl-vz` — Apple Virtualization.framework Runner for `wrapper-manager`

`amdl-vz` runs the native ARM64 Linux `wrapper-manager` supervising unmodified `x86_64` `wrapper-lite` (via Rosetta 2 for Linux `OCF` `binfmt_misc`) inside a sub-second macOS Apple Silicon micro-VM (`Virtualization.framework`), replacing QEMU with zero external runtime dependencies.

## Layout

- `cmd/amdl-vz/` — macOS ARM64 host runner (`Code-Hex/vz/v3`, requires `com.apple.security.virtualization` entitlement). Bridges host `127.0.0.1:<host-port>` to guest `AF_VSOCK:<guest-port>`, mounts `-accounts-dir` via VirtioFS at `/mnt/accounts`, attaches Rosetta 2 + NAT + VirtioRNG, and shuts down cleanly via guest `POST /shutdown` over `vsock`.
- `cmd/vsock-bridge/` — Static ARM64 Linux guest binary (`CGO_ENABLED=0`, zero external dependencies) forwarding `AF_VSOCK` connections to `127.0.0.1:<guest-port>`.
- `build-guest.sh` — Builds static ARM64 `wrapper-manager` (from `../manager`) + `vsock-bridge`, extracts the Alpine v3.21 ARM64 kernel (`dist/Image`) and minimal Virtio/vsock/binfmt_misc modules, and packs `dist/amdl-vz-initramfs.cpio.gz`.
- `entitlements.plist` — `com.apple.security.virtualization` entitlement for codesigning `dist/amdl-vz`.
- `go.mod` — Isolated from `../manager/go.mod` so `wrapper-manager` remains pure-Go `CGO_ENABLED=0`.

## Build

```sh
cd vz
make all
```

Artifacts are written to `vz/dist/` (gitignored):
- `vz/dist/amdl-vz` (codesigned with `entitlements.plist`)
- `vz/dist/Image` (uncompressed ARM64 Linux kernel)
- `vz/dist/amdl-vz-initramfs.cpio.gz` (guest initramfs with ARM64 `wrapper-manager`, `vsock-bridge`, and `wrapper-lite` payload)

## Run

```sh
./dist/amdl-vz \
  -kernel ./dist/Image \
  -initrd ./dist/amdl-vz-initramfs.cpio.gz \
  -accounts-dir ~/.local/share/amdl/accounts \
  -host-port 12340 \
  -guest-port 12340 \
  -verbose
```

Then talk to `wrapper-manager` on loopback:
- `GET http://127.0.0.1:12340/status`
- `POST http://127.0.0.1:12340/login` (Apple ID + 2FA)
- `POST http://127.0.0.1:12340/logout`
- `GET http://127.0.0.1:12340/token`
- `GET http://127.0.0.1:12340/key` / `/m3u8`
- `POST http://127.0.0.1:12340/shutdown` (flushes accounts and powers off the VM cleanly in <1s)

Stopping `amdl-vz` via `SIGINT`, `SIGTERM`, or closing piped `stdin` also calls guest `POST /shutdown` over `vsock` before falling back to `RequestStop()`.
