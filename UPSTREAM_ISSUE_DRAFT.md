> **Filed upstream as:** [golang/go#84519](https://github.com/golang/go/issues/84519)
> **Title:** `net: on Windows, TCP listeners get a backlog of 200 despite requesting SOMAXCONN`

### Go version
- Tested on `go1.27.4 windows/amd64` (Windows 11 Workstation), `go1.27.5 windows/amd64` (Windows Server 2022 & 2025 Datacenter), and `go1.28-devel_7e6bb527` (`master` commit `7e6bb52768`, verified `src/net/sock_windows.go` is unchanged).
- Tested OS SKUs (all with default `AFD\Parameters` — no custom `EnableDynamicBacklog` overrides):
  - Windows 11 Workstation (`10.0.26200.0`, dynamic port range `1024..65534`)
  - Windows Server 2022 Datacenter (`21H2`, Build `20348.6019`, dynamic port range `49152..65535`)
  - Windows Server 2025 Datacenter (`24H2`, Build `26100.34034`, dynamic port range `49152..65535`)

### Summary (no new API requested)
This issue is solely about Go's **default** Windows TCP listener backlog, not adding a configurable backlog API (cf. #39000).

In `src/net/sock_windows.go`, `maxListenerBacklog()` returns `syscall.SOMAXCONN` (`0x7fffffff`):
```go
func maxListenerBacklog() int {
	// When the socket backlog is SOMAXCONN, Windows will set the backlog to
	// "a reasonable maximum value".
	// See: https://learn.microsoft.com/en-us/windows/win32/api/winsock2/nf-winsock2-listen
	return syscall.SOMAXCONN
}
```
Empirically across **Windows 11 Workstation, Windows Server 2022 Datacenter, and Windows Server 2025 Datacenter**, Winsock / `tcpip.sys` caps `SOMAXCONN` and any positive backlog `> 200` at **exactly 200** across IPv4 (`tcp4`), IPv6 (`tcp6`), and dual-stack `net.Listen("tcp", ":0")` (`AF_INET6` with `IPV6_V6ONLY=0`). By contrast, on Linux Go reads `/proc/sys/net/core/somaxconn` (default `4096` since Linux 5.4).

There is no clean workaround via `net.Listen`:
- `ListenConfig.Control` runs before `Bind`/`Listen` (`src/net/sock_posix.go`).
- Unlike Linux, calling `syscall.Listen(fd, -4096)` a second time on an already-listening Windows socket via `SyscallConn().Control` returns `nil` while silently leaving the backlog at 200 (verified in plain Winsock on Windows 11, Server 2022, and Server 2025).
- While Go 1.25+ supports `net.FileListener` on Windows, constructing a listener via raw `WSASocketW`/`Bind`/`Listen(-4096)` + `os.NewFile` + `net.FileListener` bypasses `net.ListenConfig` (dual-stack, `Control`, MPTCP, keepalive configuration) and runs into `os.NewFile` closing the original socket handle with `CloseHandle` instead of `Closesocket` (cf. `src/net/fd_windows.go`).

### Real-World Impact (`net/http` & TCP Connection Bursts)
When an incoming connection burst exceeds 200 pending connections:
1. **Go loopback clients (`127.0.0.0/8` / `::1`)**: Because `src/net/fd_windows.go` sets `SIO_TCP_INITIAL_RTO` with `TCP_INITIAL_RTO_NO_SYN_RETRANSMISSIONS` (#23366 / CL 495875), overflowing connections fail immediately (`<1 ms`) with `WSAECONNREFUSED` (`errno=10061`). (We are **not** suggesting reverting `SIO_TCP_INITIAL_RTO` — it works as intended.)
2. **Non-Go / raw Winsock clients (without `SIO_TCP_INITIAL_RTO`)**: Windows retries SYN despite the rejection, causing **500 ms – 1,250 ms** connect-latency spikes or a ~2 s failure.

Two-process burst measurements (Server and Client in separate OS processes):

| OS / Go | Server | Client | Burst (`c`, `sem`) | Fail Trials | OK / Err | Connect Lat (P50 / P99) |
|---|---|---|---|---:|---:|---|
| Win11 (`go1.27.4`) | Pure TCP `net.Listen` (`SOMAXCONN`) | Go `net.Dial` | `c=256, sem=64` | 5/5 | 1,065 / 215 (`10061`) | 0.52 / 2.93 ms |
| Win11 (`go1.27.4`) | Pure TCP `net.Listen` (`SOMAXCONN`) | Go `net.Dial` | `c=1024, sem=64` | 5/5 | 1,027 / 4,093 (`10061`) | 2.30 / 19.38 ms |
| Win11 (`go1.27.4`) | `net/http` `net.Listen` (`SOMAXCONN`) | Go `net.Dial` | `c=1024, sem=64` | 5/5 | 1,029 / 4,091 (`10061`) | 8.47 / 30.06 ms |
| Win11 (`go1.27.4`) | `net/http` `net.Listen` (`SOMAXCONN`) | Raw Winsock | `c=1024, sem=1024` | 0/3 | 3,072 / 0 | 609.4 / 1,210.1 ms |
| Win11 (`go1.27.4`) | Pure TCP `SOMAXCONN_HINT(4096)` | Go `net.Dial` | `c=64..1024` (`sem=64` & `c`, 35 trials) | **0/35** | **18,240 / 0** | 19.12 / 85.55 ms (`c=1024, sem=64`) |
| Win11 (`go1.27.4`) | Pure TCP `SOMAXCONN_HINT(4096)` | Raw Winsock | `c=1024, sem=1024` | **0/3** | **3,072 / 0** | 1.00 / 29.65 ms |
| Win11 (`go1.27.4`) | `net/http` `SOMAXCONN_HINT(4096)` | Go `net.Dial` | `c=64..1024` (`sem=64` & `c`, 35 trials) | **0/35** | **18,240 / 0** | 2.01 / 31.53 ms (`c=256, sem=64`) |
| Server 2022 (`go1.27.5`) | Pure TCP `net.Listen` (`SOMAXCONN`) | Go `net.Dial` | `c=1024, sem=64` | 3/3 | 1,201 / 1,871 (`10061`) | 3.95 / 9.51 ms |
| Server 2022 (`go1.27.5`) | Pure TCP `SOMAXCONN_HINT(4096)` | Go `net.Dial` | `c=256, 512, 1024` (`sem=64`, 9 trials) | **0/9** | **5,376 / 0** | 3.61 / 17.07 ms (`c=1024`) |
| Server 2025 (`go1.27.5`) | Pure TCP `net.Listen` (`SOMAXCONN`) | Go `net.Dial` | `c=1024, sem=64` | 3/3 | 1,211 / 1,861 (`10061`) | 4.83 / 11.39 ms |
| Server 2025 (`go1.27.5`) | Pure TCP `SOMAXCONN_HINT(4096)` | Go `net.Dial` | `c=256, 512, 1024` (`sem=64`, 9 trials) | **0/9** | **5,376 / 0** | 4.00 / 8.52 ms (`c=1024`) |

### Minimal Reproducer (zero external dependencies)

```go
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
```

Observed output (identical on Windows 11 `go1.27.4`, Windows Server 2022 `go1.27.5`, and Windows Server 2025 `go1.27.5`):
```text
=== RUN   TestWindowsDefaultListenBacklog/default_net_Listen
    backlog_windows_test.go:91: failed after 200/300 pending conns (errno=10061): dial tcp4 127.0.0.1:50146: connectex: No connection could be made because the target machine actively refused it.
=== RUN   TestWindowsDefaultListenBacklog/SOMAXCONN_HINT_4096
    backlog_windows_test.go:102: queued 300/300 pending connections without Accept()
```

### Proposed Fix & Compatibility Analysis
Winsock has supported `SOMAXCONN_HINT(n)` (defined in `winsock2.h` as `-n`, clamped by Windows to `[200, 65535]`) for the Microsoft TCP/IP service provider since **Windows 8 / Windows Server 2012**. Because Go 1.21 dropped Windows 7/8/Server 2012 (minimum OS is Windows 10 / Server 2016), the OS-compatibility blocker from #39000 no longer applies. (OpenJDK's `src/java.base/windows/native/libnio/ch/Net.c` performs this same `SOMAXCONN_HINT` translation when requested backlog > 200.)

We propose:
1. Keeping `maxListenerBacklog()` in `src/net/sock_windows.go` returning `syscall.SOMAXCONN` (`0x7fffffff`), preserving zero behavior change for `AF_UNIX` and any `//go:linkname listenerBacklog` callers.
2. Adding a `listenBacklog(family, backlog)` helper called in `netFD.listenStream` (`src/net/sock_posix.go`) before `listenFunc` (so `main_windows_test.go`'s `sw.Listen` hook still exercises it) that translates `syscall.SOMAXCONN` to `-4096` (`SOMAXCONN_HINT(4096)`) **only for `AF_INET` and `AF_INET6`**.

Why this shape and value (`4096` vs `65535`, TCP-only):
- **Zero change to `AF_UNIX`**: Microsoft documents `SOMAXCONN_HINT` only for the Microsoft TCP/IP provider. Empirically on **Windows 11, Windows Server 2022, and Windows Server 2025**, `afunix.sys` multiplies the backlog by 5x (`backlog=5 -> 25`, `200 / SOMAXCONN / 4096 -> 1,000`, whereas `-4096` queued all `1,200/1,200` tested without overflow). Translating only `AF_INET`/`AF_INET6` when `backlog == syscall.SOMAXCONN` leaves `AF_UNIX` completely unchanged.
- **Bounded kernel NonPagedPool under flood (`4096` vs `65535`)**:
  - **1,000 idle TCP listeners**: process `QuotaNonPagedPoolUsage` delta `+482 KiB` (`SOMAXCONN`) vs `+515 KiB` (`-4096`) — no upfront per-slot allocation.
  - **Saturated unaccepted queue (system-wide `GetPerformanceInfo().KernelNonpaged`)**:
    - `200` queued: `+1.24 MiB` (`0 B` payload), `+13.53 MiB` (`64 KiB` full receive window/conn).
    - `4,096` queued: `+12.70 MiB` (`0 B` payload), `+29.13 MiB` (`4 KiB`/conn), `+260.21 MiB` (`64 KiB`/conn).
    - Choosing `65535` would expose ~16x that (`~4.1+ GiB` system `KernelNonpaged` per listener under a full-window flood).
- **Verified against Go `master` (`go1.28-devel_7e6bb527`)**: Applying this patch and building Go from source passes `TestListenBacklog`, `TestTCPListenerBacklog`, `go test -short -count=1 net`, and turns `TestWindowsDefaultListenBacklog` green on both Windows Server 2022 (`ok net 8.787s`) and Windows Server 2025 (`ok net 6.414s`), as well as `ubuntu-latest` (`ok net 3.548s`).
- **Behavioral tradeoff to note**: Under overload, servers that previously refused connections above 200 pending will now queue up to 4,096; clients relying on fast refusal above 200 to fail over will instead connect and wait until accepted or timed out (matching Linux's default `4096` behavior).

Full two-process benchmarks, Windows Server 2022/2025 SKU probes, patch preview, and reproducible GitHub Actions logs:
- Repository: https://github.com/haloka/go-windows-tcp-backlog
- Public CI Run (Windows Server 2022, Windows Server 2025, Ubuntu Linux): https://github.com/haloka/go-windows-tcp-backlog/actions/runs/52677916978

Happy to send a CL implementing this fix once maintainers confirm the direction.
