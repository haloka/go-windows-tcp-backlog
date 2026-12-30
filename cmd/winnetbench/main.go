//go:build windows

// winnetbench is a standalone, zero-dependency two-process benchmark and diagnostic
// harness for Windows TCP / HTTP/1.1 connection bursts and steady-state tail latency.
//
// Examples:
//
//	# Start server (default net.Listen vs SOMAXCONN_HINT(4096) vs raw net.Conn):
//	winnetbench -role server -mode http -backlog default -addr 127.0.0.1:18080 -affinity 0x00FF -procs 8
//	winnetbench -role server -mode http -backlog hint4096 -addr 127.0.0.1:18080 -cpuprof cpu.prof -memprof mem.prof
//
//	# Run burst dial test from a separate OS process:
//	winnetbench -role client -mode burst-tcp -addr 127.0.0.1:18080 -c 1024 -sem 64 -trials 5
//
//	# Run steady-state Keep-Alive or Chunked (flush/endflush/noflush) load test:
//	winnetbench -role client -mode http-load -addr 127.0.0.1:18080 -path /ping -c 1024 -reqs 200000 -affinity 0xFF00 -procs 4
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var (
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procQueryPerfCounter   = modKernel32.NewProc("QueryPerformanceCounter")
	procQueryPerfFreq      = modKernel32.NewProc("QueryPerformanceFrequency")
	procGetCurrentProcess  = modKernel32.NewProc("GetCurrentProcess")
	procSetProcessAffinity = modKernel32.NewProc("SetProcessAffinityMask")
	modWs2_32              = syscall.NewLazyDLL("ws2_32.dll")
	procWSASocketW         = modWs2_32.NewProc("WSASocketW")
	qpcFreq                int64
)

func init() {
	_, _, _ = procQueryPerfFreq.Call(uintptr(unsafe.Pointer(&qpcFreq)))
}

func qpcNow() int64 {
	var c int64
	_, _, _ = procQueryPerfCounter.Call(uintptr(unsafe.Pointer(&c)))
	return c
}

func qpcSinceUs(start int64) float64 {
	if qpcFreq == 0 {
		return 0
	}
	return float64(qpcNow()-start) * 1e6 / float64(qpcFreq)
}

// setAffinity restricts the current process to the specified single-group
// Windows affinity mask (up to 64 logical CPUs in the process's primary group).
func setAffinity(maskStr string) {
	if maskStr == "" {
		return
	}
	mask, err := strconv.ParseUint(maskStr, 0, 64)
	if err != nil || mask == 0 {
		fmt.Fprintf(os.Stderr, "invalid -affinity %q: %v\n", maskStr, err)
		os.Exit(2)
	}
	h, _, _ := procGetCurrentProcess.Call()
	r1, _, e1 := procSetProcessAffinity.Call(h, uintptr(mask))
	if r1 == 0 {
		fmt.Fprintf(os.Stderr, "SetProcessAffinityMask(0x%x): %v\n", mask, e1)
		os.Exit(2)
	}
}

// listenWithBacklog creates a TCP listener with an explicit Winsock backlog
// (e.g., -4096 for SOMAXCONN_HINT(4096)) and wraps it via net.FileListener
// (Windows support requires Go 1.25+).
func listenWithBacklog(addr string, backlog int) (net.Listener, error) {
	if backlog == 0 {
		return net.Listen("tcp4", addr)
	}
	tcpAddr, err := net.ResolveTCPAddr("tcp4", addr)
	if err != nil {
		return nil, err
	}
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
		return nil, fmt.Errorf("WSASocketW: %w", e1)
	}
	sa := &syscall.SockaddrInet4{Port: tcpAddr.Port}
	if ip4 := tcpAddr.IP.To4(); ip4 != nil {
		copy(sa.Addr[:], ip4)
	}
	if err := syscall.Bind(h, sa); err != nil {
		_ = syscall.Closesocket(h)
		return nil, fmt.Errorf("bind: %w", err)
	}
	if err := syscall.Listen(h, backlog); err != nil {
		_ = syscall.Closesocket(h)
		return nil, fmt.Errorf("listen(%d): %w", backlog, err)
	}
	// Wrap via os.NewFile solely to hand the handle to net.FileListener (which
	// duplicates it via WSADuplicateSocketW). We close f synchronously right
	// away to clear f.file's finalizer and avoid double-closing a recycled handle.
	// Note: os.NewFile's Close invokes CloseHandle rather than Closesocket on the
	// temporary handle — one of the pitfalls documented in UPSTREAM_ISSUE_DRAFT.md
	// explaining why net.FileListener is not a clean user-space workaround.
	f := os.NewFile(uintptr(h), "hint-socket")
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("net.FileListener: %w", err)
	}
	return ln, nil
}

