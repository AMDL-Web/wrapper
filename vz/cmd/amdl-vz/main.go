// Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

//go:build darwin && arm64

// Command amdl-vz boots a lightweight ARM64 Linux VM on macOS Apple Silicon
// using Apple's Virtualization.framework + Rosetta 2 for Linux, running
// wrapper-manager + wrapper-lite behind a loopback-only vsock TCP bridge.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Code-Hex/vz/v3"
)

func resolveAsset(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	if _, err := os.Stat(p); err == nil {
		return filepath.Abs(p)
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), p)
		if _, err := os.Stat(cand); err == nil {
			return filepath.Abs(cand)
		}
	}
	return filepath.Abs(p)
}

func main() {
	kernelPath := flag.String("kernel", "Image", "uncompressed ARM64 Linux kernel Image")
	initrdPath := flag.String("initrd", "amdl-vz-initramfs.cpio.gz", "initramfs cpio.gz")
	accountsDir := flag.String("accounts-dir", "", "host directory mounted RW at /mnt/accounts for persistent wrapper-manager accounts")
	payloadDir := flag.String("payload-dir", "", "optional host directory mounted RO at /mnt/payload for external wrapper-lite payload")
	argsFile := flag.String("args-file", "", "optional non-secret wrapper-manager arguments file mounted RO at /mnt/args/manager-args")
	apiKeyFlag := flag.String("api-key", "", "optional API_KEY for wrapper-manager (or set AMDL_VZ_API_KEY env; passed via 0600 VirtioFS file, never kernel cmdline)")
	hostPort := flag.Int("host-port", 12340, "host loopback TCP port (127.0.0.1:<host-port>; 0 picks an ephemeral port)")
	guestPort := flag.Int("guest-port", 12340, "guest vsock and wrapper-manager loopback port")
	memoryMB := flag.Int("memory", 512, "VM memory in MiB")
	cpus := flag.Int("cpus", 2, "VM vCPU count")
	rosetta := flag.Bool("rosetta", true, "attach Rosetta 2 for Linux VirtioFS share ('rosetta')")
	verbose := flag.Bool("verbose", false, "stream guest console logs to stderr")
	flag.Parse()

	if *memoryMB < 256 {
		log.Fatalf("memory must be >= 256 MiB")
	}
	if *cpus < 1 {
		log.Fatalf("cpus must be >= 1")
	}
	if *hostPort < 0 || *hostPort > 65535 || *guestPort <= 0 || *guestPort > 65535 {
		log.Fatalf("invalid host-port/guest-port")
	}

	apiKey := strings.TrimSpace(*apiKeyFlag)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("AMDL_VZ_API_KEY"))
	}

	absKernel, err := resolveAsset(*kernelPath)
	if err != nil {
		log.Fatalf("resolve kernel: %v", err)
	}
	absInitrd, err := resolveAsset(*initrdPath)
	if err != nil {
		log.Fatalf("resolve initrd: %v", err)
	}

	cmdParts := []string{
		"console=hvc0",
		"rdinit=/init",
		fmt.Sprintf("amdl_guest_port=%d", *guestPort),
	}

	// VirtioFS shares
	var fsDevs []vz.DirectorySharingDeviceConfiguration
	if *rosetta {
		avail := vz.LinuxRosettaDirectoryShareAvailability()
		if avail != vz.LinuxRosettaAvailabilityInstalled {
			log.Fatalf("Rosetta 2 for Linux is not installed (availability=%v)", avail)
		}
		rosettaShare, err := vz.NewLinuxRosettaDirectoryShare()
		if err != nil {
			log.Fatalf("NewLinuxRosettaDirectoryShare: %v", err)
		}
		rosettaFS, err := vz.NewVirtioFileSystemDeviceConfiguration("rosetta")
		if err != nil {
			log.Fatalf("NewVirtioFileSystemDeviceConfiguration(rosetta): %v", err)
		}
		rosettaFS.SetDirectoryShare(rosettaShare)
		fsDevs = append(fsDevs, rosettaFS)
		cmdParts = append(cmdParts, "amdl_rosetta=1")
	}

	if *accountsDir != "" {
		absAccounts, err := filepath.Abs(*accountsDir)
		if err != nil {
			log.Fatalf("abs accounts-dir: %v", err)
		}
		if err := os.MkdirAll(absAccounts, 0o700); err != nil {
			log.Fatalf("mkdir accounts-dir: %v", err)
		}
		sd, err := vz.NewSharedDirectory(absAccounts, false)
		if err != nil {
			log.Fatalf("NewSharedDirectory(accounts): %v", err)
		}
		single, err := vz.NewSingleDirectoryShare(sd)
		if err != nil {
			log.Fatalf("NewSingleDirectoryShare(accounts): %v", err)
		}
		fsCfg, err := vz.NewVirtioFileSystemDeviceConfiguration("accounts")
		if err != nil {
			log.Fatalf("NewVirtioFileSystemDeviceConfiguration(accounts): %v", err)
		}
		fsCfg.SetDirectoryShare(single)
		fsDevs = append(fsDevs, fsCfg)
		cmdParts = append(cmdParts, "amdl_accounts=1")
	}

	if *payloadDir != "" {
		absPayload, err := filepath.Abs(*payloadDir)
		if err != nil {
			log.Fatalf("abs payload-dir: %v", err)
		}
		sd, err := vz.NewSharedDirectory(absPayload, true)
		if err != nil {
			log.Fatalf("NewSharedDirectory(payload): %v", err)
		}
		single, err := vz.NewSingleDirectoryShare(sd)
		if err != nil {
			log.Fatalf("NewSingleDirectoryShare(payload): %v", err)
		}
		fsCfg, err := vz.NewVirtioFileSystemDeviceConfiguration("payload")
		if err != nil {
			log.Fatalf("NewVirtioFileSystemDeviceConfiguration(payload): %v", err)
		}
		fsCfg.SetDirectoryShare(single)
		fsDevs = append(fsDevs, fsCfg)
		cmdParts = append(cmdParts, "amdl_payload=1")
	}

	if *argsFile != "" || apiKey != "" {
		argsTmpDir, err := os.MkdirTemp("", "amdl-vz-args-*")
		if err != nil {
			log.Fatalf("mkdtemp args: %v", err)
		}
		defer os.RemoveAll(argsTmpDir)
		if err := os.Chmod(argsTmpDir, 0o700); err != nil {
			log.Fatalf("chmod args tmpdir: %v", err)
		}
		if *argsFile != "" {
			raw, err := os.ReadFile(*argsFile)
			if err != nil {
				log.Fatalf("read args-file: %v", err)
			}
			if err := os.WriteFile(filepath.Join(argsTmpDir, "manager-args"), raw, 0o600); err != nil {
				log.Fatalf("write manager-args: %v", err)
			}
		}
		if apiKey != "" {
			if err := os.WriteFile(filepath.Join(argsTmpDir, "api-key"), []byte(apiKey), 0o600); err != nil {
				log.Fatalf("write api-key: %v", err)
			}
		}
		sd, err := vz.NewSharedDirectory(argsTmpDir, true)
		if err != nil {
			log.Fatalf("NewSharedDirectory(args): %v", err)
		}
		single, err := vz.NewSingleDirectoryShare(sd)
		if err != nil {
			log.Fatalf("NewSingleDirectoryShare(args): %v", err)
		}
		fsCfg, err := vz.NewVirtioFileSystemDeviceConfiguration("args")
		if err != nil {
			log.Fatalf("NewVirtioFileSystemDeviceConfiguration(args): %v", err)
		}
		fsCfg.SetDirectoryShare(single)
		fsDevs = append(fsDevs, fsCfg)
		cmdParts = append(cmdParts, "amdl_args=1")
	}

	bootLoader, err := vz.NewLinuxBootLoader(
		absKernel,
		vz.WithInitrd(absInitrd),
		vz.WithCommandLine(strings.Join(cmdParts, " ")),
	)
	if err != nil {
		log.Fatalf("NewLinuxBootLoader: %v", err)
	}

	cfg, err := vz.NewVirtualMachineConfiguration(bootLoader, uint(*cpus), uint64(*memoryMB)*1024*1024)
	if err != nil {
		log.Fatalf("NewVirtualMachineConfiguration: %v", err)
	}

	// Serial console -> pipe (streamed to stderr when -verbose)
	guestOutR, guestOutW, err := os.Pipe()
	if err != nil {
		log.Fatalf("pipe out: %v", err)
	}
	guestInR, guestInW, err := os.Pipe()
	if err != nil {
		log.Fatalf("pipe in: %v", err)
	}
	defer guestInW.Close()

	serialAttach, err := vz.NewFileHandleSerialPortAttachment(guestInR, guestOutW)
	if err != nil {
		log.Fatalf("NewFileHandleSerialPortAttachment: %v", err)
	}
	consoleCfg, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(serialAttach)
	if err != nil {
		log.Fatalf("NewVirtioConsoleDeviceSerialPortConfiguration: %v", err)
	}
	cfg.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{consoleCfg})

	if len(fsDevs) > 0 {
		cfg.SetDirectorySharingDevicesVirtualMachineConfiguration(fsDevs)
	}

	// NAT networking for outbound Apple API / FPS requests
	natAttach, err := vz.NewNATNetworkDeviceAttachment()
	if err != nil {
		log.Fatalf("NewNATNetworkDeviceAttachment: %v", err)
	}
	netCfg, err := vz.NewVirtioNetworkDeviceConfiguration(natAttach)
	if err != nil {
		log.Fatalf("NewVirtioNetworkDeviceConfiguration: %v", err)
	}
	mac, err := vz.NewRandomLocallyAdministeredMACAddress()
	if err != nil {
		log.Fatalf("NewRandomLocallyAdministeredMACAddress: %v", err)
	}
	netCfg.SetMACAddress(mac)
	cfg.SetNetworkDevicesVirtualMachineConfiguration([]*vz.VirtioNetworkDeviceConfiguration{netCfg})

	// VirtioSocket (vsock) for loopback-isolated host <-> guest HTTP
	sockCfg, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		log.Fatalf("NewVirtioSocketDeviceConfiguration: %v", err)
	}
	cfg.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{sockCfg})

	// VirtioEntropy for fast Linux CRNG initialization
	entropyCfg, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		log.Fatalf("NewVirtioEntropyDeviceConfiguration: %v", err)
	}
	cfg.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{entropyCfg})

	ok, err := cfg.Validate()
	if err != nil || !ok {
		log.Fatalf("cfg.Validate: ok=%v err=%v", ok, err)
	}

	// Bind host loopback listener before starting VM so port conflicts fail fast
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *hostPort))
	if err != nil {
		log.Fatalf("listen 127.0.0.1:%d: %v", *hostPort, err)
	}
	defer ln.Close()
	boundPort := ln.Addr().(*net.TCPAddr).Port

	vm, err := vz.NewVirtualMachine(cfg)
	if err != nil {
		log.Fatalf("NewVirtualMachine: %v", err)
	}

	t0 := time.Now()
	go func() {
		sc := bufio.NewScanner(guestOutR)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			if *verbose {
				fmt.Fprintf(os.Stderr, "[guest +%dms] %s\n", time.Since(t0).Milliseconds(), sc.Text())
			}
		}
	}()

	if err := vm.Start(); err != nil {
		log.Fatalf("vm.Start: %v", err)
	}

	sockDevs := vm.SocketDevices()
	if len(sockDevs) == 0 {
		log.Fatalf("no VirtioSocketDevice attached")
	}
	sockDev := sockDevs[0]

	if *verbose {
		fmt.Fprintf(os.Stderr, "[amdl-vz +%dms] VM running; proxying 127.0.0.1:%d <-> vsock:%d\n",
			time.Since(t0).Milliseconds(), boundPort, *guestPort)
	}

	go serveVsockProxy(ln, sockDev, uint32(*guestPort), *verbose)

	// Graceful shutdown on SIGINT/SIGTERM or parent stdin EOF (when stdin is a pipe)
	stopReq := make(chan string, 2)
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		stopReq <- sig.String()
	}()
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeNamedPipe != 0) {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			stopReq <- "stdin EOF"
		}()
	}

	var stopOnce sync.Once
	triggerStop := func(reason string) {
		stopOnce.Do(func() {
			if *verbose {
				fmt.Fprintf(os.Stderr, "[amdl-vz +%dms] shutting down (%s)...\n", time.Since(t0).Milliseconds(), reason)
			}
			_ = ln.Close()
			go func() {
				// First ask guest wrapper-manager to flush & power off cleanly (~100ms).
				if err := requestGuestShutdown(sockDev, uint32(*guestPort), apiKey); err == nil {
					time.Sleep(2500 * time.Millisecond)
				} else if *verbose {
					fmt.Fprintf(os.Stderr, "[amdl-vz +%dms] vsock /shutdown failed (%v), falling back to RequestStop\n",
						time.Since(t0).Milliseconds(), err)
				}
				if ok, err := vm.RequestStop(); err != nil || !ok {
					if vm.CanStop() {
						_ = vm.Stop()
					}
					return
				}
				time.Sleep(2500 * time.Millisecond)
				if vm.CanStop() {
					_ = vm.Stop()
				}
			}()
		})
	}

	for {
		select {
		case reason := <-stopReq:
			triggerStop(reason)
		case state := <-vm.StateChangedNotify():
			if *verbose {
				fmt.Fprintf(os.Stderr, "[amdl-vz +%dms] VM state -> %v\n", time.Since(t0).Milliseconds(), state)
			}
			if state == vz.VirtualMachineStateStopped || state == vz.VirtualMachineStateError {
				time.Sleep(50 * time.Millisecond)
				if state == vz.VirtualMachineStateError {
					os.Exit(1)
				}
				return
			}
		}
	}
}

func requestGuestShutdown(sockDev *vz.VirtioSocketDevice, guestPort uint32, apiKey string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return sockDev.Connect(guestPort)
			},
		},
		Timeout: 2 * time.Second,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://vsock/shutdown", nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func serveVsockProxy(ln net.Listener, sockDev *vz.VirtioSocketDevice, guestPort uint32, verbose bool) {
	for {
		tcpConn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go func(c net.Conn) {
			defer c.Close()
			vsConn, err := sockDev.Connect(guestPort)
			if err != nil {
				if verbose {
					fmt.Fprintf(os.Stderr, "[amdl-vz] vsock connect(%d) failed: %v\n", guestPort, err)
				}
				return
			}
			defer vsConn.Close()

			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(vsConn, c)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(c, vsConn)
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				done <- struct{}{}
			}()
			<-done
			_ = vsConn.Close()
			_ = c.Close()
			<-done
		}(tcpConn)
	}
}
