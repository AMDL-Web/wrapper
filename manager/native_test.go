// Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrepareNativeAccountDir(t *testing.T) {
	origGOOS := nativeHostGOOS
	nativeHostGOOS = "darwin"
	defer func() { nativeHostGOOS = origGOOS }()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ANDROID_ID"), []byte("a1b2c3d4e5f60718\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mpl := filepath.Join(dir, "mpl_db")
	if err := os.MkdirAll(mpl, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mpl, "library.sqlitedb"), []byte("db-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := prepareNativeAccountDir(dir); err != nil {
		t.Fatal(err)
	}
	gotID, err := os.ReadFile(filepath.Join(dir, "device-id"))
	if err != nil {
		t.Fatalf("device-id not created: %v", err)
	}
	if string(gotID) != "a1b2c3d4e5f60718" {
		t.Fatalf("device-id = %q, want a1b2c3d4e5f60718", string(gotID))
	}
	gotDB, err := os.ReadFile(filepath.Join(dir, "library.sqlitedb"))
	if err != nil {
		t.Fatalf("flattened sqlite not created: %v", err)
	}
	if string(gotDB) != "db-bytes" {
		t.Fatalf("flattened sqlite = %q, want db-bytes", string(gotDB))
	}
}

func TestParseFlagsNativeAndDataDir(t *testing.T) {
	var buf bytes.Buffer
	if _, err := parseFlags([]string{"-launcher", "native"}, &buf); err == nil {
		t.Fatal("expected error when -native-runtime is missing")
	}
	cfg, err := parseFlags([]string{"-launcher", "native", "-native-runtime", "/tmp/rt", "-data-dir", "/tmp/acc"}, &buf)
	if err != nil {
		t.Fatalf("parseFlags failed: %v", err)
	}
	if cfg.launcher != "native" || cfg.nativeRuntime != "/tmp/rt" || cfg.dataDirFlag != "/tmp/acc" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestNativeLauncherEndToEnd(t *testing.T) {
	origGOOS := nativeHostGOOS
	nativeHostGOOS = "darwin"
	defer func() { nativeHostGOOS = origGOOS }()

	dataDir := t.TempDir()
	runtimeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(runtimeDir, "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(runtimeDir, "native-lite-server")
	body := fmt.Sprintf("#!/bin/sh\nexec env FAKE_NATIVE_LITE=1 %q \"$@\"\n", os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed an existing account to test serve + capabilities + /decrypt-sample + /check.
	id := instanceID("seed@example.com")
	accDir := filepath.Join(dataDir, "instances", id)
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accDir, "ANDROID_ID"), []byte("1122334455667788\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRegistry(filepath.Join(dataDir, "instances.json"), []regEntry{{ID: id, Name: "seed@example.com"}}); err != nil {
		t.Fatal(err)
	}

	m := newManager(config{
		launcher:      "native",
		nativeRuntime: runtimeDir,
		dataDir:       dataDir,
	}, log.New(io.Discard, "", 0))
	m.readyTimeout = 10 * time.Second
	m.pollEvery = 50 * time.Millisecond
	m.restartMin = 100 * time.Millisecond
	m.boot()
	defer m.stopAll(2 * time.Second)

	srv := httptest.NewServer(m.mainServer().Handler)
	defer srv.Close()

	// Wait for seeded account to come up.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(srv.URL + "/status")
		if err == nil {
			var st struct {
				Code int `json:"code"`
				Data struct {
					Ready        bool          `json:"ready"`
					Regions      []string      `json:"regions"`
					Capabilities *capabilities `json:"capabilities"`
					Instances    []struct {
						ID           string        `json:"id"`
						Ready        bool          `json:"ready"`
						Capabilities *capabilities `json:"capabilities"`
					} `json:"instances"`
				} `json:"data"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&st)
			resp.Body.Close()
			if st.Code == 0 && st.Data.Ready && len(st.Data.Instances) == 1 && st.Data.Instances[0].Ready {
				if st.Data.Capabilities == nil || st.Data.Capabilities.Key || !st.Data.Capabilities.DecryptSample {
					t.Fatalf("unexpected capabilities: %+v", st.Data.Capabilities)
				}
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify POST /decrypt-sample forwards to native-lite-server.
	decReq := `{"adamId":"0","uri":"skd://itunes.apple.com/P000000000/s1/e1","sample":"AAAAAAAAAAAAAAAAAAAAAA=="}`
	resp, err := http.Post(srv.URL+"/decrypt-sample", "application/json", strings.NewReader(decReq))
	if err != nil {
		t.Fatal(err)
	}
	var decEnv struct {
		Code int `json:"code"`
		Data struct {
			Sample string `json:"sample"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&decEnv)
	resp.Body.Close()
	if decEnv.Code != 0 || decEnv.Data.Sample != "REVDUllQVEVEX1NBTVBMRQ==" {
		t.Fatalf("unexpected /decrypt-sample response: %+v", decEnv)
	}

	// Verify POST /check uses /decrypt-sample fallback when key=false.
	chkResp, err := http.Post(srv.URL+"/check", "application/json", strings.NewReader(fmt.Sprintf(`{"id":%q}`, id)))
	if err != nil {
		t.Fatal(err)
	}
	var chkEnv struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(chkResp.Body).Decode(&chkEnv)
	chkResp.Body.Close()
	if chkEnv.Code != 0 {
		t.Fatalf("expected /check to succeed via /decrypt-sample fallback, got code %d", chkEnv.Code)
	}

	// Verify darwin stdin-JSON --authenticate login with 2FA.
	loginResp, err := http.Post(srv.URL+"/login", "application/json", strings.NewReader(`{"username":"2fa-user@example.com","password":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginEnv struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginEnv)
	loginResp.Body.Close()
	if loginEnv.Code != 2 {
		t.Fatalf("expected 2FA prompt code=2, got %d", loginEnv.Code)
	}

	codeResp, err := http.Post(srv.URL+"/login", "application/json", strings.NewReader(`{"username":"2fa-user@example.com","password":"secret","code":"123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	var codeEnv struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(codeResp.Body).Decode(&codeEnv)
	codeResp.Body.Close()
	if codeEnv.Code != 0 {
		t.Fatalf("expected login completion code=0, got %d", codeEnv.Code)
	}
}

func TestNativeLauncherLinuxEndToEnd(t *testing.T) {
	origGOOS := nativeHostGOOS
	nativeHostGOOS = "linux"
	defer func() { nativeHostGOOS = origGOOS }()

	dataDir := t.TempDir()
	runtimeDir := t.TempDir()
	script := filepath.Join(runtimeDir, "native-lite-server")
	body := fmt.Sprintf("#!/bin/sh\nexec env FAKE_NATIVE_LITE_LINUX=1 %q \"$@\"\n", os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	id := instanceID("linux-seed@example.com")
	accDir := filepath.Join(dataDir, "instances", id)
	if err := os.MkdirAll(accDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(accDir, "ANDROID_ID"), []byte("a1b2c3d4e5f60718\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRegistry(filepath.Join(dataDir, "instances.json"), []regEntry{{ID: id, Name: "linux-seed@example.com"}}); err != nil {
		t.Fatal(err)
	}

	m := newManager(config{
		launcher:      "native",
		nativeRuntime: runtimeDir,
		dataDir:       dataDir,
	}, log.New(io.Discard, "", 0))
	m.readyTimeout = 10 * time.Second
	m.pollEvery = 50 * time.Millisecond
	m.restartMin = 100 * time.Millisecond
	m.boot()
	defer m.stopAll(2 * time.Second)

	srv := httptest.NewServer(m.mainServer().Handler)
	defer srv.Close()

	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := http.Get(srv.URL + "/status")
		if err == nil {
			var st struct {
				Code int `json:"code"`
				Data struct {
					Ready        bool          `json:"ready"`
					KeyEpoch     uint64        `json:"keyEpoch"`
					Capabilities *capabilities `json:"capabilities"`
					Instances    []struct {
						ID    string `json:"id"`
						Ready bool   `json:"ready"`
					} `json:"instances"`
				} `json:"data"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&st)
			resp.Body.Close()
			if st.Code == 0 && st.Data.Ready && len(st.Data.Instances) == 1 && st.Data.Instances[0].Ready {
				if st.Data.Capabilities == nil || !st.Data.Capabilities.Key || !st.Data.Capabilities.DecryptSample {
					t.Fatalf("unexpected Linux capabilities: %+v", st.Data.Capabilities)
				}
				if st.Data.KeyEpoch != 1 {
					t.Fatalf("keyEpoch = %d, want 1", st.Data.KeyEpoch)
				}
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("seeded Linux native account did not become ready")
	}

	// Verify Linux --login + --code-from-file 2FA flow.
	loginResp, err := http.Post(srv.URL+"/login", "application/json", strings.NewReader(`{"username":"linux-2fa@example.com","password":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	var loginEnv struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginEnv)
	loginResp.Body.Close()
	if loginEnv.Code != 2 {
		t.Fatalf("expected 2FA prompt code=2, got %d", loginEnv.Code)
	}

	codeResp, err := http.Post(srv.URL+"/login", "application/json", strings.NewReader(`{"username":"linux-2fa@example.com","password":"secret","code":"654321"}`))
	if err != nil {
		t.Fatal(err)
	}
	var codeEnv struct {
		Code int `json:"code"`
	}
	_ = json.NewDecoder(codeResp.Body).Decode(&codeEnv)
	codeResp.Body.Close()
	if codeEnv.Code != 0 {
		t.Fatalf("expected Linux login completion code=0, got %d", codeEnv.Code)
	}
}

func fakeNativeLite(args []string) int {
	opts := map[string]string{}
	var mode string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--serve", "--authenticate":
			mode = args[i]
		default:
			if i+1 < len(args) && strings.HasPrefix(args[i], "--") {
				opts[strings.TrimPrefix(args[i], "--")] = args[i+1]
				i++
			}
		}
	}
	dir := opts["base-dir"]
	if mode == "--authenticate" {
		sc := bufio.NewScanner(os.Stdin)
		if !sc.Scan() {
			return 1
		}
		var creds struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if json.Unmarshal(sc.Bytes(), &creds) != nil || creds.Username == "" {
			return 1
		}
		if strings.Contains(creds.Username, "2fa") {
			fmt.Println(`{"event":"twoFactorRequired","challenge":1,"timeoutSeconds":180}`)
			codePath := opts["code-from-file"]
			if codePath == "" {
				codePath = filepath.Join(dir, "2fa.txt")
			}
			code := ""
			for range 200 {
				if raw, err := os.ReadFile(codePath); err == nil {
					code = strings.TrimSpace(string(raw))
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if code != "123456" {
				return 1
			}
		}
		_ = os.WriteFile(filepath.Join(dir, "STOREFRONT_ID"), []byte("us"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "MUSIC_TOKEN"), []byte("tok-"+creds.Username), 0o600)
		return 0
	}
	if mode == "--serve" {
		port := opts["port"]
		mux := http.NewServeMux()
		mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"regions":["us"],"name":"","keyEpoch":3,"capabilities":{"key":false,"decryptSample":true}}}`))
		})
		mux.HandleFunc("/decrypt-sample", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"adamId":"0","keyUri":"skd://itunes.apple.com/P000000000/s1/e1","decryptedBytes":16,"sample":"REVDUllQVEVEX1NBTVBMRQ=="}}`))
		})
		_ = http.ListenAndServe("127.0.0.1:"+port, mux)
		return 0
	}
	return 2
}

func fakeNativeLiteLinux(args []string) int {
	opts := map[string]string{}
	codeFromFile := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--code-from-file" {
			codeFromFile = true
			continue
		}
		if i+1 < len(args) && strings.HasPrefix(args[i], "--") {
			opts[strings.TrimPrefix(args[i], "--")] = args[i+1]
			i++
		}
	}
	dir := opts["base-dir"]
	if login := opts["login"]; login != "" {
		user, _, ok := strings.Cut(login, ":")
		if !ok || user == "" || !codeFromFile {
			return 2
		}
		if strings.Contains(user, "2fa") {
			codePath := filepath.Join(dir, "2fa.txt")
			fmt.Fprintf(os.Stderr, "[!] Enter your 2FA code into %s\n", codePath)
			code := ""
			for range 200 {
				if raw, err := os.ReadFile(codePath); err == nil {
					code = strings.TrimSpace(string(raw))
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if code != "654321" {
				return 1
			}
		}
		_ = os.WriteFile(filepath.Join(dir, "STOREFRONT_ID"), []byte("jp"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "MUSIC_TOKEN"), []byte("tok-"+user), 0o600)
		return 0
	}
	port := opts["port"]
	if port == "" || opts["runtime-dir"] == "" || dir == "" {
		return 2
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"regions":["jp"],"name":"linux-seed@example.com","keyEpoch":1,"capabilities":{"key":true,"decryptSample":true},"nativeInit":"ok"}}`))
	})
	_ = http.ListenAndServe("127.0.0.1:"+port, mux)
	return 0
}

func TestWindowsNativeCommandsAndBudgets(t *testing.T) {
	origGOOS := nativeHostGOOS
	nativeHostGOOS = "windows"
	defer func() { nativeHostGOOS = origGOOS }()

	dir := t.TempDir()
	exe := filepath.Join(dir, "native-lite-server.exe")
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := nativeServerBinary(dir); got != exe {
		t.Fatalf("nativeServerBinary = %q, want %q", got, exe)
	}
	args, env := nativeServeCommand(dir, `C:\acc\1`, 12345, "http://127.0.0.1:7890")
	if len(env) != 0 {
		t.Fatalf("unexpected env: %v", env)
	}
	wantServe := []string{"--runtime-dir", dir, "--base-dir", `C:\acc\1`, "--host", "127.0.0.1", "--port", "12345", "--log-level", "info", "--proxy", "http://127.0.0.1:7890"}
	if strings.Join(args, " ") != strings.Join(wantServe, " ") {
		t.Fatalf("nativeServeCommand = %v, want %v", args, wantServe)
	}
	largs, _, jsonStdin := nativeLoginCommand(dir, `C:\acc\1`, "u@x.com", "pw", "")
	if jsonStdin {
		t.Fatal("windows nativeLoginCommand should not use jsonStdin")
	}
	wantLogin := []string{"--runtime-dir", dir, "--login", "u@x.com:pw", "--code-from-file", "--base-dir", `C:\acc\1`}
	if strings.Join(largs, " ") != strings.Join(wantLogin, " ") {
		t.Fatalf("nativeLoginCommand = %v, want %v", largs, wantLogin)
	}

	if got := nativeMaxHandles(); got != 500000 {
		t.Fatalf("default windows nativeMaxHandles = %d, want 500000", got)
	}
	if got := nativeMaxRSSKB(); got != 1536*1024 {
		t.Fatalf("default windows nativeMaxRSSKB = %d, want %d", got, 1536*1024)
	}
	t.Setenv("WRAPPER_MANAGER_MAX_HANDLES", "1234")
	t.Setenv("WRAPPER_MANAGER_MAX_RSS_MB", "512")
	if got := nativeMaxHandles(); got != 1234 {
		t.Fatalf("override nativeMaxHandles = %d, want 1234", got)
	}
	if got := nativeMaxRSSKB(); got != 512*1024 {
		t.Fatalf("override nativeMaxRSSKB = %d, want %d", got, 512*1024)
	}
}

func TestNativeStatsBudgetRecycleAndEpochRefresh(t *testing.T) {
	t.Setenv("WRAPPER_MANAGER_MAX_HANDLES", "100")

	var epochVal = 1
	epochSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"regions":["us"],"name":"","keyEpoch":%d,"capabilities":{"key":true,"decryptSample":true}}}`, epochVal)
	}))
	defer epochSrv.Close()
	var port int
	_, _ = fmt.Sscanf(strings.TrimPrefix(epochSrv.URL, "http://127.0.0.1:"), "%d", &port)

	m := newManager(config{launcher: "native", nativeRuntime: t.TempDir(), dataDir: t.TempDir()}, log.New(io.Discard, "", 0))
	a := newAccount(instanceID("epoch@example.com"), "epoch@example.com")
	p, err := startProcess("sh", t.TempDir(), []string{"-c", "sleep 30"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer p.kill()

	m.mu.Lock()
	a.proc, a.port, a.region, a.keyEpoch = p, port, "us", 1
	m.accounts = append(m.accounts, a)
	m.ready = true
	m.mu.Unlock()

	epochVal = 4
	srv := httptest.NewServer(m.mainServer().Handler)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Data struct {
			KeyEpoch uint64 `json:"keyEpoch"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Data.KeyEpoch != 4 {
		t.Fatalf("refreshed keyEpoch = %d, want 4", st.Data.KeyEpoch)
	}

	// Trigger handle-budget recycle via [stats] log line.
	watch := &sessionWatch{m: m, a: a}
	watch.setProcess(p)
	watch.see("[stats] rss_kb=250000 threads=18 handles=150 key_ctx=1 kd_epoch=1")
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("expected process to be recycled after exceeding handle budget")
	}
	if !p.budgetRecycled() {
		t.Fatal("expected budgetRecycled() to be true")
	}
}
