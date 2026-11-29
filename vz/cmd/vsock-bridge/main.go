// Copyright (c) 2026 AMDL-Web contributors. SPDX-License-Identifier: MIT

//go:build linux

// Command vsock-bridge accepts AF_VSOCK stream connections inside the Linux
// guest and forwards them to a local TCP loopback target (wrapper-manager).
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"syscall"
	"unsafe"
)

const (
	afVsock      = 40
	vmaddrCIDAny = 0xFFFFFFFF
)

// sockaddrVM matches Linux struct sockaddr_vm (16 bytes on arm64/amd64).
type sockaddrVM struct {
	Family    uint16
	Reserved1 uint16
	Port      uint32
	CID       uint32
	Flags     uint8
	Zero      [3]uint8
}

func listenVsock(port uint32) (int, error) {
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("socket(AF_VSOCK): %w", err)
	}
	sa := sockaddrVM{
		Family: afVsock,
		Port:   port,
		CID:    vmaddrCIDAny,
	}
	var raw [16]byte
	binary.LittleEndian.PutUint16(raw[0:2], sa.Family)
	binary.LittleEndian.PutUint16(raw[2:4], sa.Reserved1)
	binary.LittleEndian.PutUint32(raw[4:8], sa.Port)
	binary.LittleEndian.PutUint32(raw[8:12], sa.CID)
	_, _, errno := syscall.Syscall(
		syscall.SYS_BIND,
		uintptr(fd),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(len(raw)),
	)
	if errno != 0 {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("bind(vsock port %d): %w", port, errno)
	}
	if err := syscall.Listen(fd, 64); err != nil {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("listen(vsock port %d): %w", port, err)
	}
	return fd, nil
}

func acceptVsock(listenFD int) (int, error) {
	var peer [16]byte
	peerLen := uint32(len(peer))
	nfd, _, errno := syscall.Syscall6(
		syscall.SYS_ACCEPT4,
		uintptr(listenFD),
		uintptr(unsafe.Pointer(&peer[0])),
		uintptr(unsafe.Pointer(&peerLen)),
		uintptr(syscall.SOCK_CLOEXEC),
		0, 0,
	)
	if errno != 0 {
		return -1, errno
	}
	return int(nfd), nil
}

func proxyConn(vsockFD int, target string) {
	vsockFile := os.NewFile(uintptr(vsockFD), "vsock-conn")
	defer vsockFile.Close()

	tcpConn, err := net.Dial("tcp", target)
	if err != nil {
		log.Printf("vsock-bridge: dial %s failed: %v", target, err)
		return
	}
	defer tcpConn.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(tcpConn, vsockFile)
		if tc, ok := tcpConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(vsockFile, tcpConn)
		_ = syscall.Shutdown(vsockFD, syscall.SHUT_WR)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func main() {
	vsockPort := flag.Uint("vsock-port", 12340, "AF_VSOCK port to listen on")
	target := flag.String("target", "127.0.0.1:12340", "local TCP target to forward to")
	flag.Parse()

	lfd, err := listenVsock(uint32(*vsockPort))
	if err != nil {
		log.Fatalf("vsock-bridge: %v", err)
	}
	defer syscall.Close(lfd)
	log.Printf("vsock-bridge: listening on vsock:%d -> %s", *vsockPort, *target)

	for {
		cfd, err := acceptVsock(lfd)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			log.Printf("vsock-bridge: accept error: %v", err)
			continue
		}
		go proxyConn(cfd, *target)
	}
}