func runServer(mode, addr, backlogMode, cpuProf, memProf, tracePath string, mutexRate, blockRate int, duration time.Duration) {
	if mutexRate > 0 {
		runtime.SetMutexProfileFraction(mutexRate)
	}
	if blockRate > 0 {
		runtime.SetBlockProfileRate(blockRate)
	}
	if cpuProf != "" {
		f, err := os.Create(cpuProf)
		if err != nil {
			fmt.Fprintf(os.Stderr, "create cpuprof: %v\n", err)
			os.Exit(1)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			fmt.Fprintf(os.Stderr, "start cpuprof: %v\n", err)
			os.Exit(1)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}
	if tracePath != "" {
		f, err := os.Create(tracePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "create trace: %v\n", err)
			os.Exit(1)
		}
		if err := trace.Start(f); err != nil {
			_ = f.Close()
			fmt.Fprintf(os.Stderr, "start trace: %v\n", err)
			os.Exit(1)
		}
		defer func() {
			trace.Stop()
			_ = f.Close()
		}()
	}

	var backlog int
	switch backlogMode {
	case "default":
		backlog = 0
	case "hint4096":
		backlog = -4096
	case "hint65535":
		backlog = -65535
	default:
		v, err := strconv.Atoi(backlogMode)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid -backlog %q\n", backlogMode)
			os.Exit(2)
		}
		backlog = v
	}

	ln, err := listenWithBacklog(addr, backlog)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}
	defer ln.Close()
	fmt.Printf("READY addr=%s mode=%s backlog=%s procs=%d\n", ln.Addr().String(), mode, backlogMode, runtime.GOMAXPROCS(0))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	switch mode {
	case "tcp":
	tcpAcceptLoop:
		for {
			c, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					break tcpAcceptLoop
				}
				time.Sleep(time.Millisecond)
				continue
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var buf [64]byte
				_, _ = conn.Read(buf[:])
			}(c)
		}
	case "raw-http":
		resp := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 4\r\n\r\npong")
		headerEnd := []byte("\r\n\r\n")
	rawAcceptLoop:
		for {
			c, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					break rawAcceptLoop
				}
				time.Sleep(time.Millisecond)
				continue
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var buf [4096]byte
				var acc []byte
				for {
					n, err := conn.Read(buf[:])
					if err != nil || n == 0 {
						return
					}
					acc = append(acc, buf[:n]...)
					for {
						idx := bytes.Index(acc, headerEnd)
						if idx < 0 {
							break
						}
						acc = acc[idx+len(headerEnd):]
						if _, err := conn.Write(resp); err != nil {
							return
						}
					}
					if len(acc) == 0 {
						acc = acc[:0]
					}
				}
			}(c)
		}
	case "http":
		mux := http.NewServeMux()
		mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", "4")
			_, _ = w.Write([]byte("pong"))
		})
		mux.HandleFunc("/yield", func(w http.ResponseWriter, r *http.Request) {
			runtime.Gosched()
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", "4")
			_, _ = w.Write([]byte("pong"))
		})
		mux.HandleFunc("/chunked-flush", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/plain")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("ck:"))
			if fl != nil {
				fl.Flush()
			}
			if len(b) > 0 {
				_, _ = w.Write(b)
			} else {
				_, _ = w.Write([]byte("ok"))
			}
		})
		mux.HandleFunc("/chunked-endflush", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/plain")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("ck:"))
			if len(b) > 0 {
				_, _ = w.Write(b)
			} else {
				_, _ = w.Write([]byte("ok"))
			}
			if fl != nil {
				fl.Flush()
			}
		})
		mux.HandleFunc("/chunked-noflush", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("ck:"))
			if len(b) > 0 {
				_, _ = w.Write(b)
			} else {
				_, _ = w.Write([]byte("ok"))
			}
		})
		srv := &http.Server{Handler: mux}
		if err := srv.Serve(ln); err != nil && ctx.Err() == nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			fmt.Fprintf(os.Stderr, "http.Serve: %v\n", err)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown server mode %q\n", mode)
		os.Exit(2)
	}

	if memProf != "" {
		runtime.GC()
		f, err := os.Create(memProf)
		if err == nil {
			_ = pprof.WriteHeapProfile(f)
			_ = f.Close()
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("SERVER_MEM numGC=%d pauseTotalMs=%.2f totalAllocMiB=%.2f mallocs=%d\n",
		ms.NumGC, float64(ms.PauseTotalNs)/1e6, float64(ms.TotalAlloc)/(1024*1024), ms.Mallocs)
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func classifyDialErr(err error) string {
	var opErr *net.OpError
	var sysErr *os.SyscallError
	var errno syscall.Errno
	op, sc := "unknown", "unknown"
	if errors.As(err, &opErr) {
		op = opErr.Op
	}
	if errors.As(err, &sysErr) {
		sc = sysErr.Syscall
	}
	if errors.As(err, &errno) {
		return fmt.Sprintf("op=%s syscall=%s errno=%d", op, sc, uint32(errno))
	}
	return fmt.Sprintf("op=%s err=%v", op, err)
}

func runBurstClient(addr string, c, sem, trials int, dialTimeout time.Duration) {
	if sem <= 0 || sem > c {
		sem = c
	}
	failTrials := 0
	totalOK, totalErr := 0, 0
	errBreakdown := make(map[string]int)
	var allOKLatUs []float64

	for tr := 1; tr <= trials; tr++ {
		gate := make(chan struct{}, sem)
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		conns := make([]net.Conn, 0, c)
		trialOK, trialErr := 0, 0

		for i := 0; i < c; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				gate <- struct{}{}
				t0 := qpcNow()
				conn, err := net.DialTimeout("tcp4", addr, dialTimeout)
				latUs := qpcSinceUs(t0)
				<-gate
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					trialErr++
					errBreakdown[classifyDialErr(err)]++
					return
				}
				trialOK++
				allOKLatUs = append(allOKLatUs, latUs)
				conns = append(conns, conn)
			}()
		}
		close(startGate)
		wg.Wait()

		for _, conn := range conns {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
			_ = conn.Close()
		}
		if trialErr > 0 {
			failTrials++
		}
		totalOK += trialOK
		totalErr += trialErr
		time.Sleep(150 * time.Millisecond)
	}

	slices.Sort(allOKLatUs)
	fmt.Printf("BURST addr=%s c=%d sem=%d trials=%d failTrials=%d/%d ok=%d err=%d okLatMs(p50=%.2f p99=%.2f max=%.2f)\n",
		addr, c, sem, trials, failTrials, trials, totalOK, totalErr,
		percentile(allOKLatUs, 0.50)/1000, percentile(allOKLatUs, 0.99)/1000, percentile(allOKLatUs, 1.0)/1000)
	for k, v := range errBreakdown {
		fmt.Printf("  ERR_CODE count=%d %s\n", v, k)
	}
}

