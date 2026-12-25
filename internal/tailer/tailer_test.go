package tailer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func waitEvent(t *testing.T, ch <-chan Event, timeout time.Duration) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("event channel closed unexpectedly")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for tailer event after %v", timeout)
		return Event{}
	}
}

func assertNoEvent(t *testing.T, ch <-chan Event, duration time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("event channel closed unexpectedly")
		}
		t.Fatalf("expected no event for %v, but got %+v", duration, ev)
	case <-time.After(duration):
	}
}

func TestWatchInitialPartialFlushTruncateIdleAndShutdown(t *testing.T) {
	// Capture baseline goroutine count before starting watcher.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "session.jsonl")
	initialLine := "{\"seq\":1,\"msg\":\"hello\"}\n"
	if err := os.WriteFile(logPath, []byte(initialLine), 0o644); err != nil {
		t.Fatalf("write initial file: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opts := Options{
		PollInterval: 100 * time.Millisecond,
		Debounce:     120 * time.Millisecond,
		IdleTimeout:  500 * time.Millisecond,
	}

	ch, err := Watch(ctx, logPath, opts)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// 1. Initial snapshot.
	ev := waitEvent(t, ch, 1*time.Second)
	if ev.LiveState != StateActive || !ev.Reparse || ev.Reason != "initial" {
		t.Fatalf("unexpected initial event: %+v", ev)
	}
	if ev.Offset != int64(len(initialLine)) || ev.Size != int64(len(initialLine)) {
		t.Fatalf("unexpected initial offset/size: %+v", ev)
	}

	// 2. Partial-line write (no trailing '\n') must NOT trigger reparse!
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString("{\"seq\":2,\"partial\":"); err != nil {
		_ = f.Close()
		t.Fatalf("write partial: %v", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		t.Fatalf("sync partial: %v", err)
	}
	// Wait longer than debounce + poll interval; partial line must stay buffered.
	assertNoEvent(t, ch, 260*time.Millisecond)

	// 3. Flushing the trailing '\n' must trigger an update in < 500 ms.
	flushStart := time.Now()
	if _, err := f.WriteString("true}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("write newline: %v", err)
	}
	_ = f.Close()

	ev = waitEvent(t, ch, 500*time.Millisecond)
	elapsed := time.Since(flushStart)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("newline flush took too long: %v (>= 500ms)", elapsed)
	}
	if ev.LiveState != StateActive || !ev.Reparse || ev.Reason != "append" {
		t.Fatalf("unexpected append event: %+v", ev)
	}
	expectedSize := int64(len(initialLine) + len("{\"seq\":2,\"partial\":true}\n"))
	if ev.Offset != expectedSize {
		t.Fatalf("expected offset %d, got %d", expectedSize, ev.Offset)
	}

	// 4. File truncation triggers reset.
	if err := os.Truncate(logPath, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	ev = waitEvent(t, ch, 1*time.Second)
	if !ev.Reparse || ev.Reason != "truncated" || ev.Offset != 0 || ev.Size != 0 {
		t.Fatalf("unexpected truncation event: %+v", ev)
	}

	// Write a fresh line after truncation.
	freshLine := "{\"seq\":100}\n"
	if err := os.WriteFile(logPath, []byte(freshLine), 0o644); err != nil {
		t.Fatalf("rewrite after truncate: %v", err)
	}
	ev = waitEvent(t, ch, 1*time.Second)
	if !ev.Reparse || ev.LiveState != StateActive || ev.Offset != int64(len(freshLine)) {
		t.Fatalf("unexpected post-truncate append event: %+v", ev)
	}

	// 5. Idle timeout flips "active" -> "idle" after no file growth.
	ev = waitEvent(t, ch, 1500*time.Millisecond)
	if ev.LiveState != StateIdle || ev.Reparse || ev.Reason != "idle_timeout" {
		t.Fatalf("expected idle_timeout event, got %+v", ev)
	}

	// 6. Clean context cancellation closes channel and leaks zero goroutines.
	cancel()
	drainDeadline := time.After(1 * time.Second)
	closedSeen := false
	for !closedSeen {
		select {
		case _, ok := <-ch:
			if !ok {
				closedSeen = true
			}
		case <-drainDeadline:
			t.Fatalf("timed out waiting for watcher channel to close")
		}
	}

	// Allow runtime scheduler + kqueue fd close to settle.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines {
		t.Fatalf("goroutine leak detected: before=%d after=%d", baseGoroutines, after)
	}
}

func TestWatchCoalescesRapidBurstAndHandlesRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "burst.jsonl")
	if err := os.WriteFile(logPath, []byte("{\"n\":0}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := Watch(ctx, logPath, Options{
		PollInterval: 500 * time.Millisecond,
		Debounce:     250 * time.Millisecond,
		IdleTimeout:  10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Drain initial snapshot.
	ev := waitEvent(t, ch, 1*time.Second)
	if ev.Reason != "initial" {
		t.Fatalf("expected initial, got %+v", ev)
	}

	// Rapid burst of 15 lines in quick succession should coalesce into a single append event (< 500ms after last write).
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 1; i <= 15; i++ {
		if _, err := f.WriteString("{\"burst\":true}\n"); err != nil {
			_ = f.Close()
			t.Fatalf("write burst: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	_ = f.Close()
	burstDone := time.Now()

	ev = waitEvent(t, ch, 500*time.Millisecond)
	if time.Since(burstDone) >= 500*time.Millisecond {
		t.Fatalf("coalesced burst took >= 500ms: %v", time.Since(burstDone))
	}
	if ev.Reason != "append" || !ev.Reparse {
		t.Fatalf("expected coalesced append event, got %+v", ev)
	}
	// Ensure no duplicate extra event fires from the same burst.
	assertNoEvent(t, ch, 300*time.Millisecond)

	// Atomic file rotation (rename temp file over logPath changes inode).
	tmpRotated := filepath.Join(dir, "rotated.tmp")
	rotatedBody := "{\"rotated\":1}\n"
	if err := os.WriteFile(tmpRotated, []byte(rotatedBody), 0o644); err != nil {
		t.Fatalf("write rotated: %v", err)
	}
	if err := os.Rename(tmpRotated, logPath); err != nil {
		t.Fatalf("rename: %v", err)
	}

	ev = waitEvent(t, ch, 1*time.Second)
	if !ev.Reparse || ev.Reason != "rotated" || ev.Offset != int64(len(rotatedBody)) {
		t.Fatalf("expected rotated event, got %+v", ev)
	}
}
