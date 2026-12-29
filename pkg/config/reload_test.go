package config

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestWatchIgnoresTransientTruncateDuringRewrite(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	initial := "gateway:\n  api_keys: [keep]\n  policy:\n    max_in_flight: 7\n"
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kick := make(chan struct{}, 1)

	type outcome struct {
		cfg *v1.Config
		err error
	}
	var mu sync.Mutex
	var got []outcome
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, path, 50*time.Millisecond, kick, func(cfg *v1.Config, err error) {
			mu.Lock()
			got = append(got, outcome{cfg: cfg, err: err})
			mu.Unlock()
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Sync watcher startup via kick.
	kick <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Simulate an in-place rewrite that truncates to 0 bytes before writing invalid YAML.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Hold the file at 0 bytes across one poll tick, then write invalid content.
	time.Sleep(60 * time.Millisecond)
	if _, err := f.WriteString("gateway:\n  nonsense: 1\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 outcomes (initial kick + refusal), got %d: %+v", len(got), got)
	}
	if got[0].err != nil || got[0].cfg.GetGateway().GetPolicy().GetMaxInFlight() != 7 {
		t.Fatalf("unexpected initial kick outcome: %+v", got[0])
	}
	if got[1].err == nil {
		t.Fatalf("transient 0-byte truncate must not trigger a valid default reload; got %+v", got[1].cfg)
	}
}

func TestWatchReloadsPersistentlyEmptyFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("gateway:\n  policy:\n    max_in_flight: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kick := make(chan struct{}, 1)

	var mu sync.Mutex
	var lastCfg *v1.Config
	var count int
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, path, 20*time.Millisecond, kick, func(cfg *v1.Config, err error) {
			if err != nil {
				return
			}
			mu.Lock()
			lastCfg = cfg
			count++
			mu.Unlock()
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	kick <- struct{}{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := count
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Intentionally truncate to empty and leave it empty.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := count
		cfg := lastCfg
		mu.Unlock()
		if n >= 2 && cfg.GetGateway().GetPolicy().GetMaxInFlight() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("persistently empty config file never reloaded")
}
