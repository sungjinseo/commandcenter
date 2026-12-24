package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/repo"
	"commandcenter/internal/tasks"
)

// A database restored from a backup: the nightly compact's next run has
// passed, so the scheduler's first tick runs it, and a blob uploaded after
// the backup is old and referenced by nothing. With recovery.atStart the
// server turns recovery mode on before the scheduler starts, so the tick
// removes nothing; without it the tick removes the blob, as before.
func TestRecoveryAtStart(t *testing.T) {
	for _, atStart := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[atStart], func(t *testing.T) {
			cfg := testConfig(t, "")
			cfg.Listen = "127.0.0.1:0"
			cfg.Recovery.AtStart = atStart
			a, err := New(cfg, quiet())
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			ctx := context.Background()
			seed, err := a.Tasks.Get(ctx, tasks.SeedID)
			if err != nil || seed.Type != tasks.TypeCompact {
				t.Fatalf("seed: %+v %v", seed, err)
			}
			sums, err := a.Store.StoreByName(repo.DefaultStore).Write(strings.NewReader("uploaded after the backup"))
			if err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-72 * time.Hour)
			if err := os.Chtimes(blobFilePath(cfg.DataDir, sums.SHA256), old, old); err != nil {
				t.Fatal(err)
			}
			ticks := make(chan time.Time)
			a.Tasks.Ticks = ticks
			a.Tasks.Now = func() time.Time { return seed.NextRun.Add(time.Minute) }
			sctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- a.Serve(sctx) }()
			ticks <- time.Time{}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				got, err := a.Tasks.Get(ctx, tasks.SeedID)
				if err == nil && got.LastResult != "" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the scheduler did not run the compact task: %+v %v", got, err)
				}
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(blobFilePath(cfg.DataDir, sums.SHA256))
			rm, err := a.DB.LoadRecoveryMode(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if atStart {
				if statErr != nil || !rm.Enabled || rm.By == "" || rm.Since.IsZero() {
					t.Fatalf("with the switch: blob %v, recovery mode %+v; want the blob kept and recovery mode on", statErr, rm)
				}
			} else if !os.IsNotExist(statErr) || rm.Enabled {
				t.Fatalf("without the switch: blob %v, recovery mode %+v; want the blob removed and recovery mode off", statErr, rm)
			}
		})
	}
}
