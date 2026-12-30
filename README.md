# go-windows-tcp-backlog

Independent root-cause analysis, minimal reproducers, Windows Server SKU verification CI, and standard-library fix proposal for Go's default TCP listen backlog (`SOMAXCONN` -> 200 cap) on Windows.

## Upstream Milestone Tracker

| Stage | Status | Reference |
|---|---|---|
| Local Windows 11 RCA & 2-Process Benchmarks | Completed | [REPORT.md](./REPORT.md) |
| Windows Server 2022 & 2025 CI Verification + `gotip` Regression | **Completed (5/5 PASS)** | [Actions Run #52677916978](https://github.com/haloka/go-windows-tcp-backlog/actions/runs/52677916978) / [#52678833198](https://github.com/haloka/go-windows-tcp-backlog/actions/runs/52678833198) |
| Upstream `golang/go` Issue | **Opened** | [golang/go#84519](https://github.com/golang/go/issues/84519) ([draft](./UPSTREAM_ISSUE_DRAFT.md)) |
| Upstream Gerrit CL (Option B) | Ready once direction confirmed | [stdlib_option_b.patch](./stdlib_option_b.patch) |

## Verified Across 3 Windows SKUs + Linux (`gotip`)

Every probe row (IPv4, IPv6, dual-stack, plain Winsock re-`listen`, and `AF_UNIX` 5x scaling) reproduced **identically** on Windows 11 Workstation, Windows Server 2022 Datacenter, and Windows Server 2025 Datacenter (with default `AFD\Parameters`):

| OS / Build | Unpatched Go | Default `net.Listen` Cap (IPv4 / IPv6 / Dual-Stack) | `AF_UNIX` (`5 / SOMAXCONN / -4096`) | 2-Proc TCP Burst `c=1024` (`default` vs `hint4096`) | Patched `go1.28-devel_7e6bb527` |
|---|---|---|---|---|---|
| **Windows 11 Workstation** (`10.0.26200.0`) | `go1.27.4` | **200 / 200 / 200** (`10061`) | `25 / 1,000 / >1,200` | `4,093/5,120` err vs **0 err** | — (verified on Server CI) |
| **Windows Server 2022 Datacenter** (`20348.6019`) | `go1.27.5` | **200 / 200 / 200** (`10061`) | `25 / 1,000 / >1,200` | `1,871/3,072` err (60.9%) vs **0/3,072** | `ok net 8.787s`, repro **PASS** |
| **Windows Server 2025 Datacenter** (`26100.34034`) | `go1.27.5` | **200 / 200 / 200** (`10061`) | `25 / 1,000 / >1,200` | `1,861/3,072` err (60.6%) vs **0/3,072** | `ok net 6.414s`, repro **PASS** |
| **Ubuntu Linux** (`ubuntu-latest`) | — | — | — | — | `ok net 3.548s` |

## Summary

On Windows, Go's `net.maxListenerBacklog()` in `src/net/sock_windows.go` returns `syscall.SOMAXCONN` (`0x7fffffff`). Across Windows 11, Windows Server 2022, and Windows Server 2025, Winsock / `tcpip.sys` caps `SOMAXCONN` and any positive backlog `> 200` at **200** for IPv4, IPv6, and dual-stack TCP listeners.

- **Go loopback clients (`127.0.0.0/8`, `::1`)** fail immediately (`<1 ms`) with `WSAECONNREFUSED (10061)` on bursts `> 200` due to `SIO_TCP_INITIAL_RTO` (`#23366`).
- **Non-Go / raw Winsock clients** experience `500 ms - 1,250 ms` connect stalls or ~2 s failures.
- **Proposed Fix (Option B)**: Keep `maxListenerBacklog()` returning `syscall.SOMAXCONN` (zero change to `AF_UNIX` or `//go:linkname listenerBacklog` callers) and add a `listenBacklog(family, backlog)` helper called in `netFD.listenStream` that translates `SOMAXCONN` to `SOMAXCONN_HINT(4096)` (`-4096`) **only for `AF_INET` and `AF_INET6`**, leaving `AF_UNIX` completely unchanged (`afunix.sys` scales backlog by 5x).

## Repository Contents

- [`go.mod`](./go.mod) & [`doc.go`](./doc.go) — Zero-dependency Go 1.25 module (with untagged `doc.go` so `go test ./...` / `go vet ./...` succeed on non-Windows platforms).
- [`backlog_windows_test.go`](./backlog_windows_test.go) — Minimal, zero-dependency `go test` reproducer comparing default `net.Listen` vs `SOMAXCONN_HINT(4096)`.
- [`sku_probe_windows_test.go`](./sku_probe_windows_test.go) — Exact pending-connection capacity probe across IPv4 (up to 4,500), IPv6, dual-stack, plain Winsock re-`listen`, and `AF_UNIX`.
- [`cmd/winnetbench/main.go`](./cmd/winnetbench/main.go) — Two-process TCP burst & HTTP/1.1 Keep-Alive / Chunked load harness (QPC timing, CPU affinity mask, Winsock errno breakdown, pprof/trace).
- [`pinner_windows_test.go`](./pinner_windows_test.go) — Separate microbenchmark isolating Go 1.27 `CL 753560` (`runtime.Pinner`) `span.speciallock` contention (kept strictly out of the backlog Issue).
- [`REPORT.md`](./REPORT.md) — Complete root-cause analysis report with control-variable tables, kernel NonPagedPool measurements, and profiling breakdown.
- [`UPSTREAM_ISSUE_DRAFT.md`](./UPSTREAM_ISSUE_DRAFT.md) — Ready-to-file English `golang/go` Issue text (updated with Windows Server 2022/2025 & `gotip` CI results).
- [`stdlib_option_b.patch`](./stdlib_option_b.patch) — Unified diff preview against `golang/go` `master` (includes unit test `TestListenBacklog` and integration test `TestTCPListenerBacklog`).
- [`.github/workflows/verify-backlog.yml`](./.github/workflows/verify-backlog.yml) — GitHub Actions workflow verifying `windows-2022`, `windows-2025`, and `ubuntu-latest`.
- [`LICENSE`](./LICENSE) — MIT License.

## Quick Local Run (Windows, Go 1.25+)

```powershell
# Minimal reproducer (fails at 200/300 on default net.Listen, passes 300/300 with SOMAXCONN_HINT(4096)):
go test -v -count=1 -run TestWindowsDefaultListenBacklog .

# Full SKU capacity probe (IPv4 / IPv6 / dual-stack / re-listen / AF_UNIX):
go test -v -count=1 -run TestWindowsSKUProbe .
```
