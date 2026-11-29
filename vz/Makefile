# Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

DIST ?= dist
SIGN_IDENTITY ?= -

.PHONY: all host guest clean

all: host guest

host:
	@mkdir -p $(DIST)
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags '-s -w' -o $(DIST)/amdl-vz ./cmd/amdl-vz
	codesign --force --sign "$(SIGN_IDENTITY)" --entitlements entitlements.plist $(DIST)/amdl-vz

guest:
	./build-guest.sh

clean:
	rm -rf $(DIST)
