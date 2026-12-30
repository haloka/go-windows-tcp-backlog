//go:build windows

package backlogrepro

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"
)

// Winsock SOMAXCONN_HINT(N) is defined as -(N) in winsock2.h (Windows 8 / Server 2012+).
const somaxconnHint4096 = -4096

func listenRawWithBacklog(t *testing.T, backlog int) (string, func()) {
	t.Helper()
	// Importing package net initializes Winsock via internal/poll.InitWSA.
	procWSASocketW := syscall.NewLazyDLL("ws2_32.dll").NewProc("WSASocketW")
	const (
		wsaFlagOverlapped      = 0x01
		wsaFlagNoHandleInherit = 0x80
	)
	r1, _, e1 := procWSASocketW.Call(
		syscall.AF_INET,
		syscall.SOCK_STREAM,
		syscall.IPPROTO_TCP,
		0, 0,
		wsaFlagOverlapped|wsaFlagNoHandleInherit,
	)
	h := syscall.Handle(r1)
	if h == syscall.InvalidHandle {
		t.Fatalf("WSASocketW: %v", e1)
	}
	if err := syscall.Bind(h, &syscall.SockaddrInet4{Port: 0, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("bind: %v", err)
	}
	if err := syscall.Listen(h, backlog); err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("listen(%d): %v", backlog, err)
	}
	lsa, err := syscall.Getsockname(h)
	if err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("getsockname: %v", err)
	}
	sa4 := lsa.(*syscall.SockaddrInet4)
	addr := fmt.Sprintf("127.0.0.1:%d", sa4.Port)
	return addr, func() { _ = syscall.Closesocket(h) }
}

func dialPending(t *testing.T, addr string, want int) (int, error) {
	t.Helper()
	conns := make([]net.Conn, 0, want)
	defer func() {
		for _, c := range conns {
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
		}
	}()
	for i := 0; i < want; i++ {
		c, err := net.DialTimeout("tcp4", addr, 2*time.Second)
		if err != nil {
			return len(conns), err
		}
		conns = append(conns, c)
	}
	return len(conns), nil
}

// TestWindowsDefaultListenBacklog demonstrates that Go's default net.Listen on Windows
// passes syscall.SOMAXCONN (0x7fffffff), which Windows tcpip.sys caps at 200 pending
// connections, whereas SOMAXCONN_HINT(4096) (-4096) queues >300 connections with 0 errors.
func TestWindowsDefaultListenBacklog(t *testing.T) {
	const want = 300

	t.Run("default_net_Listen", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		defer ln.Close()
		n, err := dialPending(t, ln.Addr().String(), want)
		if err != nil {
			var errno syscall.Errno
			errors.As(err, &errno)
			t.Errorf("failed after %d/%d pending conns (errno=%d): %v", n, want, uint32(errno), err)
		}
	})

	t.Run("SOMAXCONN_HINT_4096", func(t *testing.T) {
		addr, cleanup := listenRawWithBacklog(t, somaxconnHint4096)
		defer cleanup()
		n, err := dialPending(t, addr, want)
		if err != nil {
			t.Fatalf("failed after %d/%d pending conns: %v", n, want, err)
		}
		t.Logf("queued %d/%d pending connections without Accept()", n, want)
	})
}
