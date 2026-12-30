# Independent Root-Cause Analysis: Go 1.27.4 High-Concurrency TCP & HTTP/1.1 Connection Failures and Tail Latency on Windows x86_64

> **Local Test Environment**: `go version go1.27.4 windows/amd64` (verified `src/net/sock_windows.go` matches Go `master`; subsequently cross-verified on `go1.27.5` across Windows Server 2022/2025 Datacenter and `go1.28-devel_7e6bb527`) | OS: `Microsoft Windows NT 10.0.26200.0` (Windows 11 Workstation x86_64) | CPU: 12th Gen Intel Core i7-12700F (12C / 20T: 8 P-cores / 16 SMT + 4 E-cores) | Dynamic port range: `1024..65534` (`64,511` ports, ruling out ephemeral port exhaustion)

---

## 1. Executive Verdict: Separating Confirmed Go Standard Library Defects from Benchmark / Usage / Secondary Runtime Factors

| Issue Category | Attribution | Core Conclusion & Action Strategy |
|---|---|---|
| **1. Burst connection failures (`c > 200`) and non-loopback connect tail spikes** | **Confirmed fixable Go standard library defect** (filed as [golang/go#84519](https://github.com/golang/go/issues/84519); Option B CL ready, no new API) | `maxListenerBacklog()` in `src/net/sock_windows.go:13-18` returns `syscall.SOMAXCONN` (`0x7fffffff`). Windows `tcpip.sys` hard-caps `SOMAXCONN` and any positive backlog `> 200` at **200** across IPv4, IPv6, and dual-stack listeners. On Go loopback connections, CL 495875 (`SIO_TCP_INITIAL_RTO`) turns queue overflow into immediate `WSAECONNREFUSED (10061)` errors (up to 79.9% failure rate); non-Go / raw Winsock clients incur `517–1,259 ms` connect stalls. Switching to **Option B** (keeping `maxListenerBacklog()` returning `syscall.SOMAXCONN`, while adding `listenBacklog(family, backlog)` in `listenStream` to translate `SOMAXCONN` to `SOMAXCONN_HINT(-4096)` only for `AF_INET`/`AF_INET6`) achieved **0 errors** across 41,856 two-process burst dials, with zero behavior change for `AF_UNIX` and `//go:linkname listenerBacklog` callers. |
| **2. Initial single-process baseline `c=1024` P99 `60.17 ms`, Chunked `c=256` P99 `45.64 ms`** | **Mixed factors: primarily benchmark bias and CPU oversubscription, plus quantified `net/http` GC cost** (strictly excluded from the backlog issue) | In the initial single-process benchmark, the Go reference HTTP server and load-generator goroutines contended for the same scheduler/GC, failed to isolate cold-connect queue draining, called an explicit mid-body `fl.Flush()` on `/chunked`, hit Windows `time.Now()` ~0.5 ms quantization, and oversubscribed 20 hybrid threads with 28 Ps. Removing those biases on **physically isolated P-cores** (Server `P=8` pinned to CPU `0..7`, Client `P=4` pinned to CPU `8..15`) dropped steady-state `net/http` `c=1024` P99 to **`11.42 ms`**, of which `net/http` allocation-driven GC accounted for **`25.3%`** (`11.42 → 8.53 ms`, `-2.89 ms`). With GC disabled, `net/http` trailed a minimal `raw net.Conn` server (`7.70 ms`) by only **`0.83 ms`**. |
| **3. Go 1.27 `CL 753560` (`runtime.Pinner`) lock contention** | **Independently discovered secondary Go 1.27 runtime hotspot** (pending separate Go 1.26 vs Go 1.27 end-to-end A/B measurement before deciding whether to file a separate issue) | Go 1.27 (`CL 753560` / `#77975`, merged 2026-03-16) calls `Pinner.Pin(o)` on every overlapped I/O operation (including synchronous completions) in `src/internal/poll/fd_windows.go:274-286`. Because ~170 48-byte `operationPool` structs share a single 8 KiB `mspan`, concurrent Ps contend on the same `span.speciallock`. Microbenchmarking (`pinner_windows_test.go`) at `-cpu=20` measured `58.84 ns/op` on a shared span (negative scaling) vs `5.491 ns/op` on isolated spans (**10.7x faster**). |
| **4. `runtime.netpoll` (IOCP `GetQueuedCompletionStatusEx`) bottleneck hypothesis** | **Refuted** | Batch polling in `src/runtime/netpoll_windows.go:190-193` accounted for only `1.1–1.6%` of CPU. Using the exact same poller, minimal Go `raw net.Conn` achieved P99 `7.70 ms` on isolated `P=8` (`5.91–8.54 ms` at `P=20`). |

---

## 2. Step 1: Isolating Benchmark Biases & Two-Process Reproduction

### 2.1 Five Systematic Biases Identified in the Initial Benchmark
Controlled two-process experiments identified five systematic biases in the original single-machine benchmark:
1. **Single-process contention**: The Go reference HTTP server and client load-generator goroutines ran inside the same Go process, sharing `GOMAXPROCS`, GC STW pauses, and scheduler runqueues.
2. **Unisolated cold-connect and backlog draining**: Timing started immediately after `dialWG.Wait()`. The 200-connection cap caused `WSAECONNREFUSED` failures; even with a larger backlog, first requests on un-warmed connections absorbed single-threaded `Accept` draining tail latency (`45–60 ms`, spiking to `362–721 ms`).
3. **Mid-body `Flusher.Flush()` in Chunked handler**: Calling `fl.Flush()` before writing the full body forced multiple `WSASend` calls per response (reducing throughput by `17.8%–55.8%`).
4. **Windows `time.Now()` timer quantization**: The default Windows system clock ticks at ~`0.5 ms` granularity; switching to `QueryPerformanceCounter` (QPC) eliminated quantization steps.
5. **Hybrid-core CPU oversubscription**: Running default Server `P=20` + Client `P=8` (= 28 active Ps) on a 12C/20T hybrid CPU (8 P-cores + 4 E-cores) amplified internal spinlock convoying (later refuting the oversubscribed `gcshrinkstackoff=1` artifact).

### 2.2 Zero-`Accept()` Exact Kernel Listen-Backlog Capacity Probe (Two-Process Measurements)

| Listener Configuration | Protocol | Client Dialer | Queued Before 1st Error | Failure Latency | Exact Winsock Error |
|---|---|---|---:|---:|---|
| `net.Listen` (`SOMAXCONN`) | IPv4 `127.0.0.1` | Go `net.DialTimeout` | **200** | `534 µs` | `op=dial syscall=connectex errno=10061 (WSAECONNREFUSED)` |
| `net.Listen` (`SOMAXCONN`) | IPv4 `127.0.0.1` | Raw Winsock `connect` | **200** | `2.037 s` | `errno=10061 (WSAECONNREFUSED)` |
| Raw `listen(h, 200 / 1024 / 4096 / SOMAXCONN)` | IPv4 `127.0.0.1` | Go `net.DialTimeout` | **All capped at 200** | `0–520 µs` | `connectex errno=10061` |
| Raw `listen(h, -1 / -100 / -200)` | IPv4 `127.0.0.1` | Go `net.DialTimeout` | **200** (lower clamp) | `0 µs` | `connectex errno=10061` |
| Raw `listen(h, -201 / -512 / -1024 / -4096)` | IPv4 `127.0.0.1` | Go / Raw Winsock | **201 / 512 / 1,024 / 4,096** | `0 µs` / `2.05 s` | `errno=10061` |
| `net.Listen` + second `SyscallConn().Control(Listen(-4096))` | IPv4 `127.0.0.1` | Go `net.DialTimeout` | **200** (returns `nil`, silently ignored) | `0 µs` | `connectex errno=10061` |
| `net.Listen("tcp6", "[::1]:0")` / dual-stack `net.Listen("tcp", ":0")` | IPv6 / dual-stack | Fail-fast `connect` | **200** (shared IPv4+IPv6 count) | — | `WSAECONNREFUSED (10061)` |
| Raw `AF_INET6(V6ONLY=0)` + `listen(-512)` | Dual-stack | Fail-fast `connect` | **512** (works for both `127.0.0.1` & `[::1]`) | — | `WSAECONNREFUSED (10061)` |

- **TCP MIB proof of active `RST`**: Measured via `iphlpapi.dll!GetTcpStatisticsEx`, sending 100 additional SYNs after filling the 200-slot queue produced `refused=100, delta_OutRsts=+100, delta_AttemptFails=+100, delta_RetransSegs=+0, delta_OutSegs=+200` (100 SYNs + 100 RSTs).
- **Re-calling `listen()` in plain Winsock does not work**: Outside Go `net`, calling `listen(SOMAXCONN)` followed by `listen(-4096)` (or `50 → -4096`, `-512 → -1024`) returns `0` (success) on the second call, yet the kernel queue cap stays **permanently locked at the first `listen()` value**.

### 2.3 Two-Process Connection Burst Matrix (Server and Client in Separate OS Processes)

Every single dial error across all runs was `op=dial syscall=connectex errno=10061 (WSAECONNREFUSED)` (zero `WSAETIMEDOUT`, zero `WSAEADDRINUSE`), occurring exclusively during the burst handshake phase:

| Server Configuration | Client Dialer | Concurrency `c` | In-Flight Cap `sem` | Failing Trials | OK / Err | Connect Latency P50 / P99 / Max |
|---|---|---:|---:|---:|---:|---|
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 64 | 64 | **0/5** | 320 / 0 | 0.53 / 1.80 / 2.44 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 256 | 64 | **5/5** | 1,065 / **215** | 0.52 / 2.93 / 4.34 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 512 | 64 | **5/5** | 1,359 / **1,201** | 1.51 / 15.46 / 20.40 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 1024 | 64 | **5/5** | 1,027 / **4,093** (79.9%) | 2.30 / 19.38 / 20.86 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 1024 | 1024 | **5/5** | 1,317 / **3,803** (74.3%) | 58.46 / 99.18 / 144.14 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Raw Winsock | 256 | 256 | 0/3 | 768 / 0 | 4.09 / **544.83** / 545.14 ms |
| Pure TCP `net.Listen` (`SOMAXCONN=200`) | Raw Winsock | 1024 | 1024 | 0/3 | 3,072 / 0 | **517.84** / **552.55** / 580.18 ms |
| HTTP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 256 | 64 | **5/5** | 1,017 / **263** | 2.03 / 20.51 / 21.12 ms |
| HTTP `net.Listen` (`SOMAXCONN=200`) | Go `net.Dial` | 1024 | 64 | **5/5** | 1,029 / **4,091** (79.9%) | 8.47 / 30.06 / 30.79 ms |
| HTTP `net.Listen` (`SOMAXCONN=200`) | Raw Winsock | 512 | 512 | 0/3 | 1,536 / 0 | 120.14 / **959.92** / 991.01 ms |
| HTTP `net.Listen` (`SOMAXCONN=200`) | Raw Winsock | 1024 | 1024 | 0/3 | 3,072 / 0 | **609.38** / **1,210.09** / 1,259.32 ms |
| Pure TCP **`SOMAXCONN_HINT(4096)`** | Go `net.Dial` | 64..1024 | 64 & `c` | **0/35** | **18,240 / 0** | `c=1024(sem=64)`: 19.12 / 85.55 / 114.25 ms |
| Pure TCP **`SOMAXCONN_HINT(4096)`** | Raw Winsock | 256..1024 | `c` | **0/9** | **5,376 / 0** | `c=1024`: **1.00 / 29.65** / 47.14 ms |
| HTTP **`SOMAXCONN_HINT(4096)`** | Go `net.Dial` | 64..1024 | 64 & `c` | **0/35** | **18,240 / 0** | `c=256(sem=64)`: 2.01 / 31.53 / 36.51 ms |
| **Multi-`AcceptEx(64)`** on `SOMAXCONN=200` | Go `net.Dial` | 256 | 256 | **0/5** | 1,280 / 0 | 62.28 / 311.95 / 319.95 ms |
| **Multi-`AcceptEx(64)`** on `SOMAXCONN=200` | Go `net.Dial` | 512 | 512 | **5/5** | 2,210 / **350** | 145.16 / 747.61 / 766.97 ms |
| **Multi-`AcceptEx(64)`** on `SOMAXCONN=200` | Go `net.Dial` | 1024 | 1024 | **5/5** | 1,587 / **3,533** | 188.72 / 460.13 / 777.24 ms |

- **Same-host non-`127/8` local interface comparison** (bypassing the `isloopback` `SIO_TCP_INITIAL_RTO` path in `src/net/fd_windows.go:138-164`, at `c=512`): `SOMAXCONN=200` produced P50/P99 of **`513.7 / 1,029.6 ms`**; switching to `SOMAXCONN_HINT(4096)` dropped it to **`4.3 / 8.2 ms`** (**125x P99 reduction**). *Note: same-host LAN IP traffic still routes through local `tcpip.sys`; cross-host Linux-client `RST` packet captures were not performed and are therefore intentionally omitted from the upstream issue's main claims.*

### 2.4 Chunked `Flusher.Flush()` Three-Way Comparison (Two-Process, `c=256`, 50k reqs, `HINT(4096)`)

| Handler Mode | Chunked on Wire | Server `P=20` RPS / P50 / P99 | Server `P=4` RPS / P50 / P99 |
|---|---|---|---|
| `/chunked-flush` (mid-body `Flush()`, forcing multiple `WSASend`s) | `true` | `106,828` / `1.18 ms` / `13.39 ms` | `86,816` / `2.80 ms` / `4.83 ms` |
| `/chunked-endflush` (single `Flush()` after writing body) | `true` | `125,809` (+17.8%) / `0.98 ms` / `14.31 ms` | `89,031` / `2.71 ms` / `5.31 ms` |
| `/chunked-noflush` (auto-buffered `Content-Length: 7`) | `false` | `166,412` (+55.8%) / `0.84 ms` / `8.62 ms` | `125,899` (+45.0%) / `1.84 ms` / `4.07 ms` |

---

## 3. Step 2: Source Code Audit, Controlled Experiments & Profiling Breakdown

### 3.1 Exact Source Code Locations (Go 1.27.4 / `golang/go` `master`)
- [`src/net/sock_windows.go:13-18`](https://github.com/golang/go/blob/master/src/net/sock_windows.go#L13-L18): `maxListenerBacklog()` unconditionally returns `syscall.SOMAXCONN` (`0x7fffffff`).
- [`src/net/sock_posix.go:158-170`](https://github.com/golang/go/blob/master/src/net/sock_posix.go#L158-L170): `listenStream()` runs `ctrlCtxFn` (158–163) → `syscall.Bind` (165–167) → `listenFunc` (168–170), so `ListenConfig.Control` cannot override the backlog passed to `listen`.
- [`src/net/main_windows_test.go:25-28`](https://github.com/golang/go/blob/master/src/net/main_windows_test.go#L25-L28) and [`src/net/internal/socktest/sys_windows.go:133-160`](https://github.com/golang/go/blob/master/src/net/internal/socktest/sys_windows.go#L133-L160): tests replace `listenFunc = sw.Listen` and forward `backlog` verbatim. Therefore, translating `SOMAXCONN` to `SOMAXCONN_HINT` must happen in `listenStream` before calling `listenFunc`, rather than hiding inside `hook_windows.go`.
- [`src/net/net.go:386-407`](https://github.com/golang/go/blob/master/src/net/net.go#L386-L407) and [`src/net/net_fake.go:845`](https://github.com/golang/go/blob/master/src/net/net_fake.go#L845): `listenerBacklog()` has external `//go:linkname` callers and internal assumptions that its return value is `> 0`.
- [`src/net/fd_windows.go:138-164`](https://github.com/golang/go/blob/master/src/net/fd_windows.go#L138-L164): `isloopback` sets `SIO_TCP_INITIAL_RTO` (`TCP_INITIAL_RTO_NO_SYN_RETRANSMISSIONS`), turning loopback backlog overflow from a ~2 s stall into immediate `errno=10061`.
- [`src/internal/poll/fd_windows.go:1135-1193`](https://github.com/golang/go/blob/master/src/internal/poll/fd_windows.go#L1135-L1193) + [`src/internal/poll/fd_mutex.go:26`](https://github.com/golang/go/blob/master/src/internal/poll/fd_mutex.go#L26): `FD.Accept` acquires exclusive `readLock` (at most one in-flight `AcceptEx` at a time); `net/fd_windows.go:197-225` + `net/tcpsock.go:287-306` serially run `WSASocket`, `AcceptEx`, `SO_UPDATE_ACCEPT_CONTEXT`, `CreateIoCompletionPort`, `SetFileCompletionNotificationModes`, `SetNoDelay`, and `SetKeepAliveConfig`.
- [`src/internal/poll/fd_windows.go:274-286`](https://github.com/golang/go/blob/master/src/internal/poll/fd_windows.go#L274-L286): Go 1.27 (`CL 753560`) added `readPinner`/`writePinner` pinning the 48-byte `operationPool` object and I/O buffer on every overlapped operation.
- [`src/runtime/netpoll_windows.go:190-193`](https://github.com/golang/go/blob/master/src/runtime/netpoll_windows.go#L190-L193): `n := len(entries) / int(gomaxprocs); if n < 8 { n = 8 }`.

### 3.2 Experiment A Deep-Dive: `AF_UNIX` 5x Scaling & Real Kernel NonPagedPool Cost

1. **`AF_UNIX` Capacity Probe (Refuting Option A, Establishing Option B)**:
   Windows `afunix.sys` multiplies the effective `listen` backlog by **5x** (overflow fails with `errno=10055 WSAENOBUFS`):
   - `backlog=0 → 5`, `1 → 5`, `5 → 25`, `10 → 50`, `50 → 250`, `200 → 1,000`, `500 → 1,000`, `SOMAXCONN → 1,000`, `-1 / -5 / -200 → 1,000`, `-512 / -4096 / -65535 → >1,200` (extrapolated to silently expand `-4096` to `~20,480`).
   - Microsoft documents `SOMAXCONN_HINT` exclusively for the Microsoft TCP/IP service provider. Option A (returning `-4096` directly from `maxListenerBacklog()`) would silently expand `AF_UNIX` queues by ~20x and break the `listenerBacklog() > 0` invariant. **Option B** restricts negative hint translation to `AF_INET`/`AF_INET6`, eliminating both risks.

2. **Real Kernel NonPagedPool Memory Cost (`GetProcessMemoryInfo` vs System-Wide `GetPerformanceInfo().KernelNonpaged`)**:
   - **1,000 idle TCP listeners**: Process `QuotaNonPagedPoolUsage` delta was `+482 KiB` (`SOMAXCONN`) vs `+515 KiB` (`HINT(4096)`) vs `+515 KiB` (`HINT(65535)`) — **no upfront per-slot allocation when idle**.
   - **Saturated unaccepted queue (important correction: process quota only tracks ~1.1 KiB/conn of AFD handle overhead, whereas TCP TCBs and receive buffers reside in system-wide `KernelNonpaged`)**:

| Queue Setting | Payload Sent per Queued Conn | Process `QuotaNonPagedPoolUsage` Delta | **System-Wide `KernelNonpaged` Actual Delta** |
|---|---:|---:|---:|
| `SOMAXCONN` (200) | `0 B` / `64 KiB` | `+209.5 KiB` / `+241.9 KiB` | `+1.24 MiB` / **`+13.53 MiB`** |
| `HINT(4096)` (4,096) | `0 B` | `+4,290.9 KiB` | **`+12.70 MiB`** |
| `HINT(4096)` (4,096) | `4 KiB` (`16 MiB` total payload) | `+4,631.3 KiB` | **`+29.13 MiB`** |
| `HINT(4096)` (4,096) | `64 KiB` (`256 MiB` full window) | `+4,978.3 KiB` | **`+260.21 MiB`** |
| `HINT(65535)` (extrapolated) | `64 KiB` (full window) | ~`+79 MiB` | **~`4.1+ GiB` / listener (high DoS exposure)** |

   These measurements provide a concrete memory/security justification for choosing **`4096` instead of `65535`**, while matching Linux 5.4+'s default `somaxconn = 4096`.

### 3.3 Experiment B: Steady-State Tail Latency Breakdown (Oversubscribed vs Isolated P-Cores + Profiling)

#### (a) Physical Core Isolation Comparison (Refuting Oversubscribed `gcshrinkstackoff=1` Misattribution)
Two-process, QPC timing, `c=1024`, 200k reqs, warmed up, `SOMAXCONN_HINT(4096)`:

| Topology & Config | RPS | P50 | **P99 (2-run mean)** | P99.9 | Takeaway |
|---|---:|---:|---:|---:|---|
| **Oversubscribed** (Server `P=20` + Client `P=8`, 28 Ps on 20 hybrid threads) `GOGC=100` | 216.6k | 4.29 ms | `15.10 ms` (14.98 / 15.21) | ~25 ms | Baseline includes 28P/20T lock convoying |
| **Oversubscribed** `GODEBUG=gcshrinkstackoff=1` | 211.5k | 4.64 ms | `12.48 ms` (**-17.3%**) | ~18 ms | **Artifact**: only masked oversubscribed `stackpool` lock contention |
| **Oversubscribed** `GOGC=off` | 211.9k | 4.78 ms | `6.61 ms` (-56.2%) | ~11 ms | Large drop once GC is disabled |
| **Isolated P-cores** (Server `P=8` on CPU `0..7`, Client `P=4` on CPU `8..15`) `GOGC=100` | **157.2k** | 6.31 ms | **`11.42 ms`** (10.48 / 12.36) | — | `numGC=45-47`, `pauseTotal=15.3-15.8 ms` |
| **Isolated P-cores** `GODEBUG=gcshrinkstackoff=1` | 141.1k (-10.2%) | — | **`13.28 ms` (+16.3% regression!)** | up to 64.08 ms | **Sign completely flips** — refutes stack-shrinking blame |
| **Isolated P-cores** `GOGC=off` | 156.2k | — | **`8.53 ms` (-25.3%)** | 9.55–9.86 ms | True GC contribution is **`2.89 ms` (25.3%)** |
| **Isolated P-cores** minimal `raw net.Conn` (`GOGC=100`) | **170.5k** | 5.93 ms | **`7.70 ms`** (7.46 / 7.93) | — | Within **`0.83 ms`** of GC-off `net/http` |

#### (b) `GOMAXPROCS` Sweep (`c=1024`, 200k reqs, `std-http`, `GOGC=100`, Client `P=8`)
- `P=1`: 45.1k rps / P99 `31.53 ms`; `P=2`: 76.1k / `18.90 ms`; `P=4`: 120.8k / `14.71 ms`; **`P=8`: 190.7k / P99 `9.11 ms`**; **`P=12`: 227.2k / P99 `10.15 ms`**; `P=20`: 176.5k / P99 `20.79 ms` (sharp degradation when 28 Ps oversubscribe 20 hybrid threads).

#### (c) `pprof` / `runtime/trace` / `gctrace` Summary (600k reqs, `c=1024`)
- **Allocs (`std_p20`)**: `1,319.36 MB` total, `12.35M` allocations ≈ **`2,199 B/req`, `20.6 allocs/req`** (`readMIMEHeader` 20.28%, `Header.Clone` 18.31%, `MIMEHeader.Set` 15.28%, `readRequest` 14.22%, `context.WithCancel` 9.13%, `startBackgroundRead` 5.04%).
- **gctrace (`std_p20` vs `std_p8`)**: `118` GCs in `3.1 s` (`38 GCs/s`); `std_p20` STW P50 `0.55 ms` / max `2.12 ms` / sum `71.4 ms`, Mark Assist CPU **`2,063.4 ms`**; `std_p8` STW sum dropped to `30.6 ms` and Mark Assist CPU to `687.2 ms`.
- **CPU / Mutex / Block / Trace (`std_p20` vs `std_p8` vs `raw_p20`)**:
  - `runtime.lock2` reached `30.92%` in `std_p20` (dropping 11x to `2.82%` in `std_p8`), while `runtime.netpoll` stayed at `1.28%–1.65%`.
  - `90.82%` (`11.32 s`) of `block.prof` came from `net/http.(*connReader).abortPendingRead` → `Cond.Wait` (cancelling `backgroundRead` via `CancelIoEx`); `trace -pprof=sync` showed `90.25%` in `gcMarkDone` and `7.03%` in `abortPendingRead`.
  - Missing zero-alloc mapping for `ERROR_OPERATION_ABORTED (995)` in `WSAGetOverlappedResult` (`zsyscall_windows.go:26-37`): a `/yield` control test pushing `CancelIoEx` hit rate from `~16%` to `~94%` added only `+0.78 allocs/req` and did not raise P99 under isolated-core `GOGC=off` (`7.77 vs 8.53 ms`), confirming it is a minor overhead.
- **Go 1.27 `CL 753560` (`runtime.Pinner`) `span.speciallock` Microbenchmark**:
  - In `raw_p20` CPU profiles, `runtime.setPinned` took **`5.26%`** of total CPU (`73.9%` of which sat in `runtime.lock`).
  - Parallel microbenchmark (`pinner_windows_test.go`):
    - Shared 48-byte `mspan` across Ps: `P=1` `47.35 ns/op` → `P=16` `66.14 ns/op` → `P=20` **`58.84 ns/op` (negative scaling)**.
    - Isolated 8 KiB `mspan` per P: `P=1` `46.48 ns/op` → `P=16` `6.262 ns/op` → `P=20` **`5.491 ns/op` (10.7x faster)**.

---

## 4. Step 3: Upstream Precedents & Cross-Ecosystem Comparison

| Precedent / Repository | Status & Date | Relevance & Current Context |
|---|---|---|
| **`golang/go#39000`** | OPEN (2020-05) | Originally reported Windows's `SOMAXCONN = 200` cap. Ian Lance Taylor asked at the time: *"So what if always use `SOMAXCONN_HINT(65535)`? Would it have any negative consequences?"* It stalled because: (1) in 2020 Go still supported Windows 7 / Server 2008 R2 (which lacked `SOMAXCONN_HINT`); (2) flood/memory costs were unquantified; (3) discussion pivoted to adding a `ListenConfig.Backlog` API (CL 233577, never merged). **Go 1.21 (2023-08) dropped Windows 7/8/Server 2012** (minimum OS is Windows 10 / Server 2016, with `#84296` proposing Win10 1809 for Go 1.29), removing the historical OS-compatibility blocker. |
| **`golang/go#23366` / CL 495875** | MERGED (Go 1.21) | Added `SIO_TCP_INITIAL_RTO` zero-SYN-retransmission on loopback dials. **Should not be reverted** — it works as intended; raising the server-side 200 cap eliminates the collision. |
| **`golang/go#63549` / CL 535475** | MERGED (Go 1.22) | Only updated the comment in `sock_windows.go` citing MSDN's "reasonable maximum value" and .NET's parameterless `Socket.Listen()` (verified `.NET` `Socket.cs:1014` passes `int.MaxValue`, hitting the same 200 cap, whereas Kestrel defaults to `Backlog = 512`). Full Gerrit search confirmed **no prior CL ever changed `sock_windows.go` to `SOMAXCONN_HINT`**. |
| **`golang/go#20960`** | OPEN (2017) | High-load connection resets on Windows; already mentions `SOMAXCONN`. |
| **`golang/go#67990`** / **`#79002`** | CLOSED (2024) / OPEN (2026) | `#67990` declined exporting `listenerBacklog()`; `#79002` proposes raising the Linux fallback constant `syscall.SOMAXCONN` to `4096` to match Linux 5.4+. |
| **`//go:linkname listenerBacklog` External Audit** | Audited 3 repos | `database64128/tfo-go` removed the linkname; `sagernet/tfo-go` uses Linux constant `4096` and does not call it on Windows; `metacubex/tfo-go` only uses it in `sockopt_linux.go:29`. Even so, Option B keeps `listenerBacklog()` returning positive `syscall.SOMAXCONN` (`0x7fffffff`), ensuring zero breakage. |
| **Windows `AcceptEx` / IOCP Precedents** | Audited | `AcceptEx` (`#3256`/`#4296`/`#6987`/`#23375`/`#41251`/`#54212`) has no open multi-`AcceptEx` performance proposal; IOCP history (`#7635`/`#37957`/`#44343`/`#58870`/`#77142`/`#77975`). |
| **Cross-Ecosystem References** | Source-verified | **OpenJDK** (`src/java.base/windows/native/libnio/ch/Net.c:175-187`) explicitly translates `if (backlog > 200) { backlog = SOMAXCONN_HINT(backlog); }`; `libuv` uses positive values + multiple `AcceptEx`; CPython clamps negative values to 0. |

---

## 5. Step 4: Red-Team Review & Cross-SKU CI Verification

Two rounds of independent adversarial review closed five critical gaps:
1. Corrected process-level `QuotaNonPagedPoolUsage` (`+4.5 MiB`) under-reporting system-wide `KernelNonpaged` (`+29.13 / +260.21 MiB`);
2. Used physically isolated P-cores to flip and refute the oversubscription-induced `gcshrinkstackoff=1` misattribution;
3. Proved `AF_UNIX` 5x scaling up to 1,200 pending connections, upgrading the fix from Option A to **Option B**;
4. Fixed the minimal reproducer to avoid `os.NewFile` calling `CloseHandle` on a Winsock `SOCKET`;
5. Scoped upstream issue claims strictly to verified measurements (excluding same-host LAN IP probes from cross-machine assertions).

### Completed GitHub Actions Cross-SKU & `gotip` Patch Regression Verification
Public CI run: [Actions Run #52677916978](https://github.com/haloka/go-windows-tcp-backlog/actions/runs/52677916978) (5/5 jobs passed against `golang/go` `master` commit `7e6bb52768a80e5a21fb3d2f7ec7d33cd06131a5`):
1. **Windows Server 2022 Datacenter** (`21H2`, Build `20348.6019`, `go1.27.5`, default empty `AFD\Parameters`): All 18 rows of `TestWindowsSKUProbe` matched Windows 11 100% (IPv4/IPv6/dual-stack capped at 200, second `listen(-4096)` silently ignored, `AF_UNIX` scaled 5x). Two-process `c=1024` bursts failed 3/3 trials on `default` (1,871/3,072 = 60.9% `errno=10061`) vs 0/3 failures on `hint4096` (3,072/3,072 passed). Building `go1.28-devel_7e6bb527` with Option B passed `TestListenBacklog (0.00s)`, `TestTCPListenerBacklog (0.04s)`, `go test -short -count=1 net (8.787s)`, and `TestWindowsDefaultListenBacklog (0.09s)`.
2. **Windows Server 2025 Datacenter** (`24H2`, Build `26100.34034`, `go1.27.5`, default empty `AFD\Parameters`): All 18 probe rows matched 100%; two-process `c=1024` bursts failed 3/3 trials on `default` (1,861/3,072 = 60.6% `errno=10061`) vs 0/3 failures on `hint4096` (3,072/3,072 passed). Patched `go1.28-devel_7e6bb527` passed `TestListenBacklog (0.00s)`, `TestTCPListenerBacklog (0.03s)`, `go test -short -count=1 net (6.414s)`, and `TestWindowsDefaultListenBacklog (0.07s)`.
3. **Ubuntu Linux (`ubuntu-latest`)**: Patched `go1.28-devel_7e6bb527` passed `go test -short -count=1 net` in **`3.548s`**, confirming zero Unix regression.

### Separate Follow-Up Track (Strictly Split from This Backlog Issue)
- **Go 1.26 vs Go 1.27 (`CL 753560` `runtime.Pinner`) end-to-end real socket I/O A/B benchmark**: tracked separately as an independent runtime performance investigation.
