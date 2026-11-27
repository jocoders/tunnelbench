package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Several tunnels paced against an always-ready source must sum to the
// aggregate target rate, not tunnels x rate.
func TestPacersSumToAggregateRate(t *testing.T) {
	const tunnels = 10
	const perTunnel = 4000.0 // B/s -> 40,000 B/s aggregate
	const run = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), run)
	defer cancel()
	var total atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < tunnels; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := newPacer(perTunnel)
			buf := make([]byte, p.bufSize())
			for {
				n, err := p.take(ctx, len(buf))
				if err != nil {
					return
				}
				p.consume(n) // source always has data: the full grant is read
				total.Add(int64(n))
			}
		}()
	}
	wg.Wait()
	want := tunnels * perTunnel * run.Seconds() // 80,000 bytes
	got := float64(total.Load())
	if got < want*0.85 || got > want*1.05 {
		t.Fatalf("paced %v bytes in %s, want about %v", got, run, want)
	}
}

// After a stall the pacer may release at most its small bucket, never the
// bytes "missed" during the stall.
func TestPacerDoesNotCatchUpAfterStall(t *testing.T) {
	p := newPacer(10000) // chunk 2,500 B, burst 5,000 B
	ctx := context.Background()
	n, err := p.take(ctx, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	p.consume(n)
	time.Sleep(time.Second) // a 1 s stall "misses" 10,000 bytes
	n, err = p.take(ctx, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if n > 5000 {
		t.Fatalf("after stall pacer released %d bytes; burst cap is 5000", n)
	}
}

func TestPacerTakeHonoursCancellation(t *testing.T) {
	p := newPacer(1) // would wait ~250 ms+ for a chunk
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.tokens = -1000
	if _, err := p.take(ctx, 10); err == nil {
		t.Fatal("take ignored a cancelled context")
	}
}
