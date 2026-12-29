package transfer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/sources"
)

func TestChooseChunkAdaptsToSizeAndRate(t *testing.T) {
	f := New(slog.New(slog.NewTextHandler(io.Discard, nil)))

	if got := f.chooseChunk(2<<20, hostHint{}, false); got != minChunk {
		t.Fatalf("small file chunk = %d, want %d", got, minChunk)
	}
	if got := f.chooseChunk(40<<20, hostHint{}, false); got != minChunk {
		t.Fatalf("40 MiB file without hint should split for parallelism, got %d", got)
	}
	if got := f.chooseChunk(2<<30, hostHint{}, false); got != defaultChunk {
		t.Fatalf("large file without hint = %d, want %d", got, defaultChunk)
	}

	slow := hostHint{workers: 2, streamBps: 1 << 20, totalBps: 2 << 20, updated: time.Now()}
	if got := f.chooseChunk(2<<30, slow, true); got != minChunk {
		t.Fatalf("slow link chunk = %d, want %d", got, minChunk)
	}

	fast := hostHint{workers: 12, streamBps: 30 << 20, totalBps: 360 << 20, updated: time.Now()}
	if got := f.chooseChunk(4<<30, fast, true); got != maxChunk {
		t.Fatalf("fast link chunk = %d, want %d", got, maxChunk)
	}
}

func TestAdaptiveConcurrencyScalesUpAndCachesHostHint(t *testing.T) {
	const chunk = 64 << 10
	data := fixtureData(48 * chunk)
	var active, peak atomic.Int32

	// Each individual connection delivers ~64 KiB over 40 ms so aggregate throughput scales linearly with concurrency.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, "range required", http.StatusBadRequest)
			return
		}
		body := data[start : end+1]
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		piece := len(body) / 4
		for len(body) > 0 {
			n := min(piece, len(body))
			if _, err := w.Write(body[:n]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			body = body[n:]
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer srv.Close()

	client, err := sources.NewHTTP(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	f := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.Chunk = chunk
	f.Window = 60 * time.Millisecond

	blob := sources.NewRangeBlob(context.Background(), client, srv.URL+"/blob", int64(len(data)))
	partial := filepath.Join(t.TempDir(), "a.partial")
	digest, err := f.Fetch(context.Background(), blob, partial, digestOf(data), nil)
	if err != nil {
		t.Fatal(err)
	}
	if digest != digestOf(data) {
		t.Fatalf("digest mismatch")
	}
	got, _ := os.ReadFile(partial)
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch")
	}
	if p := peak.Load(); p <= defaultInitialWorkers {
		t.Fatalf("expected concurrency to climb above %d on per-stream capped server, peak=%d", defaultInitialWorkers, p)
	}

	host := hostKey(blob)
	hint, ok := f.hintFor(host, time.Now())
	if !ok || hint.workers <= defaultInitialWorkers || hint.totalBps <= 0 {
		t.Fatalf("expected cached host hint for %q with workers > %d, got ok=%v hint=%+v", host, defaultInitialWorkers, ok, hint)
	}
}

func TestAdaptiveConcurrencyBacksOffOnThrottle(t *testing.T) {
	c := newController(32, 16, hostHint{workers: 8, updated: time.Now()}, true, 25*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Hold active slots at limit so adapt runs on active samples.
	for range 8 {
		if err := c.acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for range 8 {
			c.release()
		}
	}()

	go c.adapt(ctx)
	c.addBytes(1 << 20)
	c.backoff()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		limit, _ := c.state()
		if limit <= 4 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	limit, _ := c.state()
	t.Fatalf("expected concurrency to halve on throttle backoff, still %d", limit)
}

func TestAdaptiveConcurrencyHoldsOnPlateau(t *testing.T) {
	c := newController(32, 16, hostHint{}, false, 25*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go c.adapt(ctx)

	// Feed constant aggregate throughput regardless of concurrency limit: controller should probe up once then revert.
	for range 6 {
		limit, active := c.state()
		for active < limit {
			if err := c.acquire(ctx); err != nil {
				t.Fatal(err)
			}
			active++
		}
		c.addBytes(500 << 10)
		time.Sleep(30 * time.Millisecond)
	}

	limit, active := c.state()
	for range active {
		c.release()
	}
	if limit > defaultInitialWorkers+2 {
		t.Fatalf("expected concurrency to settle near %d on constant aggregate bandwidth, got %d", defaultInitialWorkers, limit)
	}
}
