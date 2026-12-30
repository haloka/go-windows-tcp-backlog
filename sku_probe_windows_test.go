//go:build windows

package backlogrepro

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	modWs2_32   = syscall.NewLazyDLL("ws2_32.dll")
	procWSASock = modWs2_32.NewProc("WSASocketW")
	procBind    = modWs2_32.NewProc("bind")
)

func createRawSocket(family, sotype, proto int) (syscall.Handle, error) {
	const (
		wsaFlagOverlapped      = 0x01
		wsaFlagNoHandleInherit = 0x80
	)
	r1, _, e1 := procWSASock.Call(
		uintptr(family),
		uintptr(sotype),
		uintptr(proto),
		0, 0,
		wsaFlagOverlapped|wsaFlagNoHandleInherit,
	)
	h := syscall.Handle(r1)
	if h == syscall.InvalidHandle {
		return syscall.InvalidHandle, fmt.Errorf("WSASocketW(family=%d): %w", family, e1)
	}
	return h, nil
}

func probeDialLoop(t *testing.T, dialFn func(i int) (net.Conn, error), limit int) (int, uint32, error) {
	t.Helper()
	conns := make([]net.Conn, 0, limit)
	defer func() {
		for _, c := range conns {
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = c.Close()
		}
	}()
	for i := 0; i < limit; i++ {
		c, err := dialFn(i)
		if err != nil {
			var errno syscall.Errno
			errors.As(err, &errno)
			return len(conns), uint32(errno), err
		}
		conns = append(conns, c)
	}
	return len(conns), 0, nil
}

func listenRawTCP4(t *testing.T, backlogs ...int) (string, func()) {
	t.Helper()
	h, err := createRawSocket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Bind(h, &syscall.SockaddrInet4{Port: 0, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("bind tcp4: %v", err)
	}
	for idx, b := range backlogs {
		if err := syscall.Listen(h, b); err != nil {
			_ = syscall.Closesocket(h)
			t.Fatalf("listen#%d(%d): %v", idx+1, b, err)
		}
	}
	lsa, err := syscall.Getsockname(h)
	if err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("getsockname tcp4: %v", err)
	}
	sa4 := lsa.(*syscall.SockaddrInet4)
	return fmt.Sprintf("127.0.0.1:%d", sa4.Port), func() { _ = syscall.Closesocket(h) }
}

func listenRawTCP6(t *testing.T, backlog int) (string, func()) {
	t.Helper()
	h, err := createRawSocket(syscall.AF_INET6, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	var lo6 [16]byte
	lo6[15] = 1
	if err := syscall.Bind(h, &syscall.SockaddrInet6{Port: 0, Addr: lo6}); err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("bind tcp6: %v", err)
	}
	if err := syscall.Listen(h, backlog); err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("listen tcp6(%d): %v", backlog, err)
	}
	lsa, err := syscall.Getsockname(h)
	if err != nil {
		_ = syscall.Closesocket(h)
		t.Fatalf("getsockname tcp6: %v", err)
	}
	sa6 := lsa.(*syscall.SockaddrInet6)
	return fmt.Sprintf("[::1]:%d", sa6.Port), func() { _ = syscall.Closesocket(h) }
}

// sockaddr_un for Windows AF_UNIX (afunix.h): 2-byte family + 108-byte path.
type rawSockaddrUnix struct {
	Family uint16
	Path   [108]byte
}

func listenRawUnix(path string, backlog int) (func(), error) {
	if len(path) >= 108 {
		return nil, fmt.Errorf("unix path too long (%d bytes): %s", len(path), path)
	}
	const afUnix = 1
	h, err := createRawSocket(afUnix, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	var sa rawSockaddrUnix
	sa.Family = afUnix
	copy(sa.Path[:], path)
	r1, _, e1 := procBind.Call(uintptr(h), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa))
	if int32(r1) != 0 {
		_ = syscall.Closesocket(h)
		return nil, fmt.Errorf("bind af_unix: %w", e1)
	}
	if err := syscall.Listen(h, backlog); err != nil {
		_ = syscall.Closesocket(h)
		return nil, fmt.Errorf("listen af_unix(%d): %w", backlog, err)
	}
	return func() { _ = syscall.Closesocket(h) }, nil
}

func formatProbeNote(base string, got, limit int, errno uint32, err error) string {
	if err == nil {
		return fmt.Sprintf("%s (reached limit %d)", base, limit)
	}
	if errno == 0 {
		return fmt.Sprintf("%s (err: %v)", base, err)
	}
	return fmt.Sprintf("%s (stopped at %d)", base, got)
}

