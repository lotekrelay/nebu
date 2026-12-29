package transfer

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	minWorkers            = 2
	defaultInitialWorkers = 4
	maxWorkers            = 32

	minChunk           int64 = 4 << 20
	defaultChunk       int64 = 16 << 20
	maxChunk           int64 = 64 << 20
	targetChunkSeconds       = 3.0

	defaultProbeInterval = 2 * time.Second
	hintTTL              = 15 * time.Minute
	maxCachedHosts       = 64
)

// Recent transfer measurements cached per destination host so subsequent shards start near peak throughput.
type hostHint struct {
	workers   int
	streamBps float64
	totalBps  float64
	updated   time.Time
}

type hostNamer interface {
	Host() string
}

func hostKey(blob any) string {
	if h, ok := blob.(hostNamer); ok {
		if host := h.Host(); host != "" {
			return host
		}
	}
	return ""
}

func (f *Fetcher) hintFor(host string, now time.Time) (hostHint, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hints[host]
	if !ok || now.Sub(h.updated) > hintTTL {
		return hostHint{}, false
	}
	return h, true
}

func (f *Fetcher) recordHint(host string, workers int, streamBps, totalBps float64, now time.Time) {
	if workers <= 0 || totalBps <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hints == nil {
		f.hints = map[string]hostHint{}
	}
	if prev, ok := f.hints[host]; ok && now.Sub(prev.updated) <= hintTTL {
		workers = max(1, (prev.workers+workers*2+1)/3)
		if prev.streamBps > 0 && streamBps > 0 {
			streamBps = prev.streamBps*0.4 + streamBps*0.6
		}
		if prev.totalBps > 0 {
			totalBps = prev.totalBps*0.4 + totalBps*0.6
		}
	} else if len(f.hints) >= maxCachedHosts {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range f.hints {
			if oldestKey == "" || v.updated.Before(oldestAt) {
				oldestKey, oldestAt = k, v.updated
			}
		}
		delete(f.hints, oldestKey)
	}
	f.hints[host] = hostHint{
		workers:   clampInt(workers, 1, maxWorkers),
		streamBps: streamBps,
		totalBps:  totalBps,
		updated:   now,
	}
}

// Picks a chunk size between 4 MiB and 64 MiB based on file size and recent per-stream throughput.
func (f *Fetcher) chooseChunk(size int64, hint hostHint, hasHint bool) int64 {
	if f.Chunk > 0 {
		return f.Chunk
	}
	if size <= minChunk {
		return minChunk
	}
	target := defaultChunk
	if hasHint && hint.streamBps > 0 {
		desired := int64(hint.streamBps * targetChunkSeconds)
		target = roundChunk(desired)
	}
	wantChunks := int64(defaultInitialWorkers * 2)
	if hasHint && hint.workers > 0 {
		wantChunks = int64(clampInt(hint.workers*2, 4, 16))
	}
	for target > minChunk && size/target < wantChunks {
		target /= 2
	}
	return max(target, minChunk)
}

func roundChunk(n int64) int64 {
	if n <= minChunk {
		return minChunk
	}
	c := minChunk
	for c < maxChunk && c*2 <= n {
		c *= 2
	}
	if c < maxChunk && n-c > c*2-n {
		c *= 2
	}
	return clampInt64(c, minChunk, maxChunk)
}

// Dynamically adjusts parallel chunk concurrency during a fetch based on live aggregate throughput.
type controller struct {
	minW  int
	maxW  int
	every time.Duration

	mu         sync.Mutex
	cond       *sync.Cond
	limit      int
	active     int
	peakActive int
	bestLimit  int
	bestRate   float64

	totalBytes     atomic.Int64
	backoffSignals atomic.Int32
	lagSignals     atomic.Int32
}

func newController(pending int, maxOverride int, hint hostHint, hasHint bool, window time.Duration) *controller {
	maxW := maxWorkers
	if maxOverride > 0 {
		maxW = maxOverride
	}
	if pending > 0 && pending < maxW {
		maxW = pending
	}
	maxW = max(maxW, 1)
	minW := min(minWorkers, maxW)

	initW := defaultInitialWorkers
	if hasHint && hint.workers > 0 {
		initW = hint.workers
	}
	initW = clampInt(initW, minW, maxW)

	every := defaultProbeInterval
	if window > 0 && window < every {
		every = window
	}
	c := &controller{
		minW:      minW,
		maxW:      maxW,
		every:     every,
		limit:     initW,
		bestLimit: initW,
	}
	c.cond = sync.NewCond(&c.mu)
	return c
}

