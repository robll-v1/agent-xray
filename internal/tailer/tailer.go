// Package tailer provides a strictly local, read-only file watcher using
// fsnotify (macOS kqueue) plus an os.Stat polling fallback. It tracks
// (inode, size, mtime), buffers partial JSONL lines until a trailing '\n',
// coalesces rapid write bursts, handles truncation/rotation cleanly, and
// transitions live state from "active" to "idle" when file growth ceases.
package tailer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Live state values emitted on Event.LiveState.
const (
	StateActive = "active"
	StateIdle   = "idle"
	StateClosed = "closed"
)

// Default timings for local live watch.
const (
	DefaultPollInterval = 500 * time.Millisecond
	DefaultDebounce     = 250 * time.Millisecond
	DefaultIdleTimeout  = 15 * time.Second
)

// Event describes a local file watch update for a single traced session log.
type Event struct {
	LiveState string // "active" | "idle" | "closed"
	Reparse   bool
	Reason    string
	Offset    int64
	Size      int64
	Inode     uint64
	Err       error
}

// Options configures tailer timing and JSONL newline buffering behavior.
type Options struct {
	PollInterval   time.Duration
	Debounce       time.Duration
	IdleTimeout    time.Duration
	RequireNewline *bool
}

// DefaultOptions returns the standard live-watch configuration.
func DefaultOptions() Options {
	return Options{
		PollInterval: DefaultPollInterval,
		Debounce:     DefaultDebounce,
		IdleTimeout:  DefaultIdleTimeout,
	}
}

type fileSnapshot struct {
	inode     uint64
	size      int64
	mtimeNano int64
}

// Watch monitors a local session log file strictly read-only until ctx is
// cancelled. Events are delivered on the returned channel, which is closed
// cleanly when the watcher exits.
func Watch(ctx context.Context, path string, opts Options) (<-chan Event, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("tailer: path is empty")
	}

	targetPath := filepath.Clean(path)
	info, err := os.Stat(targetPath)
	if err != nil {
		return nil, fmt.Errorf("tailer: stat %q: %w", targetPath, err)
	}
	// Support directory-backed sessions (e.g. Kiro Format B) by watching messages.jsonl when present.
	if info.IsDir() {
		candidate := filepath.Join(targetPath, "messages.jsonl")
		fi, ferr := os.Stat(candidate)
		if ferr != nil {
			return nil, fmt.Errorf("tailer: path %q is a directory without messages.jsonl", targetPath)
		}
		targetPath = candidate
		info = fi
	}

	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Debounce <= 0 {
		opts.Debounce = DefaultDebounce
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}

	requireNewline := defaultRequireNewline(targetPath)
	if opts.RequireNewline != nil {
		requireNewline = *opts.RequireNewline
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("tailer: create fsnotify watcher: %w", err)
	}

	dirPath := filepath.Dir(targetPath)
	if err := watcher.Add(dirPath); err != nil {
		_ = watcher.Close()
		return nil, fmt.Errorf("tailer: watch parent dir %q: %w", dirPath, err)
	}
	// Also watch the file vnode directly so macOS kqueue delivers in-place Write events promptly.
	_ = watcher.Add(targetPath)

	ch := make(chan Event, 16)
	initialSnap := snapshotFromInfo(info)
	initialOffset := committedSize(targetPath, initialSnap.size, requireNewline)

	go runWatchLoop(ctx, watcher, targetPath, requireNewline, opts, initialSnap, initialOffset, ch)

	return ch, nil
}

