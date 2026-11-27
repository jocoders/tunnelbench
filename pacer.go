package main

import (
	"context"
	"math/rand"
	"time"
)

// pacerTick is the target spacing of paced body reads. At the default
// 7,500 B/s per tunnel each read takes ~1,875 bytes.
const pacerTick = 250 * time.Millisecond

// pacer is a per-tunnel token bucket. Tokens accrue at the tunnel's allocated
// rate; the bucket holds at most two ticks of tokens, so after a stall the
// tunnel never "catches up" with a large burst, and it starts empty (with a
// random phase) so tunnels do not burst or tick in lockstep at startup.
type pacer struct {
	rate   float64 // bytes per second
	chunk  float64 // bytes per tick
	burst  float64
	tokens float64
	last   time.Time
	timer  *time.Timer
}

func newPacer(rate float64) *pacer {
	chunk := rate * pacerTick.Seconds()
	if chunk < 1 {
		chunk = 1
	}
	return &pacer{
		rate:   rate,
		chunk:  chunk,
		burst:  2 * chunk,
		tokens: -rand.Float64() * chunk,
		last:   time.Now(),
	}
}

// bufSize is the read buffer to allocate: enough for one full bucket, bounded
// so thousands of tunnels stay cheap in memory.
func (p *pacer) bufSize() int {
	n := int(p.burst)
	if n < 512 {
		n = 512
	}
	if n > 64<<10 {
		n = 64 << 10
	}
	return n
}

func (p *pacer) refill(now time.Time) {
	p.tokens += p.rate * now.Sub(p.last).Seconds()
	if p.tokens > p.burst {
		p.tokens = p.burst
	}
	p.last = now
}

// take blocks until at least one tick worth of tokens is available and
// returns how many bytes may be read now (at most max).
func (p *pacer) take(ctx context.Context, max int) (int, error) {
	p.refill(time.Now())
	if p.tokens < p.chunk {
		wait := time.Duration((p.chunk - p.tokens) / p.rate * float64(time.Second))
		if err := p.sleep(ctx, wait); err != nil {
			return 0, err
		}
		p.refill(time.Now())
	}
	n := int(p.tokens)
	if n > max {
		n = max
	}
	if n < 1 {
		n = 1
	}
	return n, nil
}

func (p *pacer) consume(n int) { p.tokens -= float64(n) }

func (p *pacer) sleep(ctx context.Context, d time.Duration) error {
	if p.timer == nil {
		p.timer = time.NewTimer(d)
	} else {
		p.timer.Reset(d)
	}
	select {
	case <-p.timer.C:
		return nil
	case <-ctx.Done():
		if !p.timer.Stop() {
			select {
			case <-p.timer.C:
			default:
			}
		}
		return ctx.Err()
	}
}
