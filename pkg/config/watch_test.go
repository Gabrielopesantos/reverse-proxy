package config

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchReloadsOnlyOnChange(t *testing.T) {
	path := t.TempDir() + "/config.yaml"
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("routes: {}\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg, err := LoadConfig(ctx, &BootstrapConfig{ConfigPath: path, ReloadInterval: 10 * time.Millisecond}, logger)
	if err != nil {
		t.Fatal(err)
	}
	var reloads atomic.Int32
	cfg.OnReload(func() { reloads.Add(1) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cfg.Watch(ctx, logger)
	}()

	time.Sleep(100 * time.Millisecond)
	if n := reloads.Load(); n != 0 {
		t.Fatalf("unchanged file reloaded %d times", n)
	}
	write("routes: {} # changed\n")
	time.Sleep(300 * time.Millisecond)
	if reloads.Load() == 0 {
		t.Fatal("changed file not reloaded")
	}

	waitFor := func(failing bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for (cfg.ReloadError() != "") != failing {
			if time.Now().After(deadline) {
				t.Fatalf("ReloadError() = %q, want failure: %t", cfg.ReloadError(), failing)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for _, bad := range []string{"routes: [", "routes:\n  /x:\n"} {
		write(bad)
		waitFor(true)
		// Back to the loaded content: no reload needed, and the error clears.
		write("routes: {} # changed\n")
		waitFor(false)
	}
	cancel()
	<-done
}