func runWatchLoop(
	ctx context.Context,
	watcher *fsnotify.Watcher,
	targetPath string,
	requireNewline bool,
	opts Options,
	initialSnap fileSnapshot,
	initialOffset int64,
	ch chan<- Event,
) {
	defer close(ch)
	defer func() { _ = watcher.Close() }()

	pollTicker := time.NewTicker(opts.PollInterval)
	defer pollTicker.Stop()

	idleTimer := time.NewTimer(opts.IdleTimeout)
	defer stopTimer(idleTimer)

	var debounceTimer *time.Timer
	var debounceC <-chan time.Time
	defer func() {
		if debounceTimer != nil {
			stopTimer(debounceTimer)
		}
	}()

	state := StateActive
	snap := initialSnap
	emittedOffset := initialOffset
	missing := false
	truncatedPending := false
	rotatedPending := false

	pendingReparse := false
	pendingReason := ""
	var pendingSince time.Time
	var queuedSnap fileSnapshot
	maxCoalesce := 2 * opts.Debounce
	if maxCoalesce < 500*time.Millisecond {
		maxCoalesce = 500 * time.Millisecond
	}

	sendEvent := func(ev Event) bool {
		select {
		case ch <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	sendClosed := func() {
		select {
		case ch <- Event{
			LiveState: StateClosed,
			Reparse:   false,
			Reason:    "closed",
			Offset:    emittedOffset,
			Size:      snap.size,
			Inode:     snap.inode,
		}:
		default:
		}
	}

	resetIdle := func() {
		resetTimer(idleTimer, opts.IdleTimeout)
	}

	scheduleDebounce := func(reason string, cur fileSnapshot) {
		if pendingReparse && cur == queuedSnap && reasonPriority(reason) <= reasonPriority(pendingReason) {
			return
		}
		now := time.Now()
		if !pendingReparse {
			pendingReparse = true
			pendingReason = reason
			pendingSince = now
		} else if reasonPriority(reason) > reasonPriority(pendingReason) {
			pendingReason = reason
		}
		queuedSnap = cur

		// Cap total coalescing delay under continuous writes so updates stay responsive.
		delay := opts.Debounce
		if elapsed := now.Sub(pendingSince); elapsed >= maxCoalesce {
			delay = 0
		} else if remaining := maxCoalesce - elapsed; remaining < delay {
			delay = remaining
		}

		if debounceTimer == nil {
			debounceTimer = time.NewTimer(delay)
			debounceC = debounceTimer.C
		} else {
			resetTimer(debounceTimer, delay)
			debounceC = debounceTimer.C
		}
	}

	clearDebounce := func() {
		if debounceTimer != nil {
			stopTimer(debounceTimer)
		}
		debounceC = nil
		pendingReparse = false
		pendingReason = ""
		pendingSince = time.Time{}
		queuedSnap = fileSnapshot{}
	}

	checkFile := func() {
		info, err := os.Stat(targetPath)
		if err != nil {
			if os.IsNotExist(err) {
				if !missing {
					missing = true
					emittedOffset = 0
					truncatedPending = false
					rotatedPending = false
					snap = fileSnapshot{}
					clearDebounce()
					state = StateIdle
					sendEvent(Event{
						LiveState: StateIdle,
						Reparse:   false,
						Reason:    "removed",
						Offset:    0,
						Size:      0,
						Inode:     0,
					})
				}
			}
			return
		}

		cur := snapshotFromInfo(info)

		// File reappeared after removal.
		if missing {
			missing = false
			_ = watcher.Add(targetPath)
			snap = cur
			emittedOffset = 0
			state = StateActive
			resetIdle()
			if !requireNewline || cur.size == 0 || fileEndsWithNewline(targetPath, cur.size) {
				rotatedPending = false
				scheduleDebounce("rotated", cur)
			} else {
				rotatedPending = true
			}
			return
		}

		// Detect rotation (inode replaced).
		if cur.inode != 0 && snap.inode != 0 && cur.inode != snap.inode {
			_ = watcher.Remove(targetPath)
			_ = watcher.Add(targetPath)
			snap = cur
			emittedOffset = 0
			truncatedPending = false
			state = StateActive
			resetIdle()
			if !requireNewline || cur.size == 0 || fileEndsWithNewline(targetPath, cur.size) {
				rotatedPending = false
				scheduleDebounce("rotated", cur)
			} else {
				rotatedPending = true
			}
			return
		}

		// Detect truncation (file shrank below last observed or emitted offset).
		if cur.size < snap.size || cur.size < emittedOffset {
			snap = cur
			emittedOffset = 0
			state = StateActive
			resetIdle()
			if cur.size == 0 || !requireNewline || fileEndsWithNewline(targetPath, cur.size) {
				truncatedPending = false
				scheduleDebounce("truncated", cur)
			} else {
				truncatedPending = true
			}
			return
		}

		// Detect growth (append) or completion of a buffered partial write.
		if cur.size > emittedOffset {
			snap = cur
			// Buffer partial JSONL lines without emitting until trailing '\n' arrives.
			if requireNewline && !fileEndsWithNewline(targetPath, cur.size) {
				return
			}
			reason := "append"
			if rotatedPending {
				reason = "rotated"
				rotatedPending = false
			} else if truncatedPending {
				reason = "truncated"
				truncatedPending = false
			}
			state = StateActive
			resetIdle()
			scheduleDebounce(reason, cur)
			return
		}

		// Detect same-size in-place rewrite (mtime changed).
		if cur.size == snap.size && cur.size > 0 && cur.mtimeNano != snap.mtimeNano {
			snap = cur
			if requireNewline && !fileEndsWithNewline(targetPath, cur.size) {
				return
			}
			state = StateActive
			resetIdle()
			scheduleDebounce("modified", cur)
		}
	}

	// Emit initial snapshot immediately.
	if !sendEvent(Event{
		LiveState: StateActive,
		Reparse:   true,
		Reason:    "initial",
		Offset:    emittedOffset,
		Size:      snap.size,
		Inode:     snap.inode,
	}) {
		return
	}

	cleanTarget := filepath.Clean(targetPath)

	for {
		select {
		case <-ctx.Done():
			sendClosed()
			return

		case ev, ok := <-watcher.Events:
			if !ok {
				sendClosed()
				return
			}
			if filepath.Clean(ev.Name) != cleanTarget {
				continue
			}
			if ev.Op&(fsnotify.Create|fsnotify.Rename) != 0 {
				_ = watcher.Add(targetPath)
			}
			checkFile()

		case _, ok := <-watcher.Errors:
			if !ok {
				sendClosed()
				return
			}
			// Fall back smoothly to the os.Stat ticker on transient watcher errors.
			checkFile()

		case <-pollTicker.C:
			checkFile()

		case <-debounceC:
			if !pendingReparse {
				debounceC = nil
				continue
			}
			reason := pendingReason
			clearDebounce()

			// Re-verify on-disk state right before emitting so partial writes mid-debounce
			// don't emit a half-flushed state.
			if info, err := os.Stat(targetPath); err == nil {
				cur := snapshotFromInfo(info)
				if cur.inode != 0 && snap.inode != 0 && cur.inode != snap.inode {
					reason = "rotated"
					snap = cur
					emittedOffset = 0
				} else if cur.size < emittedOffset {
					reason = "truncated"
					snap = cur
					emittedOffset = 0
				} else {
					snap = cur
				}
				if requireNewline && cur.size > 0 && !fileEndsWithNewline(targetPath, cur.size) {
					if reason == "rotated" {
						rotatedPending = true
					} else if reason == "truncated" {
						truncatedPending = true
					}
					continue
				}
				emittedOffset = cur.size
			}

			state = StateActive
			resetIdle()
			if !sendEvent(Event{
				LiveState: StateActive,
				Reparse:   true,
				Reason:    reason,
				Offset:    emittedOffset,
				Size:      snap.size,
				Inode:     snap.inode,
			}) {
				return
			}

		case <-idleTimer.C:
			if pendingReparse || state != StateActive {
				continue
			}
			state = StateIdle
			if !sendEvent(Event{
				LiveState: StateIdle,
				Reparse:   false,
				Reason:    "idle_timeout",
				Offset:    emittedOffset,
				Size:      snap.size,
				Inode:     snap.inode,
			}) {
				return
			}
		}
	}
}

func snapshotFromInfo(info os.FileInfo) fileSnapshot {
	return fileSnapshot{
		inode:     fileInode(info),
		size:      info.Size(),
		mtimeNano: info.ModTime().UnixNano(),
	}
}

func defaultRequireNewline(path string) bool {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".zst"),
		strings.HasSuffix(lower, ".sqlite"),
		strings.HasSuffix(lower, ".db"),
		strings.HasSuffix(lower, ".json"):
		return false
	default:
		return true
	}
}