// TestWindowsSKUProbe measures exact pending-connection limits across IPv4, IPv6,
// dual-stack, re-listen, and AF_UNIX on the host Windows SKU (Workstation or Server).
// Always passes while printing a structured table for CI / issue reports.
func TestWindowsSKUProbe(t *testing.T) {
	type probeRow struct {
		name  string
		limit int
		got   int
		errno uint32
		note  string
	}
	var rows []probeRow

	// 1. Default net.Listen("tcp4") — probe up to 4500 so Server SKUs queueing >200 or >4096 are revealed.
	{
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen tcp4: %v", err)
		}
		addr := ln.Addr().String()
		got, errno, derr := probeDialLoop(t, func(int) (net.Conn, error) {
			return net.DialTimeout("tcp4", addr, 2*time.Second)
		}, 4500)
		_ = ln.Close()
		rows = append(rows, probeRow{
			"net.Listen(tcp4) default", 4500, got, errno,
			formatProbeNote("Go default SOMAXCONN", got, 4500, errno, derr),
		})
	}

	// 2. Raw TCP4 backlog ladder
	tcp4Cases := []struct {
		name     string
		backlogs []int
		limit    int
		note     string
	}{
		{"raw tcp4 listen(200)", []int{200}, 300, "positive 200"},
		{"raw tcp4 listen(201)", []int{201}, 300, "positive >200 clamp check"},
		{"raw tcp4 listen(4096)", []int{4096}, 4500, "positive 4096 clamp check"},
		{"raw tcp4 listen(SOMAXCONN)", []int{syscall.SOMAXCONN}, 4500, "0x7fffffff"},
		{"raw tcp4 listen(SOMAXCONN)->listen(-4096)", []int{syscall.SOMAXCONN, -4096}, 4500, "re-listen ignored check"},
		{"raw tcp4 listen(-200)", []int{-200}, 300, "SOMAXCONN_HINT(200)"},
		{"raw tcp4 listen(-201)", []int{-201}, 300, "SOMAXCONN_HINT(201)"},
		{"raw tcp4 listen(-512)", []int{-512}, 600, "SOMAXCONN_HINT(512)"},
		{"raw tcp4 listen(-4096)", []int{-4096}, 4200, "SOMAXCONN_HINT(4096)"},
	}
	for _, tc := range tcp4Cases {
		addr, cleanup := listenRawTCP4(t, tc.backlogs...)
		got, errno, derr := probeDialLoop(t, func(int) (net.Conn, error) {
			return net.DialTimeout("tcp4", addr, 2*time.Second)
		}, tc.limit)
		cleanup()
		rows = append(rows, probeRow{
			tc.name, tc.limit, got, errno,
			formatProbeNote(tc.note, got, tc.limit, errno, derr),
		})
	}

	// 3. IPv6 & Dual-Stack
	if ln6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		addr6 := ln6.Addr().String()
		got, errno, derr := probeDialLoop(t, func(int) (net.Conn, error) {
			return net.DialTimeout("tcp6", addr6, 2*time.Second)
		}, 600)
		_ = ln6.Close()
		rows = append(rows, probeRow{
			"net.Listen(tcp6) default", 600, got, errno,
			formatProbeNote("IPv6 loopback", got, 600, errno, derr),
		})

		raw6Addr, raw6Cleanup := listenRawTCP6(t, -512)
		got6, errno6, derr6 := probeDialLoop(t, func(int) (net.Conn, error) {
			return net.DialTimeout("tcp6", raw6Addr, 2*time.Second)
		}, 600)
		raw6Cleanup()
		rows = append(rows, probeRow{
			"raw tcp6 listen(-512)", 600, got6, errno6,
			formatProbeNote("IPv6 SOMAXCONN_HINT(512)", got6, 600, errno6, derr6),
		})

		if lnDual, err := net.Listen("tcp", ":0"); err == nil {
			port := lnDual.Addr().(*net.TCPAddr).Port
			a4 := fmt.Sprintf("127.0.0.1:%d", port)
			a6 := fmt.Sprintf("[::1]:%d", port)
			gotD, errnoD, derrD := probeDialLoop(t, func(i int) (net.Conn, error) {
				if i%2 == 0 {
					return net.DialTimeout("tcp4", a4, 2*time.Second)
				}
				return net.DialTimeout("tcp6", a6, 2*time.Second)
			}, 600)
			_ = lnDual.Close()
			rows = append(rows, probeRow{
				"net.Listen(tcp, :0) dual-stack", 600, gotD, errnoD,
				formatProbeNote("mixed IPv4+IPv6", gotD, 600, errnoD, derrD),
			})
		}
	} else {
		rows = append(rows, probeRow{"net.Listen(tcp6) default", 0, 0, 0, "SKIPPED: " + err.Error()})
	}

	// 4. AF_UNIX scaling check (verifies 5x afunix.sys multiplier & Option B rationale)
	unixDir := t.TempDir()
	unixCases := []struct {
		name    string
		backlog int
		limit   int
	}{
		{"raw af_unix listen(5)", 5, 100},
		{"raw af_unix listen(200)", 200, 1200},
		{"raw af_unix listen(SOMAXCONN)", syscall.SOMAXCONN, 1200},
		{"raw af_unix listen(4096)", 4096, 1200},
		{"raw af_unix listen(-4096)", -4096, 1200},
	}
	for idx, uc := range unixCases {
		sockPath := filepath.Join(unixDir, fmt.Sprintf("u%d.sock", idx))
		cleanup, err := listenRawUnix(sockPath, uc.backlog)
		if err != nil {
			rows = append(rows, probeRow{uc.name, uc.limit, 0, 0, "UNSUPPORTED/ERR: " + err.Error()})
			continue
		}
		got, errno, derr := probeDialLoop(t, func(int) (net.Conn, error) {
			return net.DialTimeout("unix", sockPath, 1*time.Second)
		}, uc.limit)
		cleanup()
		rows = append(rows, probeRow{
			uc.name, uc.limit, got, errno,
			formatProbeNote("afunix.sys", got, uc.limit, errno, derr),
		})
	}

	t.Logf("\n%-42s | %6s | %6s | %7s | %s", "CASE", "LIMIT", "QUEUED", "ERRNO", "NOTE")
	t.Logf("%-42s-+-%6s-+-%6s-+-%7s-+-%s", "------------------------------------------", "------", "------", "-------", "----------------------------------------")
	for _, r := range rows {
		t.Logf("%-42s | %6d | %6d | %7d | %s", r.name, r.limit, r.got, r.errno, r.note)
	}
}
