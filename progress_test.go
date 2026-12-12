package fs

import (
	"sync"
	"testing"
)

func TestProgressTrackerSerialMonotonic(t *testing.T) {
	const (
		workers = 16
		loops   = 200
		chunk   = 4096
		total   = int64(workers * loops * chunk)
	)

	var (
		events     [][2]int64
		inCallback bool
	)
	tracker := newProgressTracker(func(transferred, tot int64) {
		if inCallback {
			t.Error("concurrent progress callback invocation")
		}
		inCallback = true
		events = append(events, [2]int64{transferred, tot})
		inCallback = false
	}, total, defaultProgressStep)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range loops {
				tracker.add(chunk)
			}
		}()
	}
	wg.Wait()
	tracker.finish()

	if len(events) == 0 {
		t.Fatal("expected at least one progress callback")
	}
	for i := 1; i < len(events); i++ {
		if events[i][0] < events[i-1][0] {
			t.Fatalf("progress regressed at %d: %d < %d", i, events[i][0], events[i-1][0])
		}
	}
	last := events[len(events)-1]
	if last[0] != total || last[1] != total {
		t.Fatalf("final progress = (%d, %d), want (%d, %d)", last[0], last[1], total, total)
	}
}