func committedSize(path string, size int64, requireNewline bool) int64 {
	if size <= 0 || !requireNewline {
		return size
	}
	if fileEndsWithNewline(path, size) {
		return size
	}
	// Find the end of the last complete '\n'-terminated line strictly read-only.
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	const chunkSize int64 = 4096
	buf := make([]byte, chunkSize)
	pos := size
	for pos > 0 {
		readLen := chunkSize
		if pos < readLen {
			readLen = pos
		}
		start := pos - readLen
		n, rerr := f.ReadAt(buf[:readLen], start)
		if n > 0 {
			for i := n - 1; i >= 0; i-- {
				if buf[i] == '\n' {
					return start + int64(i) + 1
				}
			}
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0
		}
		pos = start
	}
	return 0
}

func fileEndsWithNewline(path string, size int64) bool {
	if size <= 0 {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	var last [1]byte
	n, err := f.ReadAt(last[:], size-1)
	if n != 1 || (err != nil && !errors.Is(err, io.EOF)) {
		return false
	}
	return last[0] == '\n'
}

func reasonPriority(reason string) int {
	switch reason {
	case "rotated":
		return 4
	case "truncated":
		return 3
	case "modified":
		return 2
	case "append":
		return 1
	default:
		return 0
	}
}

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	stopTimer(t)
	t.Reset(d)
}