func runHTTPLoadClient(addr, path string, c, totalReqs int, warmup bool, dialTimeout time.Duration) {
	reqBytes := []byte(fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive\r\n\r\n", path, addr))
	if strings.Contains(path, "chunked") {
		reqBytes = []byte(fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 4\r\nConnection: keep-alive\r\n\r\ntest", path, addr))
	}

	conns := make([]net.Conn, c)
	readers := make([]*bufio.Reader, c)
	var dialErrs atomic.Int64
	var errMu sync.Mutex
	errMap := make(map[string]int)

	var dialWG sync.WaitGroup
	for i := 0; i < c; i++ {
		dialWG.Add(1)
		go func(idx int) {
			defer dialWG.Done()
			conn, err := net.DialTimeout("tcp4", addr, dialTimeout)
			if err != nil {
				dialErrs.Add(1)
				errMu.Lock()
				errMap[classifyDialErr(err)]++
				errMu.Unlock()
				return
			}
			conns[idx] = conn
			readers[idx] = bufio.NewReaderSize(conn, 4096)
		}(i)
	}
	dialWG.Wait()

	defer func() {
		for _, conn := range conns {
			if conn != nil {
				if tc, ok := conn.(*net.TCPConn); ok {
					_ = tc.SetLinger(0)
				}
				_ = conn.Close()
			}
		}
	}()

	const ioTimeout = 10 * time.Second
	doOne := func(conn net.Conn, br *bufio.Reader) error {
		_ = conn.SetDeadline(time.Now().Add(ioTimeout))
		if _, err := conn.Write(reqBytes); err != nil {
			return err
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if copyErr != nil {
			return copyErr
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
		}
		return nil
	}

	var warmErrs atomic.Int64
	if warmup {
		var warmWG sync.WaitGroup
		for i := 0; i < c; i++ {
			if conns[i] == nil {
				continue
			}
			warmWG.Add(1)
			go func(idx int) {
				defer warmWG.Done()
				if err := doOne(conns[idx], readers[idx]); err != nil {
					warmErrs.Add(1)
				}
			}(i)
		}
		warmWG.Wait()
	}

	var rem atomic.Int64
	rem.Store(int64(totalReqs))
	var okReqs, reqErrs atomic.Int64
	perWorker := make([][]float64, c)

	tStart := qpcNow()
	var wg sync.WaitGroup
	for i := 0; i < c; i++ {
		if conns[i] == nil {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			local := make([]float64, 0, totalReqs/c+32)
			for {
				if rem.Add(-1) < 0 {
					break
				}
				t0 := qpcNow()
				if err := doOne(conns[idx], readers[idx]); err != nil {
					reqErrs.Add(1)
					break
				}
				local = append(local, qpcSinceUs(t0))
				okReqs.Add(1)
			}
			perWorker[idx] = local
		}(i)
	}
	wg.Wait()
	elapsedSec := qpcSinceUs(tStart) / 1e6

	all := make([]float64, 0, totalReqs)
	for _, s := range perWorker {
		all = append(all, s...)
	}
	slices.Sort(all)
	var rps float64
	if elapsedSec > 0 {
		rps = float64(okReqs.Load()) / elapsedSec
	}
	fmt.Printf("HTTP_LOAD addr=%s path=%s c=%d warmup=%v ok=%d dialErr=%d warmErr=%d reqErr=%d rps=%.0f latMs(p50=%.2f p95=%.2f p99=%.2f p999=%.2f max=%.2f)\n",
		addr, path, c, warmup, okReqs.Load(), dialErrs.Load(), warmErrs.Load(), reqErrs.Load(), rps,
		percentile(all, 0.50)/1000, percentile(all, 0.95)/1000,
		percentile(all, 0.99)/1000, percentile(all, 0.999)/1000, percentile(all, 1.0)/1000)
	for k, v := range errMap {
		fmt.Printf("  DIAL_ERR count=%d %s\n", v, k)
	}
}

func main() {
	role := flag.String("role", "server", "server | client")
	mode := flag.String("mode", "http", "server: tcp|http|raw-http; client: burst-tcp|http-load")
	addr := flag.String("addr", "127.0.0.1:18080", "listen or target address")
	backlog := flag.String("backlog", "default", "default | hint4096 | hint65535 | integer")
	path := flag.String("path", "/ping", "HTTP path (/ping, /yield, /chunked-flush, /chunked-endflush, /chunked-noflush)")
	c := flag.Int("c", 256, "concurrency (> 0)")
	sem := flag.Int("sem", 64, "max concurrent in-flight dials for burst-tcp")
	trials := flag.Int("trials", 5, "number of burst trials (> 0)")
	reqs := flag.Int("reqs", 100000, "total requests for http-load (> 0)")
	warmup := flag.Bool("warmup", true, "run 1 warmup request per connection before timing")
	procs := flag.Int("procs", 0, "GOMAXPROCS override if > 0")
	affinity := flag.String("affinity", "", "hex/dec Windows process affinity mask, e.g. 0x00FF")
	cpuProf := flag.String("cpuprof", "", "write server CPU profile")
	memProf := flag.String("memprof", "", "write server heap profile on exit")
	tracePath := flag.String("trace", "", "write server runtime/trace on exit")
	mutexRate := flag.Int("mutexrate", 0, "runtime.SetMutexProfileFraction")
	blockRate := flag.Int("blockrate", 0, "runtime.SetBlockProfileRate")
	duration := flag.Duration("duration", 0, "optional server lifetime (e.g. 15s)")
	dialTimeout := flag.Duration("dial-timeout", 5*time.Second, "per-dial timeout")
	flag.Parse()

	if *procs > 0 {
		runtime.GOMAXPROCS(*procs)
	}
	setAffinity(*affinity)

	switch *role {
	case "server":
		runServer(*mode, *addr, *backlog, *cpuProf, *memProf, *tracePath, *mutexRate, *blockRate, *duration)
	case "client":
		if *c <= 0 {
			fmt.Fprintln(os.Stderr, "invalid -c: must be > 0")
			os.Exit(2)
		}
		switch *mode {
		case "burst-tcp":
			if *trials <= 0 {
				fmt.Fprintln(os.Stderr, "invalid -trials: must be > 0")
				os.Exit(2)
			}
			runBurstClient(*addr, *c, *sem, *trials, *dialTimeout)
		case "http-load":
			if *reqs <= 0 {
				fmt.Fprintln(os.Stderr, "invalid -reqs: must be > 0")
				os.Exit(2)
			}
			runHTTPLoadClient(*addr, *path, *c, *reqs, *warmup, *dialTimeout)
		default:
			fmt.Fprintf(os.Stderr, "unknown client mode %q\n", *mode)
			os.Exit(2)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown role %q\n", *role)
		os.Exit(2)
	}
}
