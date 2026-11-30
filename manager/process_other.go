// Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

//go:build !unix && !windows

package main

import "os/exec"

// The manager runs wrapper-lite, which needs Linux, or native-lite on Windows/macOS;
// these keep the package building on other platforms.

func ownGroup(*exec.Cmd) {}

func attachGroup(*exec.Cmd) func(bool) { return nil }

func signalGroup(cmd *exec.Cmd, _ bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func syncDisks() {}

func syncDir(string) error { return nil }