func (c *controller) acquire(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer stop()

	c.mu.Lock()
	defer c.mu.Unlock()
	for c.active >= c.limit && ctx.Err() == nil {
		c.cond.Wait()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.active++
	if c.active > c.peakActive {
		c.peakActive = c.active
	}
	return nil
}

func (c *controller) release() {
	c.mu.Lock()
	c.active--
	c.cond.Signal()
	c.mu.Unlock()
}

func (c *controller) setLimit(n int) {
	n = clampInt(n, c.minW, c.maxW)
	c.mu.Lock()
	changed := n != c.limit
	c.limit = n
	if changed {
		c.cond.Broadcast()
	}
	c.mu.Unlock()
}

func (c *controller) state() (limit, active int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit, c.active
}

func (c *controller) addBytes(n int64) {
	if n > 0 {
		c.totalBytes.Add(n)
	}
}

func (c *controller) backoff() {
	c.backoffSignals.Add(1)
}

func (c *controller) noteLag() {
	c.lagSignals.Add(1)
}

// Learned worker target at the end of the fetch.
func (c *controller) learnedWorkers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bestRate > 0 {
		return clampInt(c.bestLimit, c.minW, c.maxW)
	}
	return clampInt(c.limit, c.minW, c.maxW)
}

// Periodically measures aggregate throughput and climbs or backs off concurrency to saturate the link.
func (c *controller) adapt(ctx context.Context) {
	if c.minW >= c.maxW {
		return
	}
	tick := time.NewTicker(c.every)
	defer tick.Stop()

	lastTick := time.Now()
	var lastBytes int64
	var prevRate, steadyRate float64
	var prevLimit int
	var probing bool
	var cooldown, hold int

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			dt := now.Sub(lastTick).Seconds()
			lastTick = now
			if dt <= 0 {
				continue
			}
			bytesNow := c.totalBytes.Load()
			delta := bytesNow - lastBytes
			lastBytes = bytesNow
			rateNow := float64(delta) / dt
			limit, active := c.state()

			if rateNow > 0 {
				c.mu.Lock()
				if rateNow > c.bestRate*1.05 || c.bestRate == 0 {
					c.bestRate = rateNow
					c.bestLimit = limit
				}
				c.mu.Unlock()
			}

			// Immediate multiplicative backoff on HTTP 429/503 or widespread stream stalls.
			backoffs := c.backoffSignals.Swap(0)
			lags := c.lagSignals.Swap(0)
			if backoffs > 0 || (lags >= 2 && limit > c.minW) {
				next := max(c.minW, limit/2)
				c.setLimit(next)
				cooldown = 2
				probing = false
				hold = 0
				prevRate = rateNow
				prevLimit = next
				continue
			}

			if cooldown > 0 {
				cooldown--
				prevRate = rateNow
				prevLimit = limit
				continue
			}

			// Do not adjust when remaining work is smaller than the current concurrency cap.
			if active < limit || delta == 0 {
				continue
			}

			if probing && limit > prevLimit {
				probing = false
				switch {
				case prevRate > 0 && rateNow >= prevRate*1.08:
					step := 2
					if rateNow >= prevRate*1.25 {
						step = max(2, limit/2)
					}
					prevRate = rateNow
					prevLimit = limit
					if limit < c.maxW {
						c.setLimit(limit + step)
						probing = true
					} else {
						hold = 4
						steadyRate = rateNow
					}
				case prevRate > 0 && rateNow < prevRate*0.90:
					next := prevLimit
					if next >= limit && limit > c.minW {
						next = max(c.minW, limit-2)
					}
					c.setLimit(next)
					hold = 4
					steadyRate = prevRate
				default:
					// Plateaued: keep the lower concurrency that achieved the same rate.
					c.setLimit(prevLimit)
					hold = 4
					steadyRate = max(rateNow, prevRate)
				}
				continue
			}

			if hold > 0 {
				hold--
				if steadyRate > 0 && rateNow < steadyRate*0.70 && limit > c.minW {
					c.setLimit(max(c.minW, limit-max(1, limit/4)))
					hold = 2
					steadyRate = rateNow
				} else {
					if steadyRate == 0 {
						steadyRate = rateNow
					} else {
						steadyRate = steadyRate*0.7 + rateNow*0.3
					}
					if hold == 0 && limit < c.maxW {
						prevLimit = limit
						prevRate = steadyRate
						c.setLimit(limit + 2)
						probing = true
					}
				}
				continue
			}

			// Initial baseline tick: start probing upward.
			prevRate = rateNow
			prevLimit = limit
			if limit < c.maxW {
				c.setLimit(limit + max(2, limit/2))
				probing = true
			} else {
				hold = 4
				steadyRate = rateNow
			}
		}
	}
}

func clampInt(v, lo, hi int) int {
	return max(lo, min(hi, v))
}

func clampInt64(v, lo, hi int64) int64 {
	return max(lo, min(hi, v))
}
