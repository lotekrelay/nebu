// Package transfer downloads blobs in resumable chunks with adaptive concurrency and verification.
package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/sources"
	"golang.org/x/sync/errgroup"
)

const (
	stateSuffix    = ".json"
	hashBuffer     = 1 << 20
	copyBuffer     = 256 << 10
	defaultRetries = 6
	baseBackoff    = time.Second
	maxBackoff     = 30 * time.Second
)

// Returned when downloaded bytes do not match the digest
var ErrDigestMismatch = errors.New("digest mismatch")

// Reports byte deltas, negative when a chunk restarts
type Progress func(delta int64)

// Downloads blobs with resume, adaptive parallel chunks, and stall recovery.
type Fetcher struct {
	// Optional overrides; zero values choose chunk size, concurrency, retries, and windows dynamically.
	Chunk      int64
	Retries    int
	MaxWorkers int
	// How long a range stream may wait on the network before its pace is judged, five seconds when zero.
	Window time.Duration
	Log    *slog.Logger

	mu    sync.Mutex
	hints map[string]hostHint
}

type state struct {
	Size  int64  `json:"size"`
	Chunk int64  `json:"chunk"`
	Done  []bool `json:"done"`
}

// Builds an adaptive fetcher that tunes concurrency and chunk size per host from live throughput.
func New(log *slog.Logger) *Fetcher {
	if log == nil {
		log = slog.Default()
	}
	return &Fetcher{Log: log}
}

func (f *Fetcher) log() *slog.Logger {
	if f.Log != nil {
		return f.Log
	}
	return slog.Default()
}

func (f *Fetcher) retries() int {
	if f.Retries > 0 {
		return f.Retries
	}
	return defaultRetries
}

// Downloads to dest with resume and reports existing complete files.
func (f *Fetcher) Land(ctx context.Context, blob sources.Blob, dest string, progress Progress) (bool, error) {
	if info, err := os.Stat(dest); err == nil && info.Size() == blob.Size() {
		if progress != nil {
			progress(info.Size())
		}
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	if _, err := f.Fetch(ctx, blob, dest+".partial", "", progress); err != nil {
		return false, err
	}
	return false, os.Rename(dest+".partial", dest)
}

// Fetches a blob with resume, adaptive parallel streams, and digest verification.
func (f *Fetcher) Fetch(ctx context.Context, blob sources.Blob, partial, expected string, progress Progress) (string, error) {
	if progress == nil {
		progress = func(int64) {}
	}
	size := blob.Size()
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", err
	}
	defer file.Close()

	now := time.Now()
	host := hostKey(blob)
	hint, hasHint := f.hintFor(host, now)
	chunk := f.chooseChunk(size, hint, hasHint)

	st, err := f.loadState(partial, size, chunk)
	if err != nil {
		return "", err
	}
	chunk = st.Chunk
	if info, err := file.Stat(); err != nil || info.Size() != size {
		if err := file.Truncate(size); err != nil {
			return "", err
		}
	}

	var mu sync.Mutex
	var pending []int
	for i, done := range st.Done {
		if done {
			progress(chunkLen(size, chunk, i))
		} else {
			pending = append(pending, i)
		}
	}

	ctrl := newController(len(pending), f.MaxWorkers, hint, hasHint, f.Window)
	eg, gctx := errgroup.WithContext(ctx)
	adaptCtx, stopAdapt := context.WithCancel(gctx)
	defer stopAdapt()
	go ctrl.adapt(adaptCtx)

	held := &pace{window: f.Window}
	if held.window <= 0 {
		held.window = paceWindow
	}

	started := time.Now()
	for _, i := range pending {
		if err := ctrl.acquire(gctx); err != nil {
			break
		}
		idx := i
		eg.Go(func() error {
			defer ctrl.release()
			off := int64(idx) * chunk
			if err := f.fetchChunk(gctx, blob, file, off, chunkLen(size, chunk, idx), progress, held, ctrl); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			st.Done[idx] = true
			return saveState(partial, st)
		})
	}
	err = eg.Wait()
	stopAdapt()
	if err != nil {
		return "", err
	}

	if elapsed := time.Since(started); elapsed >= 50*time.Millisecond {
		if moved := ctrl.totalBytes.Load(); moved > 0 {
			totalBps := float64(moved) / elapsed.Seconds()
			workers := ctrl.learnedWorkers()
			streamBps := held.peak()
			if streamBps <= 0 {
				streamBps = totalBps / float64(max(workers, 1))
			}
			f.recordHint(host, workers, streamBps, totalBps, time.Now())
		}
	}

	if err := file.Sync(); err != nil {
		return "", err
	}
	digest, err := HashFile(partial, nil)
	if err != nil {
		return "", err
	}
	if expected != "" && digest != expected {
		os.Remove(partial)
		os.Remove(partial + stateSuffix)
		return "", fmt.Errorf("%w: got %s want %s", ErrDigestMismatch, digest, expected)
	}
	os.Remove(partial + stateSuffix)
	return digest, nil
}

func chunkLen(size, chunk int64, i int) int64 {
	return min(chunk, size-int64(i)*chunk)
}

func chunkCount(size, chunk int64) int {
	if size == 0 {
		return 0
	}
	return int((size + chunk - 1) / chunk)
}

