//go:build windows

package backlogrepro

import (
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"
)

// Demonstrates span.speciallock contention when multiple Ps concurrently
// Pin/Unpin small ~48B internal/poll.operation objects that share the same
// 8 KiB mspan (~170 objects/span, as happens when pooled operations migrate
// across Ps or are allocated together), vs span-isolated 8 KiB objects.
// Introduced for Windows overlapped I/O in Go 1.27 (CL 753560 / #77975).

type smallOp struct {
	_ [48]byte
}

type isolatedOp struct {
	_ [8192]byte
}

func BenchmarkPinnerSharedSpan48B(b *testing.B) {
	n := max(64, runtime.GOMAXPROCS(0))
	// Allocate consecutively on one P so objects pack into shared 8 KiB mspan(s).
	ops := make([]*smallOp, n)
	for i := range ops {
		ops[i] = new(smallOp)
	}
	spans := make(map[uintptr]struct{}, 4)
	for _, o := range ops {
		spans[uintptr(unsafe.Pointer(o))>>13] = struct{}{}
	}
	if len(spans) >= n {
		b.Fatalf("expected shared 8 KiB spans, got %d distinct spans for %d objects", len(spans), n)
	}
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(next.Add(1)-1) % len(ops)
		o := ops[idx]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}

func BenchmarkPinnerIsolatedSpan8KB(b *testing.B) {
	n := max(64, runtime.GOMAXPROCS(0))
	ops := make([]*isolatedOp, n)
	for i := range ops {
		ops[i] = new(isolatedOp)
	}
	var next atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := int(next.Add(1)-1) % len(ops)
		o := ops[idx]
		var p runtime.Pinner
		for pb.Next() {
			p.Pin(o)
			p.Unpin()
		}
	})
}
