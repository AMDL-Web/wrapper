// Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// nativeHostGOOS is overridden in tests to exercise platform-specific native
// server invocation contracts.
var nativeHostGOOS = runtime.GOOS

// capabilities mirrors native-lite's GET /status data.capabilities block.
type capabilities struct {
	Key           bool `json:"key"`
	DecryptSample bool `json:"decryptSample"`
}

// nativeServerBinary locates the host native-lite-server executable inside
// runtimeDir (handling Windows .exe naming).
func nativeServerBinary(runtimeDir string) string {
	candidates := []string{"native-lite-server"}
	if nativeHostGOOS == "windows" {
		candidates = []string{"native-lite-server.exe", "native-lite-server"}
	}
	for _, name := range candidates {
		p := filepath.Join(runtimeDir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return filepath.Join(runtimeDir, candidates[0])
}

// nativeRuntimeLibDir returns the directory holding the Android guest libraries
// inside runtimeDir. Packaged macOS bundles keep them under runtime/; Linux and
// Windows layouts keep them at runtimeDir itself.
func nativeRuntimeLibDir(runtimeDir string) string {
	sub := filepath.Join(runtimeDir, "runtime")
	if st, err := os.Stat(sub); err == nil && st.IsDir() {
		return sub
	}
	return runtimeDir
}

// prepareNativeAccountDir ensures dir exists and reconciles session layout
// differences between wrapper-lite (amdl-vz / Linux / Windows) and macOS
// native-lite (device-id + flattened mpl_db sqlite files) so accounts migrate
// cleanly without signing in again.
func prepareNativeAccountDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Sync ANDROID_ID <-> device-id in either direction when one is missing.
	androidIDPath := filepath.Join(dir, "ANDROID_ID")
	deviceIDPath := filepath.Join(dir, "device-id")
	hasAndroid := fileExists(androidIDPath)
	hasDevice := fileExists(deviceIDPath)
	switch {
	case hasAndroid && !hasDevice:
		if raw, err := os.ReadFile(androidIDPath); err == nil {
			if id := strings.TrimSpace(string(raw)); id != "" {
				_ = os.WriteFile(deviceIDPath, []byte(id), 0o600)
			}
		}
	case hasDevice && !hasAndroid:
		if raw, err := os.ReadFile(deviceIDPath); err == nil {
			if id := strings.TrimSpace(string(raw)); id != "" {
				_ = os.WriteFile(androidIDPath, []byte(id+"\n"), 0o600)
			}
		}
	}
	// macOS native-lite reads mpl_db/*.sqlitedb* flattened in the session root.
	if nativeHostGOOS == "darwin" {
		mplDir := filepath.Join(dir, "mpl_db")
		entries, err := os.ReadDir(mplDir)
		if err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.Contains(ent.Name(), ".sqlitedb") {
					continue
				}
				src := filepath.Join(mplDir, ent.Name())
				dst := filepath.Join(dir, ent.Name())
				srcInfo, serr := os.Stat(src)
				if serr != nil || !srcInfo.Mode().IsRegular() {
					continue
				}
				dstInfo, derr := os.Stat(dst)
				if derr == nil && !srcInfo.ModTime().After(dstInfo.ModTime()) {
					continue
				}
				_ = copyPrivateFile(src, dst)
			}
		}
	}
	return nil
}

func copyPrivateFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// nativeServeCommand returns the argv and extra env entries for starting a
// per-account native-lite-server in serving mode.
func nativeServeCommand(runtimeDir, accountDir string, port int, proxy string) (args []string, env []string) {
	if nativeHostGOOS == "darwin" {
		args = []string{"--serve", accountDir, strconv.Itoa(port)}
		env = append(env, "NATIVE_LITE_RUNTIME_DIR="+nativeRuntimeLibDir(runtimeDir))
		if proxy != "" {
			env = append(env, "all_proxy="+proxy, "ALL_PROXY="+proxy)
		}
		return args, env
	}
	args = []string{
		"--runtime-dir", runtimeDir,
		"--base-dir", accountDir,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--log-level", "info",
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	return args, env
}

// nativeLoginCommand returns the argv, extra env, and whether the login child
// uses macOS core_loader's stdin-JSON --authenticate protocol.
func nativeLoginCommand(runtimeDir, accountDir, username, password, proxy string) (args []string, env []string, jsonStdin bool) {
	if nativeHostGOOS == "darwin" {
		args = []string{"--authenticate", accountDir}
		env = append(env, "NATIVE_LITE_RUNTIME_DIR="+nativeRuntimeLibDir(runtimeDir))
		if proxy != "" {
			env = append(env, "all_proxy="+proxy, "ALL_PROXY="+proxy)
		}
		return args, env, true
	}
	args = []string{
		"--runtime-dir", runtimeDir,
		"--login", username + ":" + password,
		"--code-from-file",
		"--base-dir", accountDir,
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	return args, env, false
}

// parseDarwinAuthTwoFactor checks if line is a JSON event from macOS
// native_auth requesting a 2FA code, returning (challenge, true) when it is.
func parseDarwinAuthTwoFactor(line string) (int, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return 0, false
	}
	var ev struct {
		Event     string `json:"event"`
		Challenge int    `json:"challenge"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil || ev.Event != "twoFactorRequired" {
		return 0, false
	}
	if ev.Challenge <= 0 {
		ev.Challenge = 1
	}
	return ev.Challenge, true
}

func formatDarwinAuthCredentials(username, password string) ([]byte, error) {
	raw, err := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{Username: username, Password: password})
	if err != nil {
		return nil, fmt.Errorf("encode credentials: %w", err)
	}
	return append(raw, '\n'), nil
}

func formatDarwinAuthVerifyCode(challenge int, code string) ([]byte, error) {
	if challenge <= 0 {
		challenge = 1
	}
	raw, err := json.Marshal(struct {
		Method    string `json:"method"`
		Challenge int    `json:"challenge"`
		Code      string `json:"code"`
	}{Method: "verify-code", Challenge: challenge, Code: strings.TrimSpace(code)})
	if err != nil {
		return nil, fmt.Errorf("encode 2fa code: %w", err)
	}
	return append(raw, '\n'), nil
}
