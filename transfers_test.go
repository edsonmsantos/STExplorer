package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func collectEvents() (*TransferManager, *[]TransferEvent, *sync.Mutex) {
	var mu sync.Mutex
	events := &[]TransferEvent{}
	tm := NewTransferManager(func(ev TransferEvent) {
		mu.Lock()
		*events = append(*events, ev)
		mu.Unlock()
	})
	return tm, events, &mu
}

func TestSubmitRunsAndReportsDone(t *testing.T) {
	tm, events, mu := collectEvents()

	ran := false
	err := tm.Submit("upload", "a.txt", 10, func(id int64, ctx context.Context, tick func(read, total int64)) error {
		ran = true
		tick(5, 10)
		return nil
	})
	if err != nil {
		t.Fatalf("Submit returned error: %v", err)
	}
	if !ran {
		t.Fatal("fn was not executed")
	}

	mu.Lock()
	defer mu.Unlock()
	last := (*events)[len(*events)-1]
	if !last.Done || last.Status != StatusDone {
		t.Fatalf("expected final done event, got %+v", last)
	}
	progressed := false
	for _, ev := range *events {
		if ev.Status == StatusRunning && ev.Bytes == 5 && ev.Total == 10 {
			progressed = true
		}
	}
	if !progressed {
		t.Fatalf("progress tick not reported: %+v", *events)
	}
}

func TestSubmitCancel(t *testing.T) {
	tm, events, mu := collectEvents()

	started := make(chan int64, 1)
	done := make(chan error, 1)
	go func() {
		done <- tm.Submit("download", "big.bin", 100, func(id int64, ctx context.Context, tick func(read, total int64)) error {
			started <- id
			<-ctx.Done() // simulates I/O aborted by cancel
			return ctx.Err()
		})
	}()

	var gotID int64
	select {
	case gotID = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("transfer never started")
	}

	tm.Cancel(gotID)
	if err := <-done; !errors.Is(err, ErrCanceled) {
		t.Fatalf("expected ErrCanceled, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	last := (*events)[len(*events)-1]
	if last.Status != StatusCanceled || !last.Done {
		t.Fatalf("expected canceled final event, got %+v", last)
	}
}

func TestQueueWaitsForSlot(t *testing.T) {
	tm, events, mu := collectEvents()

	release := make(chan struct{})
	var wg sync.WaitGroup
	started := make(chan int64, maxConcurrentTransfers+1)

	for i := 0; i < maxConcurrentTransfers+1; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = tm.Submit("upload", "f.bin", 1, func(id int64, ctx context.Context, tick func(read, total int64)) error {
				started <- id
				<-release
				return nil
			})
		}()
	}

	// Exactly maxConcurrentTransfers should start; the rest stay queued.
	deadline := time.After(2 * time.Second)
	for i := 0; i < maxConcurrentTransfers; i++ {
		select {
		case <-started:
		case <-deadline:
			t.Fatal("not enough transfers started")
		}
	}
	select {
	case <-started:
		t.Fatal("more than the concurrency limit started")
	case <-time.After(100 * time.Millisecond):
	}

	mu.Lock()
	latest := map[int64]string{}
	for _, ev := range *events {
		if ev.Status != "" {
			latest[ev.ID] = ev.Status
		}
	}
	mu.Unlock()
	stillQueued := 0
	for _, st := range latest {
		if st == StatusQueued {
			stillQueued++
		}
	}
	if stillQueued != 1 {
		t.Fatalf("expected exactly 1 transfer still queued, got %d", stillQueued)
	}

	close(release)
	wg.Wait()
}
