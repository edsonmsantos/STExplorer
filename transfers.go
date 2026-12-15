package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Transfer lifecycle states reported on the "transfer:progress" channel.
const (
	StatusQueued   = "queued"
	StatusRunning  = "running"
	StatusDone     = "done"
	StatusError    = "error"
	StatusCanceled = "canceled"
)

// ErrCanceled is returned by canceled transfers so callers can tell them
// apart from real failures.
var ErrCanceled = errors.New("canceled")

// maxConcurrentTransfers caps SFTP work at any moment; the rest wait in the
// queue reporting StatusQueued so the UI shows them as pending.
const maxConcurrentTransfers = 3

// TransferEvent is emitted on the "transfer:progress" channel.
type TransferEvent struct {
	ID        int64  `json:"id"`
	Direction string `json:"direction"` // "upload" | "download" | "copy"
	FileName  string `json:"fileName"`
	Bytes     int64  `json:"bytes"`
	Total     int64  `json:"total"`
	Status    string `json:"status,omitempty"`
	Done      bool   `json:"done"`
	Error     string `json:"error,omitempty"`
}

type transfer struct {
	ID        int64
	Direction string
	FileName  string
	Total     int64
	ctx       context.Context
	cancel    context.CancelFunc
}

// TransferManager tracks in-flight transfers, caps concurrency, and owns
// their cancelable contexts.
type TransferManager struct {
	emit      func(TransferEvent)
	mu        sync.Mutex
	transfers map[int64]*transfer
	seq       int64
	sem       chan struct{}
}

func NewTransferManager(emit func(TransferEvent)) *TransferManager {
	return &TransferManager{
		emit:      emit,
		transfers: make(map[int64]*transfer),
		sem:       make(chan struct{}, maxConcurrentTransfers),
	}
}

// Submit registers a transfer, waits for a concurrency slot, and runs fn
// with a cancelable context. It blocks until the transfer finishes; Wails
// already runs each bound call on its own goroutine.
//
// fn receives the transfer ID (so folder transfers can build an aggregated
// progress reporter) and a throttled tick(read, total) for single-file
// progress. A nil or context.Canceled error maps to the canceled status,
// anything else to error.
func (tm *TransferManager) Submit(direction, fileName string, total int64, fn func(id int64, ctx context.Context, tick func(read, total int64)) error) error {
	tm.mu.Lock()
	tm.seq++
	id := tm.seq
	ctx, cancel := context.WithCancel(context.Background())
	t := &transfer{ID: id, Direction: direction, FileName: fileName, Total: total, ctx: ctx, cancel: cancel}
	tm.transfers[id] = t
	tm.emit(TransferEvent{ID: id, Direction: direction, FileName: fileName, Total: total, Status: StatusQueued})
	tm.mu.Unlock()

	defer func() {
		cancel()
		tm.mu.Lock()
		delete(tm.transfers, id)
		tm.mu.Unlock()
	}()

	select {
	case tm.sem <- struct{}{}:
		defer func() { <-tm.sem }()
	case <-ctx.Done():
		tm.finish(id, direction, fileName, ErrCanceled)
		return ErrCanceled
	}

	tm.emit(TransferEvent{ID: id, Direction: direction, FileName: fileName, Total: total, Status: StatusRunning})

	err := fn(id, ctx, func(read, total int64) {
		tm.emit(TransferEvent{ID: id, Direction: direction, FileName: fileName, Bytes: read, Total: total, Status: StatusRunning})
	})
	if err != nil && (errors.Is(err, context.Canceled) || ctx.Err() != nil) {
		err = ErrCanceled
	}
	tm.finish(id, direction, fileName, err)
	return err
}

func (tm *TransferManager) finish(id int64, direction, fileName string, err error) {
	ev := TransferEvent{ID: id, Direction: direction, FileName: fileName, Done: true, Status: StatusDone}
	switch {
	case err == nil:
	case errors.Is(err, ErrCanceled) || errors.Is(err, context.Canceled):
		ev.Status = StatusCanceled
	default:
		ev.Status = StatusError
		ev.Error = err.Error()
	}
	tm.emit(ev)
}

// Cancel aborts a transfer by ID. Batch and folder transfers share one
// context, so canceling any of their IDs stops the whole batch.
func (tm *TransferManager) Cancel(id int64) {
	tm.mu.Lock()
	t := tm.transfers[id]
	tm.mu.Unlock()
	if t != nil {
		t.cancel()
	}
}

// Shutdown cancels everything; called from app.shutdown so blocked I/O
// unrolls quickly.
func (tm *TransferManager) Shutdown() {
	tm.mu.Lock()
	ts := make([]*transfer, 0, len(tm.transfers))
	for _, t := range tm.transfers {
		ts = append(ts, t)
	}
	tm.mu.Unlock()
	for _, t := range ts {
		t.cancel()
	}
}

// folderProgress aggregates per-file byte deltas into the progress of one
// folder transfer, throttling emissions like progressReader does for files.
func (tm *TransferManager) folderProgress(id int64, direction, name string, total int64) func(delta int64) {
	var mu sync.Mutex
	var readN int64
	last := time.Now()
	return func(delta int64) {
		if delta <= 0 {
			return
		}
		mu.Lock()
		readN += delta
		read := readN
		now := time.Now()
		emit := now.Sub(last) > 80*time.Millisecond
		if emit {
			last = now
		}
		mu.Unlock()
		if emit {
			tm.emit(TransferEvent{ID: id, Direction: direction, FileName: name, Bytes: read, Total: total, Status: StatusRunning})
		}
	}
}