func (f *Fetcher) loadState(partial string, size, chunk int64) (*state, error) {
	st := &state{Size: size, Chunk: chunk, Done: make([]bool, chunkCount(size, chunk))}
	data, err := os.ReadFile(partial + stateSuffix)
	if err != nil {
		return st, nil
	}
	var saved state
	if json.Unmarshal(data, &saved) != nil || saved.Size != size || saved.Chunk <= 0 || len(saved.Done) != chunkCount(size, saved.Chunk) {
		return st, nil
	}
	// Preserve an existing partial's chunk layout during automatic sizing; explicit overrides still reset.
	if f.Chunk > 0 && saved.Chunk != f.Chunk {
		return st, nil
	}
	return &saved, nil
}

func saveState(partial string, st *state) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := partial + stateSuffix + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, partial+stateSuffix)
}

// Downloads a URL to partial and returns its digest. Known sizes with range support use resumable parallel chunks.
func (f *Fetcher) FetchURL(ctx context.Context, client *sources.HTTP, rawURL, partial string, progress Progress) (string, error) {
	if resp, err := client.Do(ctx, http.MethodHead, rawURL, nil, nil); err == nil {
		resp.Body.Close()
		if resp.ContentLength > 0 && resp.Header.Get("Accept-Ranges") == "bytes" {
			return f.Fetch(ctx, sources.NewRangeBlob(ctx, client, rawURL, resp.ContentLength), partial, "", progress)
		}
	}
	if progress == nil {
		progress = func(int64) {}
	}
	err := f.retry(ctx, "download", progress, func() (int64, error) {
		resp, err := client.Do(ctx, http.MethodGet, rawURL, nil, nil)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		file, err := os.Create(partial)
		if err != nil {
			return 0, err
		}
		buf := make([]byte, copyBuffer)
		n, err := io.CopyBuffer(file, &meter{r: resp.Body, progress: progress}, buf)
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		return n, err
	})
	if err != nil {
		return "", err
	}
	return HashFile(partial, nil)
}

// Retries with backoff and reverses the progress a failed try names, stream restarts free of both.
func (f *Fetcher) retry(ctx context.Context, what string, progress Progress, try func() (int64, error)) error {
	tries := max(f.retries(), 1)
	var last error
	for failed := 0; failed < tries; {
		reverse, err := try()
		if err == nil {
			return nil
		}
		if reverse != 0 {
			progress(-reverse)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errRestart) {
			continue
		}
		failed++
		last = err
		if failed == tries {
			break
		}
		delay := min(baseBackoff<<(failed-1), maxBackoff)
		f.note(ctx, "%s failed, try %d of %d in %s: %v", what, failed+1, tries, delay, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return last
}

// Lands one chunk, each try asking only for the bytes the tries before it left unwritten.
func (f *Fetcher) fetchChunk(ctx context.Context, blob sources.Blob, file *os.File, off, length int64, progress Progress, held *pace, ctrl *controller) error {
	what := "range at " + estimate.Human(uint64(off))
	var have int64
	return f.retry(ctx, what, progress, func() (int64, error) {
		written, counted, err := f.copyChunk(ctx, blob, file, off+have, length-have, progress, held, ctrl)
		have += written
		if sources.IsStatus(err, http.StatusTooManyRequests) || sources.IsStatus(err, http.StatusServiceUnavailable) {
			ctrl.backoff()
		}
		var slow *slowError
		lagged := errors.Is(err, errStalled) || errors.As(err, &slow)
		if lagged {
			ctrl.noteLag()
		}
		switch {
		case lagged && written > 0:
			f.note(ctx, "%s: %v, restarted with %s left", what, err, estimate.Human(uint64(length-have)))
			err = fmt.Errorf("%w: %w", errRestart, err)
		case err == nil && have != length:
			err = fmt.Errorf("short chunk at %d: %d of %d bytes", off, have, length)
		}
		return counted - written, err
	})
}

// Copies one range into the file, ending a stream that stalls or falls far behind the pace of its fetch.
func (f *Fetcher) copyChunk(ctx context.Context, blob sources.Blob, file *os.File, off, length int64, progress Progress, held *pace, ctrl *controller) (written, counted int64, err error) {
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	rc, err := sources.RangeOf(sctx, blob, off, length)
	if err != nil {
		return 0, 0, err
	}
	defer rc.Close()
	s := &stream{ctx: sctx, r: rc}
	if _, ok := blob.(ranged); ok {
		go held.watch(sctx, s, cancel)
	}
	reader := &meter{
		r: io.LimitReader(s, length),
		progress: func(d int64) {
			counted += d
			ctrl.addBytes(d)
			progress(d)
		},
	}
	buf := make([]byte, copyBuffer)
	written, err = io.CopyBuffer(io.NewOffsetWriter(file, off), reader, buf)
	if cause := context.Cause(sctx); err != nil && cause != nil && ctx.Err() == nil {
		err = cause
	}
	return written, counted, err
}

// Reports progress as bytes flow.
type meter struct {
	r        io.Reader
	progress Progress
}

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	if n > 0 {
		m.progress(int64(n))
	}
	return n, err
}

// Hashes a file, reporting bytes read when progress is given.
func HashFile(path string, progress Progress) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	h := sha256.New()
	buf := make([]byte, hashBuffer)
	for {
		n, err := file.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if progress != nil {
				progress(int64(n))
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
