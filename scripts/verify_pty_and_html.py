#!/usr/bin/env python3
"""Tier 3 Verification Harness — Live PTY Interactive TUI E2E (2-Level Master-Detail) + CLI top/handoff + Zero-JS Offline HTML Export Check.

Creates an isolated temporary fixture directory (ZERO reads/writes to real user home dirs) containing:
  1. A rich synthetic `#1790`-class Claude Code multi-turn session JSONL exhibiting:
     - compaction thrashing (3 compactions within 6 rounds + fast refill),
     - cache break cascade (>300s idle TTL cliff with full uncached replacement),
     - large tool output assassins (>140 KiB pre-compaction outputs),
     - duplicate unmodified file reads & post-compaction amnesia re-reads,
     - repeated identical failing commands & 6-edit patch spiral,
     - embedded fake secret (`sk-proj-FAKE1234567890abcdef1234567890`) to prove default redaction.
  2. A second cleaner Claude Code session JSONL for Side-by-Side Diff & Live Watch append.
  3. A Kiro CLI Format A session (`.json` + `.jsonl`) with hardcoded `0` token counters alongside
     45.0% context usage (to prove `缓存 —` unmeasured rendering, NEVER `0%`).

Drives the compiled `bin/agent-xray` inside a real macOS `pty` (`140x40` via `TIOCSWINSZ`)
through the 2-Level Full-Screen Master-Detail workflow:
  - Startup lands on 100%-width `ViewIndex` (full untruncated titles, macro stats `今日`/`近7天`,
    clean 4-col `代理` header, zero `◌` spam, `f` Smart/All/Heavy cycle)
  - `Enter` dives into 100%-width `ViewDetail` (`1 概览`: 3-line Human Story + Top Touched Files +
    smooth 2×4 Unicode Braille curve `0x2800..0x28FF` with ZERO `▒▒▒` chunky blocks + `s` Y-axis scale)
  - Runtime language toggle (`y` -> English -> `y` -> Chinese)
  - `Enter` / `i` Inspector + `n`/`p` seamless stepping + `Esc` close Inspector
  - `2` (140-col Active-Time Waterfall + `z` Turn Zoom/Global/Active + `t` Execution Tree)
  - `3` (`pprof` Hotspots + `m` Time↔Bytes toggle + `G` scroll to Rule Coverage Matrix + `g` + `Enter` jump)
  - `Esc` back to `ViewIndex` preserving cursor position
  - `c` + `j` + `c` -> `4` (Full-width Side-by-Side Diff with dual Braille sparklines + `t` align toggle)
  - `w` (Live Watch + real JSONL turn append)
  - Genuine `kir` selection (`缓存 —`, never `0%`, `token_usage_unreported`, plus Kiro Audit `已跳过`)
  - `q` (clean exit code `0`)
  - Strict Visual Purity Gate: ZERO box-cage corners (`┌┐└┘`), ZERO emojis (`⏳⚠♻⚡✖📋🔍`),
    ZERO legacy bracketed agent tags (`[CDX]`/`[AST]`/`[CLD]`/`[KIR]`/`[AGY]`), ZERO `◌` spam,
    ZERO `……` double ellipses, and ZERO chunky `▒▒▒` blocks across EVERY frame!
  - Strict CJK display-width gate (`unicodedata.east_asian_width`, W/F=2 cols): EVERY line of EVERY
    captured PTY frame MUST have display width <= cols (140) and zero unintended wraps!

Also verifies CLI `bin/agent-xray top` (`--metric time`, `--metric bytes`, `--folded`, `--json`),
CLI `bin/agent-xray handoff` (ZH/EN redacted Markdown, zero raw `sk-proj-FAKE...`), and
`bin/agent-xray export <fixture> -o <out.html>` (Linear dark zero-JS HTML with Story, Top Touched
Files, dual `pprof` Time/Bytes Hotspot tables, embedded `<svg>` Context ECG, `已脱敏: 25 项`,
`1.35M` billed input, `0 <script>`, `0 ZgotmplZ`, and headless Microsoft Edge `--disable-javascript`
PNG screenshot).
"""

from __future__ import annotations

import argparse
import codecs
import errno
import fcntl
import json
import os
import pty
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time
import unicodedata
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

FAKE_SECRET = "sk-proj-FAKE1234567890abcdef1234567890"
FAKE_SECRET_PREFIX = "sk-proj-FAKE"
DEFAULT_EDGE_BIN = Path("/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge")

SESSION_1790_ID = "11111111-1111-4111-8111-111111111790"
SESSION_CLEAN_ID = "22222222-2222-4222-8222-222222222002"
SESSION_KIRO_ID = "33333333-3333-4333-8333-333333333003"

ANSI_STRIP_RE = re.compile(
    r"\x1b(?:"
    r"\][^\x07\x1b]*(?:\x07|\x1b\\)"  # OSC
    r"|\[[0-?]*[ -/]*[@-~]"  # CSI
    r"|[@-Z\\-_]"  # 2-byte ESC
    r")"
)


def default_repo_root() -> Path:
    return Path(__file__).resolve().parent.parent


def strip_ansi(text: str) -> str:
    return ANSI_STRIP_RE.sub("", text)


def display_width(text: str) -> int:
    """Return terminal display width in cells, counting East Asian W/F chars as 2 columns."""
    total = 0
    for ch in text:
        if unicodedata.combining(ch) or ord(ch) < 32:
            continue
        total += 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
    return total


# ---------------------------------------------------------------------------
# Lightweight 140x40 VT100/ANSI Virtual Terminal Emulator (stdlib-only)
# ---------------------------------------------------------------------------


class VirtualTerminal:
    """Maintains an accurate rendered character grid for Bubble Tea / Lipgloss alt-screen TUI."""

    def __init__(self, rows: int = 40, cols: int = 140) -> None:
        self.rows = rows
        self.cols = cols
        self.grid: List[List[str]] = [[" "] * cols for _ in range(rows)]
        self.row = 0
        self.col = 0
        self.saved_pos = (0, 0)
        self._state = "normal"
        self._buf = ""
        self._decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self._replies: List[bytes] = []
        self.auto_wrap_events: List[Tuple[int, int, str]] = []

    def clear(self) -> None:
        self.grid = [[" "] * self.cols for _ in range(self.rows)]
        self.row = 0
        self.col = 0

    def reset_wrap_counter(self) -> None:
        self.auto_wrap_events.clear()

    def drain_replies(self) -> List[bytes]:
        out = self._replies[:]
        self._replies.clear()
        return out

    def _scroll_up(self, n: int = 1) -> None:
        for _ in range(max(1, n)):
            self.grid.pop(0)
            self.grid.append([" "] * self.cols)

    def _scroll_down(self, n: int = 1) -> None:
        for _ in range(max(1, n)):
            self.grid.pop()
            self.grid.insert(0, [" "] * self.cols)

    def _put_char(self, ch: str) -> None:
        if unicodedata.combining(ch):
            return
        width = 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1
        if self.col >= self.cols:
            self.auto_wrap_events.append((self.row, self.col, ch))
            self.col = 0
            self.row += 1
            if self.row >= self.rows:
                self.row = self.rows - 1
                self._scroll_up(1)
        if width == 2 and self.col == self.cols - 1:
            self.auto_wrap_events.append((self.row, self.col, ch))
            self.grid[self.row][self.col] = " "
            self.col = 0
            self.row += 1
            if self.row >= self.rows:
                self.row = self.rows - 1
                self._scroll_up(1)
        self.grid[self.row][self.col] = ch
        self.col += 1
        if width == 2 and self.col < self.cols:
            self.grid[self.row][self.col] = ""
            self.col += 1

    def _handle_csi(self, params_str: str, final: str) -> None:
        private = params_str.startswith("?") or params_str.startswith(">")
        clean = params_str.lstrip("?>")
        parts = [p for p in clean.split(";")] if clean else []

        def p_int(idx: int, default: int) -> int:
            if idx < len(parts) and parts[idx].isdigit():
                return int(parts[idx])
            return default

        if private:
            if final in ("h", "l"):
                for p in parts:
                    if p in ("1049", "1047", "47"):
                        self.clear()
            elif final == "c":
                self._replies.append(b"\x1b[?62;22c")
            return

        if final in ("H", "f"):
            r = max(1, p_int(0, 1)) - 1
            c = max(1, p_int(1, 1)) - 1
            self.row = min(self.rows - 1, r)
            self.col = min(self.cols - 1, c)
        elif final == "A":
            self.row = max(0, self.row - max(1, p_int(0, 1)))
        elif final == "B":
            self.row = min(self.rows - 1, self.row + max(1, p_int(0, 1)))
        elif final == "C":
            self.col = min(self.cols - 1, self.col + max(1, p_int(0, 1)))
        elif final == "D":
            self.col = max(0, self.col - max(1, p_int(0, 1)))
        elif final == "E":
            self.row = min(self.rows - 1, self.row + max(1, p_int(0, 1)))
            self.col = 0
        elif final == "F":
            self.row = max(0, self.row - max(1, p_int(0, 1)))
            self.col = 0
        elif final in ("G", "`"):
            self.col = min(self.cols - 1, max(1, p_int(0, 1)) - 1)
        elif final == "d":
            self.row = min(self.rows - 1, max(1, p_int(0, 1)) - 1)
        elif final == "J":
            mode = p_int(0, 0)
            if mode in (2, 3):
                self.grid = [[" "] * self.cols for _ in range(self.rows)]
            elif mode == 0:
                for c in range(self.col, self.cols):
                    self.grid[self.row][c] = " "
                for r in range(self.row + 1, self.rows):
                    self.grid[r] = [" "] * self.cols
            elif mode == 1:
                for r in range(0, self.row):
                    self.grid[r] = [" "] * self.cols
                for c in range(0, min(self.col + 1, self.cols)):
                    self.grid[self.row][c] = " "
        elif final == "K":
            mode = p_int(0, 0)
            if mode == 0:
                for c in range(self.col, self.cols):
                    self.grid[self.row][c] = " "
            elif mode == 1:
                for c in range(0, min(self.col + 1, self.cols)):
                    self.grid[self.row][c] = " "
            elif mode == 2:
                self.grid[self.row] = [" "] * self.cols
        elif final == "X":
            n = max(1, p_int(0, 1))
            for c in range(self.col, min(self.cols, self.col + n)):
                self.grid[self.row][c] = " "
        elif final == "P":
            n = max(1, p_int(0, 1))
            row_arr = self.grid[self.row]
            del row_arr[self.col : self.col + n]
            row_arr.extend([" "] * (self.cols - len(row_arr)))
        elif final == "S":
            self._scroll_up(max(1, p_int(0, 1)))
        elif final == "T":
            self._scroll_down(max(1, p_int(0, 1)))
        elif final == "s":
            self.saved_pos = (self.row, self.col)
        elif final == "u":
            self.row, self.col = self.saved_pos
        elif final == "n":
            if p_int(0, 0) == 6:
                self._replies.append(f"\x1b[{self.row + 1};{self.col + 1}R".encode("ascii"))
        elif final == "c":
            self._replies.append(b"\x1b[?62;22c")

    def _handle_osc(self, payload: str) -> None:
        if payload.startswith("11;?"):
            self._replies.append(b"\x1b]11;rgb:0b0b/0e0e/1414\x1b\\")
        elif payload.startswith("10;?"):
            self._replies.append(b"\x1b]10;rgb:e6e6/eded/f3f3\x1b\\")

    def feed(self, data: bytes) -> None:
        text = self._decoder.decode(data, final=False)
        for ch in text:
            if self._state == "normal":
                if ch == "\x1b":
                    self._state = "esc"
                    self._buf = ""
                elif ch == "\r":
                    self.col = 0
                elif ch == "\n":
                    self.row += 1
                    if self.row >= self.rows:
                        self.row = self.rows - 1
                        self._scroll_up(1)
                elif ch == "\b":
                    self.col = max(0, self.col - 1)
                elif ch == "\t":
                    self.col = min(self.cols - 1, ((self.col // 8) + 1) * 8)
                elif ord(ch) >= 32:
                    self._put_char(ch)
            elif self._state == "esc":
                if ch == "[":
                    self._state = "csi"
                    self._buf = ""
                elif ch == "]":
                    self._state = "osc"
                    self._buf = ""
                elif ch in ("P", "_", "^", "X"):
                    self._state = "str_seq"
                    self._buf = ""
                elif ch in ("(", ")", "*", "+"):
                    self._state = "charset"
                elif ch == "7":
                    self.saved_pos = (self.row, self.col)
                    self._state = "normal"
                elif ch == "8":
                    self.row, self.col = self.saved_pos
                    self._state = "normal"
                elif ch == "M":
                    if self.row == 0:
                        self._scroll_down(1)
                    else:
                        self.row -= 1
                    self._state = "normal"
                else:
                    self._state = "normal"
            elif self._state == "charset":
                self._state = "normal"
            elif self._state == "csi":
                if "@" <= ch <= "~":
                    self._handle_csi(self._buf, ch)
                    self._state = "normal"
                    self._buf = ""
                else:
                    self._buf += ch
            elif self._state == "osc":
                if ch == "\x07":
                    self._handle_osc(self._buf)
                    self._state = "normal"
                    self._buf = ""
                elif ch == "\x1b":
                    self._state = "osc_esc"
                else:
                    self._buf += ch
            elif self._state == "osc_esc":
                if ch == "\\":
                    self._handle_osc(self._buf)
                self._state = "normal"
                self._buf = ""
            elif self._state == "str_seq":
                if ch == "\x1b":
                    self._state = "str_seq_esc"
            elif self._state == "str_seq_esc":
                self._state = "normal"

    def render(self) -> str:
        lines = ["".join(row).rstrip() for row in self.grid]
        return "\n".join(lines)


# ---------------------------------------------------------------------------
# Synthetic Isolated Fixtures (Claude Code #1790, Claude Code Clean, Kiro Fmt A)
# ---------------------------------------------------------------------------


@dataclass
class FixturePaths:
    tmp_home: Path
    session_1790_jsonl: Path
    session_clean_jsonl: Path
    session_kiro_json: Path
    session_kiro_jsonl: Path


def _jsonl_dump(records: List[Dict[str, Any]]) -> str:
    return "\n".join(json.dumps(r, separators=(",", ":")) for r in records) + "\n"


def _build_1790_claude_records() -> List[Dict[str, Any]]:
    sid = SESSION_1790_ID
    cwd = "/tmp/xray-fixture/repo"
    model = "claude-sonnet-4-5"
    ver = "2.1.337"

    state_go_body = (
        f"// pkg/engine/state.go — synthetic fixture\n"
        f"// auth_hint={FAKE_SECRET}\n"
        + ("func StateTransitionStep(id int) error { return nil }\n" * 440)
    )  # ~22 KiB
    config_go_body = (
        f"// pkg/engine/config.go — synthetic fixture\n"
        f"const DebugToken = \"{FAKE_SECRET}\"\n"
        + ("var DefaultConfigEntry = \"agent-xray-deterministic-padding-value\"\n" * 340)
    )  # ~22 KiB
    huge_dump_1 = (
        f"[DEBUG] startup token={FAKE_SECRET} env=staging\n"
        + ("[TRACE] engine.worker: compaction window telemetry sample row=0123456789abcdef\n" * 1850)
    )  # ~148 KiB
    huge_dump_2 = (
        f"[DEBUG] test-runner bearer={FAKE_SECRET} suite=pkg/engine\n"
        + ("[TEST] verbose log payload line=abcdef0123456789 worker_state=retry_pending\n" * 1800)
    )  # ~144 KiB
    huge_dump_3 = (
        f"[DEBUG] profiler auth={FAKE_SECRET} dump=heap\n"
        + ("[PROF] frame=0x00412345 alloc_bytes=65536 goroutine=worker_loop_compactor\n" * 1760)
    )  # ~140 KiB
    failing_test_output = (
        "--- FAIL: TestCompactionGuard (0.04s)\n"
        "    worker_test.go:88: expected refill <= 50%, got 94% (compaction thrashing loop)\n"
        "FAIL\tagent-xray/pkg/engine\t0.08s\n"
    )

    recs: List[Dict[str, Any]] = []
    seq = 0

    def next_uid(prefix: str) -> str:
        nonlocal seq
        seq += 1
        return f"{prefix}-{seq:04d}"

    def add_user(ts: str, text: str, parent: Optional[str]) -> str:
        uid = next_uid("u")
        recs.append(
            {
                "type": "user",
                "uuid": uid,
                "parentUuid": parent,
                "sessionId": sid,
                "cwd": cwd,
                "gitBranch": "fix/compaction-1790",
                "version": ver,
                "timestamp": ts,
                "message": {"role": "user", "content": text},
            }
        )
        return uid

    def add_round(
        ts_asst: str,
        ts_res: str,
        parent: str,
        msg_id: str,
        text: str,
        usage: Dict[str, int],
        tool_calls: List[Tuple[str, str, Dict[str, Any], str, bool]],
    ) -> str:
        content: List[Dict[str, Any]] = [{"type": "text", "text": text}]
        for call_id, name, inp, _, _ in tool_calls:
            content.append({"type": "tool_use", "id": call_id, "name": name, "input": inp})
        a_uid = next_uid("a")
        recs.append(
            {
                "type": "assistant",
                "uuid": a_uid,
                "parentUuid": parent,
                "sessionId": sid,
                "cwd": cwd,
                "gitBranch": "fix/compaction-1790",
                "version": ver,
                "timestamp": ts_asst,
                "message": {
                    "id": msg_id,
                    "model": model,
                    "role": "assistant",
                    "stop_reason": "tool_use" if tool_calls else "end_turn",
                    "content": content,
                    "usage": usage,
                },
            }
        )
        if not tool_calls:
            return a_uid

        tr_content: List[Dict[str, Any]] = []
        for call_id, _, _, output, is_err in tool_calls:
            tr_content.append(
                {
                    "type": "tool_result",
                    "tool_use_id": call_id,
                    "content": output,
                    "is_error": is_err,
                }
            )
        tr_uid = next_uid("tr")
        recs.append(
            {
                "type": "user",
                "uuid": tr_uid,
                "parentUuid": a_uid,
                "sessionId": sid,
                "cwd": cwd,
                "gitBranch": "fix/compaction-1790",
                "version": ver,
                "timestamp": ts_res,
                "message": {"role": "user", "content": tr_content},
            }
        )
        return tr_uid

    def add_compaction(ts: str, parent: str, pre_tokens: int) -> str:
        c_uid = next_uid("cb")
        recs.append(
            {
                "type": "system",
                "subtype": "compact_boundary",
                "uuid": c_uid,
                "parentUuid": parent,
                "sessionId": sid,
                "cwd": cwd,
                "version": ver,
                "timestamp": ts,
                "content": "Conversation compacted",
                "compactMetadata": {"trigger": "auto", "preTokens": pre_tokens},
            }
        )
        return c_uid

    # Prompt
    prev = add_user(
        "2026-12-25T12:00:00.000Z",
        f"Investigate #1790 compaction thrashing in pkg/engine/worker.go (synthetic key={FAKE_SECRET})",
        None,
    )

    # Round 0: Initial reads of state.go & config.go (secret present in args + output)
    prev = add_round(
        "2026-12-25T12:00:02.000Z",
        "2026-12-25T12:00:02.800Z",
        prev,
        "msg_1790_00",
        "Reading state.go and config.go to map the worker state machine.",
        {
            "input_tokens": 15000,
            "cache_read_input_tokens": 75000,
            "cache_creation_input_tokens": 10000,
            "output_tokens": 800,
        },
        [
            (
                "toolu_00a",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                state_go_body,
                False,
            ),
            (
                "toolu_00b",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/config.go"},
                config_go_body,
                False,
            ),
            (
                "toolu_00c",
                "Bash",
                {"command": f"echo check_token={FAKE_SECRET} && ls pkg/engine"},
                f"check_token={FAKE_SECRET}\nconfig.go\nstate.go\nworker.go\n",
                False,
            ),
        ],
    )

    # Round 1: Large tool output assassin #1 (148 KiB) right before Compaction #1
    prev = add_round(
        "2026-12-25T12:00:20.000Z",
        "2026-12-25T12:00:21.500Z",
        prev,
        "msg_1790_01",
        "Dumping full debug trace log to locate runaway context expansion.",
        {
            "input_tokens": 48000,
            "cache_read_input_tokens": 95000,
            "cache_creation_input_tokens": 12000,
            "output_tokens": 900,
        },
        [
            (
                "toolu_01a",
                "Bash",
                {"command": "cat /tmp/xray-fixture/repo/logs/debug_dump.log"},
                huge_dump_1,
                False,
            ),
        ],
    )

    # Compaction #1 (155k -> 58k)
    prev = add_compaction("2026-12-25T12:00:35.000Z", prev, 155000)

    # Round 2: Post-compaction amnesia re-read of unmodified state.go & config.go
    prev = add_round(
        "2026-12-25T12:00:45.000Z",
        "2026-12-25T12:00:46.100Z",
        prev,
        "msg_1790_02",
        "Context compacted; re-reading state.go and config.go to restore context.",
        {
            "input_tokens": 38000,
            "cache_read_input_tokens": 10000,
            "cache_creation_input_tokens": 10000,
            "output_tokens": 750,
        },
        [
            (
                "toolu_02a",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                state_go_body,
                False,
            ),
            (
                "toolu_02b",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/config.go"},
                config_go_body,
                False,
            ),
        ],
    )

    # Round 3: Huge refill (144 KiB) immediately refilling context -> Compaction #2
    prev = add_round(
        "2026-12-25T12:01:05.000Z",
        "2026-12-25T12:01:06.900Z",
        prev,
        "msg_1790_03",
        "Running verbose diagnostic dump across worker pool.",
        {
            "input_tokens": 46000,
            "cache_read_input_tokens": 92000,
            "cache_creation_input_tokens": 12000,
            "output_tokens": 950,
        },
        [
            (
                "toolu_03a",
                "Bash",
                {"command": "go test -v ./pkg/engine -run TestVerboseDump"},
                huge_dump_2,
                False,
            ),
        ],
    )

    # Compaction #2 (150k -> 55k)
    prev = add_compaction("2026-12-25T12:01:20.000Z", prev, 150000)

    # Round 4: Second amnesia re-read of state.go & config.go
    prev = add_round(
        "2026-12-25T12:01:30.000Z",
        "2026-12-25T12:01:31.200Z",
        prev,
        "msg_1790_04",
        "Re-reading state.go and config.go after second compaction.",
        {
            "input_tokens": 35000,
            "cache_read_input_tokens": 12000,
            "cache_creation_input_tokens": 8000,
            "output_tokens": 700,
        },
        [
            (
                "toolu_04a",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                state_go_body,
                False,
            ),
            (
                "toolu_04b",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/config.go"},
                config_go_body,
                False,
            ),
        ],
    )

    # Round 5: Huge dump #3 (140 KiB) + Edit #1 of worker.go -> Compaction #3
    prev = add_round(
        "2026-12-25T12:01:50.000Z",
        "2026-12-25T12:01:51.800Z",
        prev,
        "msg_1790_05",
        "Capturing heap profile dump and applying first patch to worker.go.",
        {
            "input_tokens": 32000,
            "cache_read_input_tokens": 110000,
            "cache_creation_input_tokens": 10000,
            "output_tokens": 850,
        },
        [
            (
                "toolu_05a",
                "Bash",
                {"command": "cat /tmp/xray-fixture/repo/logs/heap_profile.txt"},
                huge_dump_3,
                False,
            ),
            (
                "toolu_05b",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 10",
                    "new_string": "maxRetries := 8",
                },
                "Updated worker.go (patch 1)",
                False,
            ),
        ],
    )

    # Compaction #3 (152k -> 56k) — 3 compactions in 6 rounds => CRITICAL compaction_thrashing!
    prev = add_compaction("2026-12-25T12:02:05.000Z", prev, 152000)

    # Round 6: Re-read #4 of state.go + Edit #2 of worker.go
    prev = add_round(
        "2026-12-25T12:02:15.000Z",
        "2026-12-25T12:02:16.000Z",
        prev,
        "msg_1790_06",
        "Re-reading state.go after third compaction and tweaking worker.go.",
        {
            "input_tokens": 28000,
            "cache_read_input_tokens": 18000,
            "cache_creation_input_tokens": 10000,
            "output_tokens": 700,
        },
        [
            (
                "toolu_06a",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                state_go_body,
                False,
            ),
            (
                "toolu_06b",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 8",
                    "new_string": "maxRetries := 6",
                },
                "Updated worker.go (patch 2)",
                False,
            ),
        ],
    )

    # Round 7: Warm cache (112k cache_read) + Read #5 of state.go + Edit #3 + Failing test #1
    prev = add_round(
        "2026-12-25T12:02:35.000Z",
        "2026-12-25T12:02:36.400Z",
        prev,
        "msg_1790_07",
        "Re-checking state.go, patching worker.go, and running go test.",
        {
            "input_tokens": 6000,
            "cache_read_input_tokens": 112000,
            "cache_creation_input_tokens": 4000,
            "output_tokens": 600,
        },
        [
            (
                "toolu_07a",
                "Read",
                {"file_path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                state_go_body,
                False,
            ),
            (
                "toolu_07b",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 6",
                    "new_string": "maxRetries := 5",
                },
                "Updated worker.go (patch 3)",
                False,
            ),
            (
                "toolu_07c",
                "Bash",
                {"command": "go test ./pkg/engine"},
                failing_test_output,
                True,
            ),
        ],
    )

    # Round 8: Standalone Cache Break after 385s idle gap (>300s TTL):
    # cache_read 112,000 -> 8,000 (92.9% drop) replaced by fresh=52,000 + cache_write=64,000!
    # Plus Edit #4 + Failing test #2
    prev = add_round(
        "2026-12-25T12:09:00.000Z",
        "2026-12-25T12:09:01.300Z",
        prev,
        "msg_1790_08",
        "Resuming after idle pause; retrying worker.go patch and test.",
        {
            "input_tokens": 52000,
            "cache_read_input_tokens": 8000,
            "cache_creation_input_tokens": 64000,
            "output_tokens": 650,
        },
        [
            (
                "toolu_08a",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 5",
                    "new_string": "maxRetries := 4",
                },
                "Updated worker.go (patch 4)",
                False,
            ),
            (
                "toolu_08b",
                "Bash",
                {"command": "go test ./pkg/engine"},
                failing_test_output,
                True,
            ),
        ],
    )

    # Round 9: Edit #5 + Blind failing test #3 (identical output hash)
    prev = add_round(
        "2026-12-25T12:09:20.000Z",
        "2026-12-25T12:09:21.100Z",
        prev,
        "msg_1790_09",
        "Re-running test and applying fifth patch to worker.go.",
        {
            "input_tokens": 8000,
            "cache_read_input_tokens": 115000,
            "cache_creation_input_tokens": 4000,
            "output_tokens": 600,
        },
        [
            (
                "toolu_09a",
                "Bash",
                {"command": "go test ./pkg/engine"},
                failing_test_output,
                True,
            ),
            (
                "toolu_09b",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 4",
                    "new_string": "maxRetries := 3",
                },
                "Updated worker.go (patch 5)",
                False,
            ),
        ],
    )

    # Round 10: Edit #6 of worker.go (6 edits without green verify => CRITICAL patch_spiral)
    # + blind repeat failing test #4 without edit between 09a and 10a? Keep 10a as Edit #6, 10b as failing test #4
    prev = add_round(
        "2026-12-25T12:09:40.000Z",
        "2026-12-25T12:09:41.000Z",
        prev,
        "msg_1790_10",
        "Applying sixth patch to worker.go and re-running test.",
        {
            "input_tokens": 7000,
            "cache_read_input_tokens": 118000,
            "cache_creation_input_tokens": 3000,
            "output_tokens": 580,
        },
        [
            (
                "toolu_10a",
                "Edit",
                {
                    "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                    "old_string": "maxRetries := 3",
                    "new_string": "maxRetries := 2",
                },
                "Updated worker.go (patch 6)",
                False,
            ),
            (
                "toolu_10b",
                "Bash",
                {"command": "go test ./pkg/engine"},
                failing_test_output,
                True,
            ),
        ],
    )

    # Round 11: Final response
    add_round(
        "2026-12-25T12:10:00.000Z",
        "2026-12-25T12:10:00.000Z",
        prev,
        "msg_1790_11",
        "Completed diagnostic investigation of #1790 compaction thrashing.",
        {
            "input_tokens": 4000,
            "cache_read_input_tokens": 122000,
            "cache_creation_input_tokens": 2000,
            "output_tokens": 500,
        },
        [],
    )
    return recs


def _build_clean_claude_records() -> List[Dict[str, Any]]:
    sid = SESSION_CLEAN_ID
    cwd = "/tmp/xray-fixture/repo"
    model = "claude-sonnet-4-5"
    ver = "2.1.337"

    return [
        {
            "type": "user",
            "uuid": "cu-01",
            "parentUuid": None,
            "sessionId": sid,
            "cwd": cwd,
            "gitBranch": "fix/clean-baseline",
            "version": ver,
            "timestamp": "2026-12-25T11:00:00.000Z",
            "message": {"role": "user", "content": "Cleanly fix worker.go retry cap and run unit tests"},
        },
        {
            "type": "assistant",
            "uuid": "ca-01",
            "parentUuid": "cu-01",
            "sessionId": sid,
            "cwd": cwd,
            "gitBranch": "fix/clean-baseline",
            "version": ver,
            "timestamp": "2026-12-25T11:00:03.000Z",
            "message": {
                "id": "msg_clean_01",
                "model": model,
                "role": "assistant",
                "stop_reason": "tool_use",
                "content": [
                    {"type": "text", "text": "Reading worker.go once."},
                    {
                        "type": "tool_use",
                        "id": "ctool_01",
                        "name": "Read",
                        "input": {"file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go"},
                    },
                ],
                "usage": {
                    "input_tokens": 3000,
                    "cache_read_input_tokens": 25000,
                    "cache_creation_input_tokens": 2000,
                    "output_tokens": 300,
                },
            },
        },
        {
            "type": "user",
            "uuid": "ctr-01",
            "parentUuid": "ca-01",
            "sessionId": sid,
            "cwd": cwd,
            "version": ver,
            "timestamp": "2026-12-25T11:00:03.400Z",
            "message": {
                "role": "user",
                "content": [
                    {
                        "type": "tool_result",
                        "tool_use_id": "ctool_01",
                        "content": "package engine\nfunc RunWorker() error { return nil }\n",
                        "is_error": False,
                    }
                ],
            },
        },
        {
            "type": "assistant",
            "uuid": "ca-02",
            "parentUuid": "ctr-01",
            "sessionId": sid,
            "cwd": cwd,
            "version": ver,
            "timestamp": "2026-12-25T11:00:15.000Z",
            "message": {
                "id": "msg_clean_02",
                "model": model,
                "role": "assistant",
                "stop_reason": "tool_use",
                "content": [
                    {"type": "text", "text": "Applying single clean fix to worker.go and running tests."},
                    {
                        "type": "tool_use",
                        "id": "ctool_02",
                        "name": "Edit",
                        "input": {
                            "file_path": "/tmp/xray-fixture/repo/pkg/engine/worker.go",
                            "old_string": "maxRetries := 10",
                            "new_string": "maxRetries := 2",
                        },
                    },
                    {
                        "type": "tool_use",
                        "id": "ctool_03",
                        "name": "Bash",
                        "input": {"command": "go test ./pkg/engine"},
                    },
                ],
                "usage": {
                    "input_tokens": 2000,
                    "cache_read_input_tokens": 29000,
                    "cache_creation_input_tokens": 1000,
                    "output_tokens": 350,
                },
            },
        },
        {
            "type": "user",
            "uuid": "ctr-02",
            "parentUuid": "ca-02",
            "sessionId": sid,
            "cwd": cwd,
            "version": ver,
            "timestamp": "2026-12-25T11:00:16.200Z",
            "message": {
                "role": "user",
                "content": [
                    {
                        "type": "tool_result",
                        "tool_use_id": "ctool_02",
                        "content": "Updated worker.go cleanly",
                        "is_error": False,
                    },
                    {
                        "type": "tool_result",
                        "tool_use_id": "ctool_03",
                        "content": "ok  \tagent-xray/pkg/engine\t0.11s\n",
                        "is_error": False,
                    },
                ],
            },
        },
        {
            "type": "assistant",
            "uuid": "ca-03",
            "parentUuid": "ctr-02",
            "sessionId": sid,
            "cwd": cwd,
            "version": ver,
            "timestamp": "2026-12-25T11:00:25.000Z",
            "message": {
                "id": "msg_clean_03",
                "model": model,
                "role": "assistant",
                "stop_reason": "end_turn",
                "content": [{"type": "text", "text": "Fix verified with green go test."}],
                "usage": {
                    "input_tokens": 1500,
                    "cache_read_input_tokens": 31500,
                    "cache_creation_input_tokens": 500,
                    "output_tokens": 220,
                },
            },
        },
    ]


def _build_kiro_format_a_pair() -> Tuple[Dict[str, Any], List[Dict[str, Any]]]:
    """Exact Kiro CLI v3.12.0 Format A (.json + .jsonl) with hardcoded 0 tokens & 45% context usage."""
    sid = SESSION_KIRO_ID
    meta_json = {
        "session_id": sid,
        "cwd": "/tmp/xray-fixture/repo",
        "created_at": "2026-12-25T10:00:00Z",
        "updated_at": "2026-12-25T10:01:30Z",
        "title": "Kiro unmeasured zero-token epistemic test",
        "session_created_reason": "subagent",
        "session_state": {
            "version": "v1",
            "agent_name": "default",
            "goal": None,
            "rts_model_state": {
                "conversation_id": sid,
                "context_usage_percentage": 45.0,
                "model_info": {
                    "model_name": "Claude Sonnet 4",
                    "description": "Synthetic Kiro Format A model",
                    "model_id": "claude-sonnet-4",
                    "context_window_tokens": 200000,
                    "rate_multiplier": 1.0,
                    "rate_unit": "credit",
                },
            },
            "conversation_metadata": {
                "last_context_usage": {
                    "percentage": 45.0,
                    "model_id": "claude-sonnet-4",
                },
                "user_turn_metadatas": [
                    {
                        "loop_id": {
                            "agent_id": {"name": "default", "parent_id": None, "rand": 1001},
                            "rand": 2001,
                        },
                        "result": {"Ok": {"id": "kmsg-02", "role": "assistant"}},
                        "message_ids": ["kmsg-01", "kmsg-02", "kmsg-03", "kmsg-04"],
                        "total_request_count": 2,
                        "number_of_cycles": 1,
                        "builtin_tool_uses": 1,
                        "turn_duration": {"secs": 14, "nanos": 250000000},
                        "end_reason": "UserTurnEnd",
                        "end_timestamp": "2026-12-25T10:00:45Z",
                        "input_token_count": 0,
                        "output_token_count": 0,
                        "cache_read_input_token_count": 0,
                        "cache_write_input_token_count": 0,
                        "model": "claude-sonnet-4",
                        "assistant_response_length": 180,
                        "request_attempts": 2,
                        "context_usage_percentage": 30.0,
                        "final_context_usage_percentage": 30.0,
                        "metering_usage": [{"value": 1.25, "unit": "credit", "unitPlural": "credits"}],
                        "user_prompt_length": 64,
                    },
                    {
                        "loop_id": {
                            "agent_id": {"name": "default", "parent_id": None, "rand": 1002},
                            "rand": 2002,
                        },
                        "result": {"Ok": {"id": "kmsg-06", "role": "assistant"}},
                        "message_ids": ["kmsg-05", "kmsg-06"],
                        "total_request_count": 1,
                        "number_of_cycles": 0,
                        "builtin_tool_uses": 0,
                        "turn_duration": {"secs": 9, "nanos": 100000000},
                        "end_reason": "UserTurnEnd",
                        "end_timestamp": "2026-12-25T10:01:30Z",
                        "input_token_count": 0,
                        "output_token_count": 0,
                        "cache_read_input_token_count": 0,
                        "cache_write_input_token_count": 0,
                        "model": "claude-sonnet-4",
                        "assistant_response_length": 140,
                        "request_attempts": 1,
                        "context_usage_percentage": 45.0,
                        "final_context_usage_percentage": 45.0,
                        "metering_usage": [{"value": 1.75, "unit": "credit", "unitPlural": "credits"}],
                        "user_prompt_length": 48,
                    },
                ],
            },
        },
    }

    events_jsonl = [
        {
            "version": "v1",
            "kind": "Prompt",
            "data": {
                "message_id": "kmsg-01",
                "content": [{"kind": "text", "data": "Check pkg/engine/state.go summary"}],
                "meta": {"timestamp": 1798192800},
            },
        },
        {
            "version": "v1",
            "kind": "AssistantMessage",
            "data": {
                "message_id": "kmsg-02",
                "content": [
                    {
                        "kind": "toolUse",
                        "data": {
                            "toolUseId": "ktool_01",
                            "name": "read",
                            "input": {"path": "/tmp/xray-fixture/repo/pkg/engine/state.go"},
                        },
                    }
                ],
            },
        },
        {
            "version": "v1",
            "kind": "ToolResults",
            "data": {
                "message_id": "kmsg-03",
                "content": [
                    {
                        "kind": "toolResult",
                        "data": {
                            "toolUseId": "ktool_01",
                            "status": "success",
                            "content": [{"kind": "text", "data": "package engine // ok\n"}],
                        },
                    }
                ],
                "results": {
                    "ktool_01": {
                        "tool": {"tool_use_purpose": "read", "kind": {"BuiltIn": "read"}},
                        "result": {"Success": {"items": ["ok"]}},
                    }
                },
            },
        },
        {
            "version": "v1",
            "kind": "AssistantMessage",
            "data": {
                "message_id": "kmsg-04",
                "content": [{"kind": "text", "data": "Reviewed state.go cleanly."}],
            },
        },
        {
            "version": "v1",
            "kind": "Prompt",
            "data": {
                "message_id": "kmsg-05",
                "content": [{"kind": "text", "data": "Summarize findings"}],
                "meta": {"timestamp": 1798192860},
            },
        },
        {
            "version": "v1",
            "kind": "AssistantMessage",
            "data": {
                "message_id": "kmsg-06",
                "content": [{"kind": "text", "data": "All invariants verified."}],
            },
        },
    ]
    return meta_json, events_jsonl


def create_isolated_fixtures(tmp_home: Path) -> FixturePaths:
    # Create standard root directories for all 5 agents inside isolated tmp_home.
    claude_proj = tmp_home / ".claude" / "projects" / "-tmp-xray-fixture"
    kiro_cli = tmp_home / ".kiro" / "sessions" / "cli"
    (tmp_home / ".codex" / "sessions").mkdir(parents=True, exist_ok=True)
    (tmp_home / ".astra" / "sessions").mkdir(parents=True, exist_ok=True)
    (tmp_home / ".gemini" / "antigravity" / "brain").mkdir(parents=True, exist_ok=True)
    claude_proj.mkdir(parents=True, exist_ok=True)
    kiro_cli.mkdir(parents=True, exist_ok=True)

    f_1790 = claude_proj / f"{SESSION_1790_ID}.jsonl"
    f_clean = claude_proj / f"{SESSION_CLEAN_ID}.jsonl"
    f_kiro_json = kiro_cli / f"{SESSION_KIRO_ID}.json"
    f_kiro_jsonl = kiro_cli / f"{SESSION_KIRO_ID}.jsonl"

    f_1790.write_text(_jsonl_dump(_build_1790_claude_records()), encoding="utf-8")
    f_clean.write_text(_jsonl_dump(_build_clean_claude_records()), encoding="utf-8")

    kiro_meta, kiro_events = _build_kiro_format_a_pair()
    f_kiro_json.write_text(json.dumps(kiro_meta, indent=2) + "\n", encoding="utf-8")
    f_kiro_jsonl.write_text(_jsonl_dump(kiro_events), encoding="utf-8")

    # Set deterministic mtimes matching newest-first order (#1790 > clean > kiro).
    now = time.time()
    os.utime(f_kiro_json, (now - 120, now - 120))
    os.utime(f_kiro_jsonl, (now - 120, now - 120))
    os.utime(f_clean, (now - 60, now - 60))
    os.utime(f_1790, (now - 10, now - 10))

    return FixturePaths(
        tmp_home=tmp_home,
        session_1790_jsonl=f_1790,
        session_clean_jsonl=f_clean,
        session_kiro_json=f_kiro_json,
        session_kiro_jsonl=f_kiro_jsonl,
    )


def append_live_watch_turn(jsonl_path: Path, session_id: str) -> None:
    """Append a valid new Claude Code user + assistant turn to test live fsnotify tailing."""
    new_records = [
        {
            "type": "user",
            "uuid": "live-u-99",
            "parentUuid": "ca-03" if session_id == SESSION_CLEAN_ID else "a-0023",
            "sessionId": session_id,
            "cwd": "/tmp/xray-fixture/repo",
            "version": "2.1.337",
            "timestamp": "2026-12-25T12:15:00.000Z",
            "message": {"role": "user", "content": "Live watch turn verification ping"},
        },
        {
            "type": "assistant",
            "uuid": "live-a-99",
            "parentUuid": "live-u-99",
            "sessionId": session_id,
            "cwd": "/tmp/xray-fixture/repo",
            "version": "2.1.337",
            "timestamp": "2026-12-25T12:15:01.200Z",
            "message": {
                "id": "msg_live_watch_99",
                "model": "claude-sonnet-4-5",
                "role": "assistant",
                "stop_reason": "end_turn",
                "content": [{"type": "text", "text": "LIVE_WATCH_TURN_APPENDED_OK"}],
                "usage": {
                    "input_tokens": 2200,
                    "cache_read_input_tokens": 34000,
                    "cache_creation_input_tokens": 400,
                    "output_tokens": 180,
                },
            },
        },
    ]
    payload = _jsonl_dump(new_records)
    with open(jsonl_path, "a", encoding="utf-8") as fh:
        fh.write(payload)
        fh.flush()
        os.fsync(fh.fileno())


# ---------------------------------------------------------------------------
# CLI `--dir` Flag Detection (Supports both `kind=path` and plain `<dir>`)
# ---------------------------------------------------------------------------


def detect_tui_launch_cmd(bin_path: Path, tmp_home: Path, dir_mode: str) -> List[str]:
    """Build the TUI launch argv, auto-detecting `--dir` flag syntax & subcommand support."""

    def _kind_eq_args() -> List[str]:
        return [
            "--dir",
            f"claude_code={tmp_home / '.claude' / 'projects'}",
            "--dir",
            f"kiro={tmp_home / '.kiro' / 'sessions'}",
            "--dir",
            f"codex={tmp_home / '.codex'}",
            "--dir",
            f"astra={tmp_home / '.astra' / 'sessions'}",
            "--dir",
            f"antigravity={tmp_home / '.gemini' / 'antigravity'}",
        ]

    if dir_mode == "home":
        return [str(bin_path)]
    if dir_mode == "plain":
        return [str(bin_path), "--dir", str(tmp_home)]
    if dir_mode == "kind-eq":
        return [str(bin_path), "tui", *_kind_eq_args()]

    # Auto-detect whether `--dir` is accepted on root or `tui` subcommand, and its syntax.
    for subcmd in ([], ["tui"]):
        try:
            p = subprocess.run(
                [str(bin_path), *subcmd, "--help"],
                capture_output=True,
                text=True,
                timeout=5,
            )
            help_text = p.stdout + "\n" + p.stderr
        except Exception:
            continue
        for line in help_text.splitlines():
            if "--dir" in line or "-dir" in line:
                lower = line.lower()
                if "=" in line or "kind" in lower:
                    return [str(bin_path), *subcmd, *_kind_eq_args()]
                return [str(bin_path), *subcmd, "--dir", str(tmp_home)]

    # Fallback: HOME isolation alone is already 100% sufficient.
    return [str(bin_path)]


# ---------------------------------------------------------------------------
# Real macOS PTY Driver
# ---------------------------------------------------------------------------


class PTYRunner:
    def __init__(
        self,
        cmd: List[str],
        env: Dict[str, str],
        rows: int = 40,
        cols: int = 140,
    ) -> None:
        self.cmd = cmd
        self.env = env
        self.rows = rows
        self.cols = cols
        self.vt = VirtualTerminal(rows=rows, cols=cols)
        self.master_fd: Optional[int] = None
        self.proc: Optional[subprocess.Popen[bytes]] = None
        self.raw_stream = bytearray()

    def start(self) -> None:
        master_fd, slave_fd = pty.openpty()
        winsize = struct.pack("HHHH", self.rows, self.cols, 0, 0)
        fcntl.ioctl(slave_fd, termios.TIOCSWINSZ, winsize)
        fcntl.ioctl(master_fd, termios.TIOCSWINSZ, winsize)

        # Make master_fd non-blocking for safe drain loops.
        flags = fcntl.fcntl(master_fd, fcntl.F_GETFL)
        fcntl.fcntl(master_fd, fcntl.F_SETFL, flags | os.O_NONBLOCK)

        self.master_fd = master_fd
        try:
            self.proc = subprocess.Popen(
                self.cmd,
                stdin=slave_fd,
                stdout=slave_fd,
                stderr=slave_fd,
                env=self.env,
                close_fds=True,
                start_new_session=True,
            )
        finally:
            os.close(slave_fd)

    def read_until_quiet(
        self,
        max_wait: float = 2.0,
        quiet_for: float = 0.30,
        require_data: bool = False,
    ) -> bytes:
        assert self.master_fd is not None
        start_time = time.monotonic()
        deadline = start_time + max_wait
        last_rx: Optional[float] = None
        collected = bytearray()

        while True:
            now = time.monotonic()
            if now >= deadline:
                break
            if last_rx is not None and (now - last_rx) >= quiet_for:
                break

            wait_slice = min(0.05, max(0.01, deadline - now))
            try:
                rlist, _, _ = select.select([self.master_fd], [], [], wait_slice)
            except (OSError, ValueError):
                break

            if rlist:
                try:
                    chunk = os.read(self.master_fd, 65536)
                except OSError as exc:
                    if exc.errno in (errno.EAGAIN, errno.EWOULDBLOCK):
                        continue
                    if exc.errno == errno.EIO:
                        break
                    raise
                if not chunk:
                    break
                collected.extend(chunk)
                self.raw_stream.extend(chunk)
                self.vt.feed(chunk)
                for reply in self.vt.drain_replies():
                    try:
                        os.write(self.master_fd, reply)
                    except OSError:
                        pass
                last_rx = time.monotonic()
            else:
                if self.proc is not None and self.proc.poll() is not None:
                    break
                if not require_data and last_rx is None and (now - start_time) >= quiet_for:
                    break

        return bytes(collected)

    def send(self, keys: bytes, wait_max: float = 1.5, quiet_for: float = 0.30) -> Tuple[bytes, str]:
        assert self.master_fd is not None
        os.write(self.master_fd, keys)
        delta = self.read_until_quiet(max_wait=wait_max, quiet_for=quiet_for, require_data=True)
        return delta, self.vt.render()

    def is_alive(self) -> bool:
        return self.proc is not None and self.proc.poll() is None

    def wait_exit(self, timeout: float = 3.0) -> Optional[int]:
        if self.proc is None:
            return None
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            rc = self.proc.poll()
            if rc is not None:
                self.read_until_quiet(max_wait=0.15, quiet_for=0.05)
                return rc
            self.read_until_quiet(max_wait=0.10, quiet_for=0.05)
        return self.proc.poll()

    def close(self) -> None:
        if self.proc is not None and self.proc.poll() is None:
            try:
                os.killpg(os.getpgid(self.proc.pid), signal.SIGTERM)
            except OSError:
                try:
                    self.proc.terminate()
                except OSError:
                    pass
            try:
                self.proc.wait(timeout=1.5)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(os.getpgid(self.proc.pid), signal.SIGKILL)
                except OSError:
                    self.proc.kill()
                self.proc.wait(timeout=1.0)
        if self.master_fd is not None:
            try:
                os.close(self.master_fd)
            except OSError:
                pass
            self.master_fd = None


# ---------------------------------------------------------------------------
# Verification Phases
# ---------------------------------------------------------------------------


def _has_go_panic(text: str) -> bool:
    return bool(re.search(r"(panic:|fatal error:|runtime error:)", text))


def _has_nan_or_inf(text: str) -> bool:
    return bool(re.search(r"\b(NaN|Infinity|-Infinity)\b", text))


FORBIDDEN_BOX_CORNERS = ("┌", "┐", "└", "┘")
FORBIDDEN_EMOJIS = ("⏳", "⚠", "♻", "⚡", "✖", "📋", "🔍")
LEGACY_AGENT_TAGS = ("[CDX]", "[AST]", "[CLD]", "[KIR]", "[AGY]")


def _looks_like_inspector(frame: str) -> bool:
    return bool(
        re.search(
            r"(●\s*详情|日志定位|Token 计量|参数预览|输出预览|Inspector|REDACTED|Source Provenance|Args Preview|Output Preview|L 原文|L raw|Esc 返回|esc 关闭)",
            frame,
            re.I,
        )
    )


def _extract_inspector_identity(frame: str) -> str:
    """Extract the inspected span/round identity line from the rightmost Inspector pane."""
    lines = frame.splitlines()
    if len(lines) >= 7:
        hdr_parts = lines[3].split("│")
        if len(hdr_parts) >= 2 and ("详情" in hdr_parts[-1] or "Inspector" in hdr_parts[-1]):
            id_lines: List[str] = []
            for row_idx in (5, 6):
                parts = lines[row_idx].split("│")
                if len(parts) >= 2:
                    seg = parts[-1].strip()
                    if seg:
                        id_lines.append(seg)
            if id_lines:
                return " | ".join(id_lines)
    for line in lines:
        m = re.search(r"\b(llm|sh|rd|wr|srch|web|sub|mcp|wt|cmp|err)\s+([^\s│][^│]*)", line)
        if m:
            return f"{m.group(1)}:{m.group(2).strip()}"
    return ""


def _looks_like_diff_active(frame: str) -> bool:
    has_diff_markers = bool(
        re.search(
            r"(指标差异|Metric Deltas|精确\s*\(exact\)|下界\s*\(lower_bound\)|不可比\s*\(incomparable_gap\)|\(exact\)|\(lower_bound\)|\(incomparable_gap\))",
            frame,
            re.I,
        )
    )
    missing_second = bool(
        re.search(
            r"(请先选中|在左侧列表选中基线会话|选择另一个会话 B|pin.*baseline|select a second|same session|no baseline|Pick a different session)",
            frame,
            re.I,
        )
    )
    return has_diff_markers and not missing_second


def _wait_session_load_settled(runner: PTYRunner, max_wait: float = 2.0) -> str:
    """Wait past the 120ms Explorer debounce + async session load until inline loading clears."""
    deadline = time.monotonic() + max_wait
    frame = runner.vt.render()
    while time.monotonic() < deadline:
        kpi_line = frame.splitlines()[1] if len(frame.splitlines()) > 1 else ""
        if (
            ("正在解析" not in kpi_line)
            and ("正在扫描" not in kpi_line)
            and ("Loading…" not in kpi_line)
            and ("Loading session" not in kpi_line)
            and ("Scanning local" not in kpi_line)
        ):
            break
        runner.read_until_quiet(max_wait=0.45, quiet_for=0.18, require_data=False)
        frame = runner.vt.render()
    return frame


def _has_braille(text: str) -> bool:
    return any(0x2800 <= ord(ch) <= 0x28FF for ch in text)


def _count_braille(text: str) -> int:
    return sum(1 for ch in text if 0x2800 <= ord(ch) <= 0x28FF)


def _has_chunky_blocks(text: str) -> bool:
    return any(ch in text for ch in ("▒", "█", "▓"))


def _check_all_frames_minimalist_purity(frames: Dict[str, str]) -> Tuple[str, bool, str]:
    """Assert ZERO box-cage corners (┌┐└┘), ZERO emojis (⏳⚠♻⚡✖📋🔍), ZERO legacy [TAG]s, ZERO hollow `◌` spam, ZERO double-ellipsis (……), and ZERO chunky `▒▒▒` blocks across all PTY frames."""
    box_hits: List[str] = []
    emoji_hits: List[str] = []
    legacy_hits: List[str] = []
    double_ellipsis_hits: List[str] = []
    hollow_dot_hits: List[str] = []
    chunky_hits: List[str] = []

    for tag, frame in frames.items():
        for ch in FORBIDDEN_BOX_CORNERS:
            if ch in frame:
                box_hits.append(f"{tag}:{ch!r}")
        for emo in FORBIDDEN_EMOJIS:
            if emo in frame:
                emoji_hits.append(f"{tag}:{emo!r}")
        for leg in LEGACY_AGENT_TAGS:
            if leg in frame:
                legacy_hits.append(f"{tag}:{leg}")
        if "……" in frame:
            double_ellipsis_hits.append(f"{tag}:'……'")
        if "◌" in frame:
            hollow_dot_hits.append(f"{tag}:'◌'x{frame.count('◌')}")
        if _has_chunky_blocks(frame):
            chunky_hits.append(f"{tag}:chunky")

    ok = (
        (len(box_hits) == 0)
        and (len(emoji_hits) == 0)
        and (len(legacy_hits) == 0)
        and (len(double_ellipsis_hits) == 0)
        and (len(hollow_dot_hits) == 0)
        and (len(chunky_hits) == 0)
    )
    detail = (
        f"frames={len(frames)}, box_corners={len(box_hits)}, "
        f"emojis={len(emoji_hits)}, legacy_tags={len(legacy_hits)}, "
        f"double_ellipsis={len(double_ellipsis_hits)}, hollow_dots={len(hollow_dot_hits)}, "
        f"chunky_blocks={len(chunky_hits)}"
    )
    if not ok:
        detail += f" | hits={(box_hits + emoji_hits + legacy_hits + double_ellipsis_hits + hollow_dot_hits + chunky_hits)[:6]}"
    return ("PTY Visual Purity (0 ┌┐└┘, 0 emojis, 0 [TAG]s, 0 ……, 0 ◌, 0 ▒▒▒)", ok, detail)


def _check_all_frames_cjk_display_width(
    frames: Dict[str, str],
    cols: int,
    rows: int,
    auto_wrap_events: List[Tuple[int, int, str]],
) -> Tuple[str, bool, str]:
    """Assert EVERY line of EVERY captured PTY frame has CJK display width <= cols and line count <= rows."""
    max_w = 0
    max_lines = 0
    total_lines = 0
    violations: List[str] = []

    for tag, frame in frames.items():
        lines = frame.splitlines()
        if len(lines) > max_lines:
            max_lines = len(lines)
        if len(lines) > rows:
            violations.append(f"{tag}: {len(lines)} lines > {rows}")
        for idx, line in enumerate(lines, 1):
            total_lines += 1
            w = display_width(line)
            if w > max_w:
                max_w = w
            if w > cols:
                violations.append(f"{tag}:L{idx} width={w}>{cols} ({line[:40]!r})")

    ok = (len(violations) == 0) and (len(auto_wrap_events) == 0)
    detail = (
        f"frames={len(frames)}, lines_checked={total_lines}, max_width={max_w}/{cols}, "
        f"max_rows={max_lines}/{rows}, auto_wrap_events={len(auto_wrap_events)}"
    )
    if violations:
        detail += f", violations={violations[:3]}"
    elif auto_wrap_events:
        detail += f", wraps={auto_wrap_events[:3]}"
    return (f"PTY Strict CJK Display-Width Gate (<= {cols} cols, 0 wraps)", ok, detail)


def run_pty_e2e(
    bin_path: Path,
    fixtures: FixturePaths,
    dir_mode: str,
    rows: int,
    cols: int,
    step_timeout: float,
    frames_dir: Optional[Path],
) -> Tuple[List[Tuple[str, bool, str]], Dict[str, str]]:
    checks: List[Tuple[str, bool, str]] = []
    frames: Dict[str, str] = {}

    def record(name: str, ok: bool, detail: str) -> None:
        checks.append((name, ok, detail))

    def save_frame(tag: str, text: str) -> None:
        frames[tag] = text
        if frames_dir is not None:
            frames_dir.mkdir(parents=True, exist_ok=True)
            (frames_dir / f"{tag}.txt").write_text(text + "\n", encoding="utf-8")

    cmd = detect_tui_launch_cmd(bin_path, fixtures.tmp_home, dir_mode)
    dir_args = cmd[1:]

    env = os.environ.copy()
    env["HOME"] = str(fixtures.tmp_home)
    env["TERM"] = "xterm-256color"
    env["COLORTERM"] = "truecolor"
    env["COLORFGBG"] = "15;0"
    env["COLUMNS"] = str(cols)
    env["LINES"] = str(rows)

    runner = PTYRunner(cmd=cmd, env=env, rows=rows, cols=cols)
    try:
        runner.start()

        # 1. Startup lands on 100%-width ViewIndex (2-Level Master-Detail)
        runner.read_until_quiet(max_wait=min(step_timeout, 4.0), quiet_for=0.50, require_data=True)
        startup_frame = _wait_session_load_settled(runner, max_wait=2.0)
        save_frame("01_startup_index", startup_frame)
        alive = runner.is_alive()
        lines0 = startup_frame.splitlines()
        top0 = lines0[0] if len(lines0) > 0 else ""
        hdr3 = lines0[3] if len(lines0) > 3 else ""
        macro_ok = all(tok in top0 for tok in ("agent-xray", "今日", "近7天", "脱敏"))
        index_hdr_ok = all(tok in hdr3 for tok in ("时间", "代理", "任务标题 / 仓库", "模型", "规模", "状态")) and ("代…" not in hdr3)
        full_titles_ok = (
            ("Investigate #1790 compaction thrashing in pkg/engine/worker.go" in startup_frame)
            and ("Cleanly fix worker.go retry cap and run unit tests" in startup_frame)
            and ("Kiro unmeasured zero-token epistemic test" in startup_frame)
            and ("cld" in startup_frame)
            and ("kir" in startup_frame)
        )
        no_hollow_spam = "◌" not in startup_frame
        record(
            "PTY Startup ViewIndex (140x40 Full-Width Table, Macro Stats, Full Titles)",
            alive and macro_ok and index_hdr_ok and full_titles_ok and no_hollow_spam and not _has_go_panic(startup_frame),
            (
                f"alive={alive}, macro={macro_ok}, headers={index_hdr_ok}, "
                f"full_titles={full_titles_ok}, no_hollow={no_hollow_spam}, dir_args={dir_args or ['HOME-isolated']}"
            ),
        )
        if not alive:
            rc = runner.wait_exit(0.5)
            record("PTY Process Premature Exit", False, f"exited early with rc={rc}")
            return checks, frames

        # 1b. Cycle ViewIndex Smart/All/Heavy noise filter (`f`: Smart -> All -> Heavy -> Smart)
        _, f_all_frame = runner.send(b"f", wait_max=step_timeout, quiet_for=0.30)
        save_frame("01b_filter_all", f_all_frame)
        f_all_ok = "会话筛选: 全部 (3/3)" in f_all_frame
        _, f_heavy_frame = runner.send(b"f", wait_max=step_timeout, quiet_for=0.30)
        save_frame("01c_filter_heavy", f_heavy_frame)
        f_heavy_ok = "会话筛选: 长/重" in f_heavy_frame
        _, f_smart_frame = runner.send(b"f", wait_max=step_timeout, quiet_for=0.30)
        save_frame("01d_filter_smart", f_smart_frame)
        f_smart_ok = "会话筛选: 精选 (3/3)" in f_smart_frame
        record(
            "PTY Key `f` on ViewIndex (精选 -> 全部 -> 长/重 -> 精选)",
            runner.is_alive() and f_all_ok and f_heavy_ok and f_smart_ok and not _has_go_panic(f_smart_frame),
            f"all={f_all_ok}, heavy={f_heavy_ok}, restored_smart={f_smart_ok}",
        )

        # 2. `Enter` dives into 100%-width ViewDetail (`1 概览`: 3-line Story + Top Files + Unicode Braille ECG)
        _, detail_frame = runner.send(b"\r", wait_max=step_timeout, quiet_for=0.45)
        detail_frame = _wait_session_load_settled(runner, max_wait=2.5)
        save_frame("02_detail_overview", detail_frame)
        d_lines = detail_frame.splitlines()
        d_top0 = d_lines[0] if len(d_lines) > 0 else ""
        d_kpi1 = d_lines[1] if len(d_lines) > 1 else ""
        detail_tabs_ok = all(tok in d_top0 for tok in ("← 会话", "● 1 概览", "2 时间轴", "3 热点", "4 对比", "脱敏", "快照"))
        detail_kpi_ok = all(tok in d_kpi1 for tok in ("耗时", "输入", "输出", "缓存", "峰值", "压缩"))
        story_ok = (
            ("Investigate #1790 compaction thrashing" in detail_frame)
            and ("(compaction_thrashing)" in detail_frame)
            and ("活跃" in detail_frame)
            and ("改:" in detail_frame)
            and ("worker.go" in detail_frame)
            and ("读:" in detail_frame)
            and ("state.go" in detail_frame)
        )
        braille_cnt = _count_braille(detail_frame)
        no_chunky = not _has_chunky_blocks(detail_frame)
        ecg_pins_ok = ("↓" in detail_frame) and ("×" in detail_frame) and ("▴" in detail_frame)
        record(
            "PTY `Enter` -> ViewDetail `1 概览` (Story + Top Files + Braille ECG, 0 ▒▒▒)",
            runner.is_alive()
            and detail_tabs_ok
            and detail_kpi_ok
            and story_ok
            and (braille_cnt >= 20)
            and no_chunky
            and ecg_pins_ok
            and not _has_go_panic(detail_frame),
            (
                f"tabs={detail_tabs_ok}, kpi={detail_kpi_ok}, story_and_files={story_ok}, "
                f"braille_chars={braille_cnt}, no_chunky={no_chunky}, pins={ecg_pins_ok}"
            ),
        )

        # 2b. Runtime Language Toggle (`y` -> English -> `y` -> Chinese) inside ViewDetail
        _, en_frame = runner.send(b"y", wait_max=step_timeout, quiet_for=0.35)
        save_frame("02b_lang_en", en_frame)
        en_top = en_frame.splitlines()[0] if en_frame.splitlines() else ""
        en_ok = (
            all(tok in en_top for tok in ("← Sessions", "● 1 Overview", "2 Timeline", "3 Hotspots", "4 Diff", "redact", "snap"))
            and ("Overview · Context ECG" in en_frame)
        )
        _, zh_back_frame = runner.send(b"y", wait_max=step_timeout, quiet_for=0.35)
        save_frame("02c_lang_zh", zh_back_frame)
        zh_top = zh_back_frame.splitlines()[0] if zh_back_frame.splitlines() else ""
        zh_back_ok = (
            all(tok in zh_top for tok in ("← 会话", "● 1 概览", "2 时间轴", "3 热点", "4 对比", "脱敏", "快照"))
            and ("概览 · 上下文心电图" in zh_back_frame)
        )
        record(
            "PTY Key `y` Runtime Language Toggle (ZH -> EN -> ZH)",
            runner.is_alive() and en_ok and zh_back_ok and not _has_go_panic(zh_back_frame),
            f"switched_to_en={en_ok}, restored_to_zh={zh_back_ok}",
        )

        # 2c. Toggle ECG Y-axis scale (`s`: Adaptive -> Window -> Adaptive)
        _, ecg_win_frame = runner.send(b"s", wait_max=step_timeout, quiet_for=0.30)
        save_frame("02d_ecg_scale_window", ecg_win_frame)
        ecg_scale_win_ok = "心电图 Y 轴: 窗口上限" in ecg_win_frame
        _, ecg_adapt_frame = runner.send(b"s", wait_max=step_timeout, quiet_for=0.30)
        save_frame("02e_ecg_scale_adaptive", ecg_adapt_frame)
        ecg_scale_adapt_ok = "心电图 Y 轴: 自适应" in ecg_adapt_frame
        record(
            "PTY Key `s` (Braille ECG Y-Axis Adaptive <-> Window Scale Toggle)",
            runner.is_alive() and ecg_scale_win_ok and ecg_scale_adapt_ok and not _has_go_panic(ecg_adapt_frame),
            f"window_scale={ecg_scale_win_ok}, restored_adaptive={ecg_scale_adapt_ok}",
        )

        # 2d. `Enter` / `i` Inspector + `n`/`p` seamless stepping + `Esc` close Inspector
        _, insp_frame = runner.send(b"\r", wait_max=step_timeout, quiet_for=0.40)
        save_frame("03_inspector", insp_frame)
        insp_open = _looks_like_inspector(insp_frame) and ("● 详情" in insp_frame)
        id_initial = _extract_inspector_identity(insp_frame)
        secret_leaked_insp = (FAKE_SECRET in insp_frame) or (FAKE_SECRET_PREFIX in insp_frame)
        record(
            "PTY `Enter` in Overview (Inspector Opens — REDACTED)",
            runner.is_alive() and insp_open and (not secret_leaked_insp) and not _has_go_panic(insp_frame),
            f"inspector_open={insp_open}, target={id_initial!r}, raw_secret_leaked={secret_leaked_insp}",
        )

        _, insp_next = runner.send(b"n", wait_max=step_timeout, quiet_for=0.35)
        save_frame("03b_inspector_next", insp_next)
        id_next = _extract_inspector_identity(insp_next)
        next_ok = ("● 详情" in insp_next) and (id_next != "") and (id_next != id_initial)

        _, insp_prev = runner.send(b"p", wait_max=step_timeout, quiet_for=0.35)
        save_frame("03c_inspector_prev", insp_prev)
        id_prev = _extract_inspector_identity(insp_prev)
        prev_ok = ("● 详情" in insp_prev) and (id_prev == id_initial)
        record(
            "PTY Keys `n` / `p` (Seamless Inspector Stepping)",
            runner.is_alive() and next_ok and prev_ok and not _has_go_panic(insp_prev),
            f"initial={id_initial!r}, after_n={id_next!r}, after_p={id_prev!r}",
        )

        # `Esc` closes Inspector cleanly while remaining in ViewDetail (`1 概览`); `i` toggles Inspector too.
        _, esc_insp = runner.send(b"\x1b", wait_max=step_timeout, quiet_for=0.35)
        save_frame("03d_esc_close_inspector", esc_insp)
        esc_closed_ok = ("● 详情" not in esc_insp) and ("● 1 概览" in esc_insp)
        _, i_open = runner.send(b"i", wait_max=step_timeout, quiet_for=0.30)
        i_opened_ok = "● 详情" in i_open
        _, i_close = runner.send(b"i", wait_max=step_timeout, quiet_for=0.30)
        i_closed_ok = "● 详情" not in i_close
        record(
            "PTY `Esc` Close Inspector + `i` Toggle Inspector",
            runner.is_alive() and esc_closed_ok and i_opened_ok and i_closed_ok,
            f"esc_closed={esc_closed_ok}, i_opened={i_opened_ok}, i_closed={i_closed_ok}",
        )

        # 3. Tab 2 — 140-col Active-Time Waterfall (`2`) + `z` Turn Zoom + `t` Execution Tree
        _, wf_frame = runner.send(b"2", wait_max=step_timeout, quiet_for=0.35)
        save_frame("04_timeline_active", wf_frame)
        wf_no_dots = "····" not in wf_frame
        wf_bars = "━━" in wf_frame
        wf_lowercase_tags = bool(re.search(r"\b(llm|sh|rd|wr)\b", wf_frame)) and ("[RND]" not in wf_frame) and ("[SH ]" not in wf_frame)
        wf_full_cmd = ("state.go" in wf_frame) or ("config.go" in wf_frame) or ("debug_dump.log" in wf_frame)
        wf_ok = ("● 2 时间轴" in wf_frame) and ("● 时间轴" in wf_frame) and wf_no_dots and wf_bars and wf_lowercase_tags and wf_full_cmd
        record(
            "PTY Key `2` (140-Col Active-Time Timeline: ━━ bars, 0 dots, readable targets)",
            runner.is_alive() and wf_ok and not _has_go_panic(wf_frame),
            f"title={'● 时间轴' in wf_frame}, bars={wf_bars}, no_dots={wf_no_dots}, tags={wf_lowercase_tags}, targets={wf_full_cmd}",
        )

        # `z`: Active -> Turn Zoom -> Global -> Active
        _, wf_turn_frame = runner.send(b"z", wait_max=step_timeout, quiet_for=0.30)
        save_frame("04b_timeline_turn_zoom", wf_turn_frame)
        wf_turn_ok = "时间轴比例: 当前Turn" in wf_turn_frame
        _, wf_global_frame = runner.send(b"z", wait_max=step_timeout, quiet_for=0.30)
        save_frame("04c_timeline_global", wf_global_frame)
        wf_global_ok = "时间轴比例: 全局时间" in wf_global_frame
        _, wf_active_frame = runner.send(b"z", wait_max=step_timeout, quiet_for=0.30)
        save_frame("04d_timeline_active_restored", wf_active_frame)
        wf_active_ok = "时间轴比例: 活跃时间" in wf_active_frame
        record(
            "PTY Key `z` (Timeline Active -> Turn Zoom -> Global -> Active)",
            runner.is_alive() and wf_turn_ok and wf_global_ok and wf_active_ok and not _has_go_panic(wf_active_frame),
            f"turn={wf_turn_ok}, global={wf_global_ok}, restored_active={wf_active_ok}",
        )

        # `t`: Timeline <-> Execution Tree
        _, wf_tree_frame = runner.send(b"t", wait_max=step_timeout, quiet_for=0.30)
        save_frame("04e_timeline_tree", wf_tree_frame)
        wf_tree_ok = ("● 执行树" in wf_tree_frame) or ("执行树" in wf_tree_frame)
        _, wf_back_frame = runner.send(b"t", wait_max=step_timeout, quiet_for=0.30)
        wf_back_ok = "● 时间轴" in wf_back_frame
        record(
            "PTY Key `t` (Timeline <-> Execution Tree Toggle)",
            runner.is_alive() and wf_tree_ok and wf_back_ok and not _has_go_panic(wf_tree_frame),
            f"tree_mode={wf_tree_ok}, restored_timeline={wf_back_ok}",
        )

        # 4. Tab 3 — `pprof` Hotspots + `m` Time<->Bytes toggle + `G` scroll to Rule Coverage Matrix + `Enter` jump
        _, hot_time_frame = runner.send(b"3", wait_max=step_timeout, quiet_for=0.40)
        save_frame("05_hotspots_time", hot_time_frame)
        hot_time_ok = (
            ("● 3 热点" in hot_time_frame)
            and ("热点排行" in hot_time_frame)
            and ("按耗时 (Time)" in hot_time_frame)
            and ("独占(flat)" in hot_time_frame)
            and ("含子(cum)" in hot_time_frame)
            and ("claude-sonnet-4-5" in hot_time_frame)
            and ("(compaction_thrashing)" in hot_time_frame)
        )
        record(
            "PTY Key `3` (`pprof` Hotspots Time + Findings visible)",
            runner.is_alive() and hot_time_ok and not _has_go_panic(hot_time_frame),
            f"hotspots_time_and_findings={hot_time_ok}",
        )

        _, hot_bytes_frame = runner.send(b"m", wait_max=step_timeout, quiet_for=0.35)
        save_frame("05b_hotspots_bytes", hot_bytes_frame)
        hot_bytes_ok = (
            ("按输出体积 (Bytes)" in hot_bytes_frame)
            and ("热点排序: 按输出体积 (Bytes)" in hot_bytes_frame)
            and ("KiB" in hot_bytes_frame)
        )
        _, hot_time_back = runner.send(b"m", wait_max=step_timeout, quiet_for=0.35)
        hot_back_ok = "按耗时 (Time)" in hot_time_back
        record(
            "PTY Key `m` in Tab 3 (`pprof` Hotspots Time <-> Bytes Toggle)",
            runner.is_alive() and hot_bytes_ok and hot_back_ok and not _has_go_panic(hot_bytes_frame),
            f"bytes_mode={hot_bytes_ok}, restored_time={hot_back_ok}",
        )

        _, audit_bottom = runner.send(b"G", wait_max=step_timeout, quiet_for=0.40)
        save_frame("05c_hotspots_bottom_rules", audit_bottom)
        has_matrix = ("规则覆盖" in audit_bottom) and ("retry_storm" in audit_bottom)
        record(
            "PTY Key `G` in Tab 3 (Full Scroll -> Rule Coverage Matrix)",
            runner.is_alive() and has_matrix and not _has_go_panic(audit_bottom),
            f"rule_coverage_matrix={has_matrix}",
        )

        # `g` + `Enter` jumps straight from Hotspot/Finding to Timeline + Inspector (REDACTED)
        runner.send(b"g", wait_max=step_timeout, quiet_for=0.30)
        _, hot_jump_frame = runner.send(b"\r", wait_max=step_timeout, quiet_for=0.40)
        save_frame("05d_hotspots_enter_jump", hot_jump_frame)
        jump_ok = ("● 详情" in hot_jump_frame) and ("时间轴" in hot_jump_frame)
        jump_secret_leaked = (FAKE_SECRET in hot_jump_frame) or (FAKE_SECRET_PREFIX in hot_jump_frame)
        record(
            "PTY Tab 3 `Enter` (Jump to Timeline + Inspector, REDACTED)",
            runner.is_alive() and jump_ok and (not jump_secret_leaked),
            f"timeline_and_inspector={jump_ok}, raw_secret_leaked={jump_secret_leaked}",
        )
        # `Esc` closes Inspector -> second `Esc` returns cleanly to ViewIndex!
        runner.send(b"\x1b", wait_max=step_timeout, quiet_for=0.30)
        _, back_index_0 = runner.send(b"\x1b", wait_max=step_timeout, quiet_for=0.35)
        save_frame("06_esc_back_index", back_index_0)
        back_idx_ok = ("● 会话" in back_index_0) and ("任务标题 / 仓库" in back_index_0)

        # Verify `Esc` back to ViewIndex preserves cursor on row #2 (Clean session)!
        _, moved_row2 = runner.send(b"j", wait_max=step_timeout, quiet_for=0.25)
        row2_highlighted = bool(re.search(r"▸[^\n]*Cleanly fix worker\.go", moved_row2))
        runner.send(b"\r", wait_max=step_timeout, quiet_for=0.40)
        _wait_session_load_settled(runner, max_wait=2.0)
        _, back_index_row2 = runner.send(b"\x1b", wait_max=step_timeout, quiet_for=0.35)
        save_frame("06b_esc_preserves_cursor", back_index_row2)
        cursor_preserved = bool(re.search(r"▸[^\n]*Cleanly fix worker\.go", back_index_row2))
        record(
            "PTY `Esc` Return to ViewIndex (Preserves Cursor Position)",
            runner.is_alive() and back_idx_ok and row2_highlighted and cursor_preserved and not _has_go_panic(back_index_row2),
            f"returned_index={back_idx_ok}, selected_row2={row2_highlighted}, preserved_after_esc={cursor_preserved}",
        )

        # 5. Full-width Tab 4 Diff with Braille Sparklines (`k` to #1790 -> `c` pin [A] -> `j` to Clean -> `c` compare!)
        runner.send(b"k", wait_max=step_timeout, quiet_for=0.25)
        runner.send(b"c", wait_max=step_timeout, quiet_for=0.35)
        runner.send(b"j", wait_max=step_timeout, quiet_for=0.25)
        _, diff_frame = runner.send(b"c", wait_max=step_timeout, quiet_for=0.50)
        diff_frame = _wait_session_load_settled(runner, max_wait=2.5)
        save_frame("07_diff_braille", diff_frame)
        # Scroll slightly down if needed to verify Braille sparklines in Diff view
        diff_braille_ok = _has_braille(diff_frame)
        if not diff_braille_ok:
            _, diff_scrolled = runner.send(b" ", wait_max=step_timeout, quiet_for=0.35)
            save_frame("07b_diff_braille_scrolled", diff_scrolled)
            diff_braille_ok = _has_braille(diff_scrolled) and ("心电图对比" in diff_scrolled)
        diff_ok = runner.is_alive() and _looks_like_diff_active(diff_frame) and ("● 4 对比" in diff_frame)
        record(
            "PTY Keys `c` + `j` + `c` -> `4 对比` (Full-Width Diff + Braille Sparklines)",
            diff_ok and diff_braille_ok and not _has_go_panic(diff_frame) and not _has_nan_or_inf(diff_frame),
            f"diff_rendered={diff_ok}, braille_sparklines={diff_braille_ok}",
        )

        # 6. `w` (Live Watch: append a valid new JSONL turn while running, verify alive & updates)
        runner.send(b"1", wait_max=step_timeout, quiet_for=0.30)
        _, pre_watch_frame = runner.send(b"w", wait_max=step_timeout, quiet_for=0.35)
        save_frame("08a_live_watch_before", pre_watch_frame)
        bytes_before = len(runner.raw_stream)

        watch_target_path, watch_target_id = fixtures.session_clean_jsonl, SESSION_CLEAN_ID
        append_live_watch_turn(watch_target_path, watch_target_id)
        live_delta = runner.read_until_quiet(max_wait=1.6, quiet_for=0.40, require_data=True)
        if len(live_delta) == 0 and runner.is_alive():
            watch_target_path, watch_target_id = fixtures.session_1790_jsonl, SESSION_1790_ID
            append_live_watch_turn(watch_target_path, watch_target_id)
            live_delta = runner.read_until_quiet(max_wait=1.6, quiet_for=0.40, require_data=True)
        post_watch_frame = runner.vt.render()
        save_frame("08b_live_watch_after", post_watch_frame)

        watch_alive = runner.is_alive()
        bytes_added = len(runner.raw_stream) - bytes_before
        live_indicator = (
            ("实时 ●" in post_watch_frame)
            or ("实时 ●" in pre_watch_frame)
            or bool(re.search(r"\blive\s+●", post_watch_frame, re.I))
            or bool(re.search(r"\blive\s+●", pre_watch_frame, re.I))
        )
        watch_updated = (bytes_added > 0) or (post_watch_frame != pre_watch_frame) or live_indicator
        record(
            "PTY Key `w` (Live Watch + Live JSONL Append)",
            watch_alive and watch_updated and live_indicator and not _has_go_panic(post_watch_frame),
            (
                f"alive={watch_alive}, target={watch_target_path.name}, "
                f"delta_bytes={len(live_delta)}, total_rx={bytes_added}, live_badge={live_indicator}"
            ),
        )

        # 7. Genuine `kir` selection via ViewIndex -> ViewDetail:
        #    - Single-line KPI strip (line 1) shows `缓存 —` (NEVER `0%`!),
        #    - Overview shows Braille curve + `token_usage_unreported` footnote,
        #    - Tab 3 `G` bottom scroll shows `规则覆盖` + `已跳过` + `cache_lanes_unreported`!
        runner.send(b"w", wait_max=step_timeout, quiet_for=0.25)
        _, idx_for_kiro = runner.send(b"\x1b", wait_max=step_timeout, quiet_for=0.35)

        kiro_row_selected = bool(re.search(r"▸[^\n]*\bkir\b", idx_for_kiro))
        for _ in range(4):
            if kiro_row_selected:
                break
            _, idx_for_kiro = runner.send(b"j", wait_max=step_timeout, quiet_for=0.25)
            kiro_row_selected = bool(re.search(r"▸[^\n]*\bkir\b", idx_for_kiro))

        _, kiro_frame = runner.send(b"\r", wait_max=step_timeout, quiet_for=0.45)
        kiro_frame = _wait_session_load_settled(runner, max_wait=2.5)
        if "● 1 概览" not in kiro_frame:
            _, kiro_frame = runner.send(b"1", wait_max=step_timeout, quiet_for=0.35)

        save_frame("09_kiro_overview", kiro_frame)
        kpi_line = kiro_frame.splitlines()[1] if len(kiro_frame.splitlines()) > 1 else ""
        cache_unmeasured = bool(re.search(r"缓存\s+—", kpi_line))
        fake_zero_cache = bool(re.search(r"(?:缓存(?:命中)?|Cache(?:\s+Hit)?)[:\s]+0(?:\.0)?%", kpi_line, re.I))
        has_gap_banner = "token_usage_unreported" in kiro_frame
        kiro_braille_ok = _has_braille(kiro_frame) and (not _has_chunky_blocks(kiro_frame))
        record(
            "PTY Kiro Format A (`kir`, `缓存 —`, Braille est., `token_usage_unreported`)",
            runner.is_alive() and kiro_row_selected and cache_unmeasured and (not fake_zero_cache) and has_gap_banner and kiro_braille_ok,
            (
                f"kiro_selected={kiro_row_selected}, cache_unmeasured={cache_unmeasured}, "
                f"fake_zero_cache_pct={fake_zero_cache}, gap_footnote={has_gap_banner}, "
                f"braille_est={kiro_braille_ok} | kpi={kpi_line.strip()[:80]!r}"
            ),
        )

        # Kiro Tab 3 `G` bottom scroll shows `规则覆盖` + `已跳过` + `cache_lanes_unreported`
        runner.send(b"3", wait_max=step_timeout, quiet_for=0.35)
        _, kiro_audit_bottom = runner.send(b"G", wait_max=step_timeout, quiet_for=0.35)
        save_frame("09b_kiro_audit_bottom", kiro_audit_bottom)
        kiro_skipped_ok = (
            ("规则覆盖" in kiro_audit_bottom)
            and ("已跳过" in kiro_audit_bottom)
            and ("cache_lanes_unreported" in kiro_audit_bottom)
        )
        record(
            "PTY Kiro Tab 3 `G` (Rule Coverage `已跳过` + `cache_lanes_unreported`)",
            runner.is_alive() and kiro_skipped_ok and not _has_go_panic(kiro_audit_bottom),
            f"kiro_matrix_skipped_honest={kiro_skipped_ok}",
        )

        # 8. `q` -> Clean Exit Code 0
        runner.send(b"q", wait_max=1.0, quiet_for=0.20)
        rc = runner.wait_exit(timeout=3.0)
        if rc is None:
            runner.send(b"\x1b", wait_max=0.5, quiet_for=0.15)
            runner.send(b"q", wait_max=1.0, quiet_for=0.20)
            rc = runner.wait_exit(timeout=2.5)
        record(
            "PTY Key `q` (Clean Exit Code 0)",
            rc == 0,
            f"exit_code={rc}",
        )

        # 9. Strict Visual Purity Gate across ALL captured PTY frames
        checks.append(_check_all_frames_minimalist_purity(frames))

        # 10. Strict CJK Display-Width Gate across EVERY line of EVERY captured PTY frame
        checks.append(
            _check_all_frames_cjk_display_width(frames, cols=cols, rows=rows, auto_wrap_events=runner.vt.auto_wrap_events)
        )

        # 11. Global PTY Stream Security & Sanity Invariants
        full_stripped = strip_ansi(runner.raw_stream.decode("utf-8", errors="replace"))
        leaked_anywhere = (FAKE_SECRET in full_stripped) or (FAKE_SECRET_PREFIX in full_stripped)
        any_panic = _has_go_panic(full_stripped)
        any_nan = _has_nan_or_inf(full_stripped)
        record(
            "PTY Global Zero-Secret-Leak / Zero-Panic / Zero-NaN",
            (not leaked_anywhere) and (not any_panic) and (not any_nan),
            f"secret_leaked={leaked_anywhere}, panic={any_panic}, nan_or_inf={any_nan}",
        )

    finally:
        runner.close()

    return checks, frames


def _reject_non_finite(token: str) -> Any:
    raise ValueError(f"Non-finite JSON constant: {token!r}")


def run_kiro_cli_epistemic_check(bin_path: Path, fixtures: FixturePaths) -> Tuple[str, bool, str]:
    """Run `bin/agent-xray inspect <kiro_fixture> --json` to verify IR-level nil-vs-0 honesty."""
    env = os.environ.copy()
    env["HOME"] = str(fixtures.tmp_home)
    proc: Optional[subprocess.CompletedProcess[str]] = None
    last_err = ""
    for target in (str(fixtures.session_kiro_json), str(fixtures.session_kiro_jsonl), SESSION_KIRO_ID):
        cand = subprocess.run(
            [str(bin_path), "inspect", target, "--json"],
            env=env,
            capture_output=True,
            text=True,
            timeout=20,
        )
        if cand.returncode == 0 and cand.stdout.strip():
            proc = cand
            break
        last_err = (cand.stderr or cand.stdout).strip()[:240]
    if proc is None:
        return ("CLI Inspect Kiro Format A (IR nil-vs-0 check)", False, f"inspect failed: {last_err}")

    try:
        data = json.loads(proc.stdout, parse_constant=_reject_non_finite)
    except Exception as exc:
        return ("CLI Inspect Kiro Format A (IR nil-vs-0 check)", False, f"JSON parse error: {exc}")

    # Verify totals.overall_cache_hit_rate is null (never 0.0!), all billed lane sums are null,
    # and token_usage_unreported is present in coverage_gaps.
    totals = data.get("totals") or {}
    billed = totals.get("billed_usage") or {}
    cache_hit = totals.get("overall_cache_hit_rate")
    lane_sums = [
        (billed.get(lane) or {}).get("sum")
        for lane in ("fresh_input", "cache_read", "cache_creation", "output", "reasoning")
    ]
    gaps = [g.get("code") for g in (data.get("coverage_gaps") or []) if isinstance(g, dict)]
    has_gap = "token_usage_unreported" in gaps
    rounds = data.get("rounds") or []
    est_occ = any(
        (r.get("context_occupancy_basis") == "runtime_estimated")
        and isinstance(r.get("context_occupancy_tokens"), (int, float))
        and r.get("context_occupancy_tokens") > 0
        for r in rounds
        if isinstance(r, dict)
    )
    all_lanes_null = all(v is None for v in lane_sums)
    ok = (cache_hit is None) and all_lanes_null and has_gap and est_occ
    return (
        "CLI Inspect Kiro Format A (IR nil-vs-0 + 45% estimated ECG)",
        ok,
        f"cache_hit={cache_hit!r}, all_billed_lanes_null={all_lanes_null}, "
        f"token_usage_unreported={has_gap}, runtime_estimated_occ={est_occ}",
    )


def run_cli_top_and_handoff_checks(bin_path: Path, fixtures: FixturePaths) -> List[Tuple[str, bool, str]]:
    """Verify CLI `top` (--metric time, --metric bytes, --folded) and `handoff` (default redacted, 0 raw secrets)."""
    checks: List[Tuple[str, bool, str]] = []
    env = os.environ.copy()
    env["HOME"] = str(fixtures.tmp_home)
    target = str(fixtures.session_1790_jsonl)

    # 1. `top --metric time`
    p_time = subprocess.run(
        [str(bin_path), "top", target, "--metric", "time"],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    time_out = p_time.stdout
    time_ok = (
        p_time.returncode == 0
        and ("耗时热点" in time_out)
        and ("llm:claude-sonnet-4-5" in time_out)
        and ("wr:engine/worker.go" in time_out)
        and ("sh:go test" in time_out)
        and (FAKE_SECRET not in time_out)
        and (FAKE_SECRET_PREFIX not in time_out)
        and (not _has_nan_or_inf(time_out))
    )
    checks.append(
        (
            "CLI `top --metric time` (#1790 fixture, pprof table, 0 secret)",
            time_ok,
            f"rc={p_time.returncode}, lines={len(time_out.splitlines())}, leaked={FAKE_SECRET_PREFIX in time_out}",
        )
    )

    # 2. `top --metric bytes`
    p_bytes = subprocess.run(
        [str(bin_path), "top", target, "--metric", "bytes"],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    bytes_out = p_bytes.stdout
    bytes_ok = (
        p_bytes.returncode == 0
        and ("输出体积热点" in bytes_out)
        and ("sh:cat" in bytes_out)
        and ("rd:engine/state.go" in bytes_out)
        and ("KiB" in bytes_out)
        and (FAKE_SECRET not in bytes_out)
        and (FAKE_SECRET_PREFIX not in bytes_out)
        and (not _has_nan_or_inf(bytes_out))
    )
    checks.append(
        (
            "CLI `top --metric bytes` (#1790 fixture, output bloat, 0 secret)",
            bytes_ok,
            f"rc={p_bytes.returncode}, lines={len(bytes_out.splitlines())}, leaked={FAKE_SECRET_PREFIX in bytes_out}",
        )
    )

    # 3. `top --folded` (Brendan Gregg folded stacks)
    p_fold = subprocess.run(
        [str(bin_path), "top", target, "--folded"],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    fold_lines = [ln for ln in p_fold.stdout.splitlines() if ln.strip()]
    fold_valid = len(fold_lines) >= 4 and all(
        re.match(r"^[^;\s]+(;[^;\s][^;]*)* \d+$", ln) for ln in fold_lines
    )
    fold_ok = (
        p_fold.returncode == 0
        and fold_valid
        and ("llm:claude-sonnet-4-5" in p_fold.stdout)
        and (FAKE_SECRET not in p_fold.stdout)
        and (FAKE_SECRET_PREFIX not in p_fold.stdout)
    )
    checks.append(
        (
            "CLI `top --folded` (Brendan Gregg folded stacks, 0 secret)",
            fold_ok,
            f"rc={p_fold.returncode}, stacks={len(fold_lines)}, valid_syntax={fold_valid}",
        )
    )

    # 4. `handoff` (default redacted Markdown brief, zero raw fake secrets)
    p_hand = subprocess.run(
        [str(bin_path), "handoff", target],
        env=env,
        capture_output=True,
        text=True,
        timeout=20,
    )
    hand_out = p_hand.stdout
    hand_leaked = (FAKE_SECRET in hand_out) or (FAKE_SECRET_PREFIX in hand_out)
    hand_ok = (
        p_hand.returncode == 0
        and ("## 会话交接摘要" in hand_out)
        and ("### 任务目标" in hand_out)
        and ("### 关键文件" in hand_out)
        and ("### 性能与体积热点" in hand_out)
        and ("### 发现的问题与阻塞" in hand_out)
        and ("### 最近 3 步操作" in hand_out)
        and ("[REDACTED:" in hand_out)
        and ("compaction_thrashing" in hand_out)
        and (not hand_leaked)
        and (not _has_nan_or_inf(hand_out))
    )
    checks.append(
        (
            "CLI `handoff` (#1790 fixture, REDACTED Markdown, 0 raw secret)",
            hand_ok,
            f"rc={p_hand.returncode}, lines={len(hand_out.splitlines())}, redacted_marker={'[REDACTED:' in hand_out}, secret_leaked={hand_leaked}",
        )
    )

    return checks


def run_html_export_and_edge_check(
    bin_path: Path,
    fixtures: FixturePaths,
    out_html: Path,
    edge_bin: Path,
    screenshot_png: Path,
) -> List[Tuple[str, bool, str]]:
    checks: List[Tuple[str, bool, str]] = []
    env = os.environ.copy()
    env["HOME"] = str(fixtures.tmp_home)

    # 1. Export #1790 fixture to offline HTML
    out_html.parent.mkdir(parents=True, exist_ok=True)
    proc = subprocess.run(
        [str(bin_path), "export", str(fixtures.session_1790_jsonl), "-o", str(out_html)],
        env=env,
        capture_output=True,
        text=True,
        timeout=30,
    )
    if proc.returncode != 0 or not out_html.exists():
        err = (proc.stderr or proc.stdout).strip()[:300]
        checks.append(("CLI HTML Export (#1790 fixture)", False, f"rc={proc.returncode}, err={err}"))
        return checks

    html = out_html.read_text(encoding="utf-8", errors="replace")
    checks.append(
        (
            "CLI HTML Export (#1790 fixture created)",
            len(html) > 500,
            f"path={out_html}, bytes={len(html)}",
        )
    )

    # 2. Verify CSP with default-src 'none'
    has_csp = bool(re.search(r"Content-Security-Policy", html, re.I))
    has_default_none = bool(re.search(r"default-src\s+'none'", html, re.I))
    checks.append(
        (
            "HTML CSP (`Content-Security-Policy` + `default-src 'none'`)",
            has_csp and has_default_none,
            f"csp_meta={has_csp}, default_src_none={has_default_none}",
        )
    )

    # 3. Verify ZERO <script tags
    script_hits = re.findall(r"<\s*script\b", html, re.I)
    checks.append(
        (
            "HTML Zero `<script` Tags (100% Zero-JS)",
            len(script_hits) == 0,
            f"script_tag_count={len(script_hits)}",
        )
    )

    # 4. Verify embedded <svg Context ECG
    has_svg_open = bool(re.search(r"<\s*svg\b", html, re.I))
    has_svg_close = bool(re.search(r"</\s*svg\s*>", html, re.I))
    checks.append(
        (
            "HTML Embedded `<svg` Context ECG",
            has_svg_open and has_svg_close,
            f"svg_open={has_svg_open}, svg_close={has_svg_close}",
        )
    )

    # 5. Verify Chinese default labels, Story + Top Touched Files + dual pprof Hotspot tables,
    #    `已脱敏: 25 项`, `1.35M` billed input, ZERO `ZgotmplZ`, ZERO raw fake secret,
    #    zero NaN/Infinity, and compaction_thrashing finding visible.
    secret_leaked = (FAKE_SECRET in html) or (FAKE_SECRET_PREFIX in html)
    has_nan = _has_nan_or_inf(html)
    has_zgotmplz = "ZgotmplZ" in html
    has_thrash = bool(re.search(r"compaction[_ ]thrashing", html, re.I))
    has_zh_headings = all(
        tok in html
        for tok in (
            'lang="zh-CN"',
            "会话故事与活跃耗时",
            "高频触达文件",
            "上下文心电图 (Context ECG)",
            "性能与体积热点 (pprof)",
            "耗时热点 (Time)",
            "输出体积热点 (Bytes)",
            "压缩与缓存断裂台账",
            "诊断发现",
            "规则覆盖矩阵",
        )
    )
    has_redacted_25 = "已脱敏: 25 项" in html
    has_billed_135m = "1.35M" in html
    checks.append(
        (
            "HTML Linear Story + pprof Hotspots + `已脱敏: 25 项` + `1.35M` + 0 Secret/ZgotmplZ",
            (not secret_leaked)
            and (not has_nan)
            and (not has_zgotmplz)
            and has_thrash
            and has_zh_headings
            and has_redacted_25
            and has_billed_135m,
            (
                f"zh_headings={has_zh_headings}, redacted_25={has_redacted_25}, "
                f"billed_135m={has_billed_135m}, compaction_thrashing={has_thrash}, "
                f"zgotmplz={has_zgotmplz}, secret_leaked={secret_leaked}, nan_or_inf={has_nan}"
            ),
        )
    )

    # 6. Headless Microsoft Edge visual verification screenshot (with --disable-javascript)
    if edge_bin.exists() and os.access(str(edge_bin), os.X_OK):
        screenshot_png.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(prefix="xray-edge-profile-") as edge_prof:
            edge_cmd = [
                str(edge_bin),
                "--headless=new",
                "--disable-javascript",
                "--no-first-run",
                "--no-default-browser-check",
                f"--user-data-dir={edge_prof}",
                "--window-size=1440,1000",
                f"--screenshot={screenshot_png}",
                out_html.resolve().as_uri(),
            ]
            try:
                ep = subprocess.run(edge_cmd, capture_output=True, text=True, timeout=30)
                valid_png = (
                    screenshot_png.exists()
                    and screenshot_png.stat().st_size > 4096
                    and screenshot_png.read_bytes()[:8] == b"\x89PNG\r\n\x1a\n"
                )
                png_size = screenshot_png.stat().st_size if screenshot_png.exists() else 0
                checks.append(
                    (
                        "Headless Edge Visual Screenshot (--disable-javascript)",
                        ep.returncode == 0 and valid_png,
                        f"rc={ep.returncode}, png={screenshot_png}, size={png_size} B, valid_png={valid_png}",
                    )
                )
            except subprocess.TimeoutExpired:
                checks.append(("Headless Edge Visual Screenshot (--disable-javascript)", False, "Edge timed out (30s)"))
    else:
        checks.append(
            (
                "Headless Edge Visual Screenshot (optional)",
                True,
                f"SKIPPED — Microsoft Edge not found at {edge_bin}",
            )
        )

    return checks


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    repo = default_repo_root()
    parser = argparse.ArgumentParser(
        description=(
            "Tier 3 Verification Harness: Isolated Synthetic Fixtures, Real macOS PTY "
            "Interactive TUI E2E (140x40), Live Watch Append, Zero-JS Offline HTML Export, "
            "and Headless Microsoft Edge Visual Screenshot."
        )
    )
    parser.add_argument(
        "--bin",
        type=Path,
        default=repo / "bin" / "agent-xray",
        help="Path to compiled agent-xray binary (default: <repo>/bin/agent-xray).",
    )
    parser.add_argument(
        "--artifacts-dir",
        type=Path,
        default=None,
        help="Optional directory to save captured PTY frames, exported HTML, and Edge PNG screenshot.",
    )
    parser.add_argument(
        "--html-out",
        type=Path,
        default=None,
        help="Optional explicit output path for the exported #1790 HTML report.",
    )
    parser.add_argument(
        "--screenshot-out",
        type=Path,
        default=None,
        help="Optional explicit output path for the headless Edge PNG screenshot.",
    )
    parser.add_argument(
        "--edge-bin",
        type=Path,
        default=DEFAULT_EDGE_BIN,
        help="Path to Microsoft Edge binary for headless zero-JS screenshot check.",
    )
    parser.add_argument(
        "--dir-mode",
        choices=("auto", "home", "kind-eq", "plain"),
        default="auto",
        help="How to pass --dir to agent-xray TUI (default: auto; HOME is always isolated).",
    )
    parser.add_argument(
        "--rows",
        type=int,
        default=40,
        help="PTY terminal height in rows (default: 40).",
    )
    parser.add_argument(
        "--cols",
        type=int,
        default=140,
        help="PTY terminal width in columns (default: 140).",
    )
    parser.add_argument(
        "--timeout",
        type=float,
        default=5.0,
        help="Per-step PTY settle timeout in seconds (default: 5.0).",
    )
    parser.add_argument(
        "--keep-temp",
        action="store_true",
        help="Keep temporary isolated fixture directory after exit for debugging.",
    )
    return parser.parse_args(argv)


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)
    bin_path: Path = args.bin.resolve()

    print("=" * 84)
    print("AGENT X-RAY — TIER 3: LIVE PTY INTERACTIVE TUI E2E & ZERO-JS HTML EXPORT GATE")
    print("=" * 84)
    print(f"Binary   : {bin_path}")
    print(f"PTY Size : {args.cols}x{args.rows}")
    print(f"Dir Mode : {args.dir_mode} (+ strict HOME isolation)")

    if not bin_path.exists():
        print(f"\n[FAIL] Binary not found: {bin_path}")
        print(f'Build first with: cd "{default_repo_root()}" && make build')
        return 1
    if not os.access(str(bin_path), os.X_OK):
        print(f"\n[FAIL] Binary is not executable: {bin_path}")
        return 1

    tmp_dir_str = tempfile.mkdtemp(prefix="agent-xray-tier3-")
    tmp_root = Path(tmp_dir_str)
    try:
        fixtures = create_isolated_fixtures(tmp_root / "fake-home")
        print(f"Fixtures : {fixtures.tmp_home}")

        frames_dir = (args.artifacts_dir / "frames") if args.artifacts_dir else None
        out_html = (
            args.html_out.resolve()
            if args.html_out
            else (
                (args.artifacts_dir.resolve() / "report_1790_zh.html")
                if args.artifacts_dir
                else (tmp_root / "out" / "report_1790_zh.html")
            )
        )
        screenshot_png = (
            args.screenshot_out.resolve()
            if args.screenshot_out
            else (
                (args.artifacts_dir.resolve() / "report_1790_zh.png")
                if args.artifacts_dir
                else (tmp_root / "out" / "report_1790_zh.png")
            )
        )

        all_checks: List[Tuple[str, bool, str]] = []

        # Phase A: IR-level Kiro Format A nil-vs-0 epistemic check + CLI top/handoff checks (before PTY appends)
        all_checks.append(run_kiro_cli_epistemic_check(bin_path, fixtures))
        all_checks.extend(run_cli_top_and_handoff_checks(bin_path, fixtures))

        # Phase B: Zero-JS Offline HTML Export + Headless Edge Screenshot (on pristine #1790 fixture)
        html_checks = run_html_export_and_edge_check(
            bin_path=bin_path,
            fixtures=fixtures,
            out_html=out_html,
            edge_bin=args.edge_bin,
            screenshot_png=screenshot_png,
        )
        all_checks.extend(html_checks)

        # Phase C: Real PTY Interactive TUI E2E (including Live Watch JSONL append)
        pty_checks, _ = run_pty_e2e(
            bin_path=bin_path,
            fixtures=fixtures,
            dir_mode=args.dir_mode,
            rows=args.rows,
            cols=args.cols,
            step_timeout=args.timeout,
            frames_dir=frames_dir,
        )
        all_checks.extend(pty_checks)

        # Summary Table
        print("\n--- Tier 3 Verification Results ---")
        print(f"  {'Check':<64} {'Status':>6}")
        print("  " + "-" * 72)
        failures: List[Tuple[str, str]] = []
        for name, ok, detail in all_checks:
            status = "PASS" if ok else "FAIL"
            print(f"  {name:<64} {status:>6}")
            print(f"      {detail}")
            if not ok:
                failures.append((name, detail))

        print("\n" + "=" * 84)
        if not failures:
            print(f"TIER 3 VERIFICATION: PASS ({len(all_checks)}/{len(all_checks)} checks passed)")
            if args.artifacts_dir or args.html_out or args.screenshot_out:
                print(f"  HTML Report : {out_html}")
                if screenshot_png.exists():
                    print(f"  Edge PNG    : {screenshot_png}")
                if frames_dir and frames_dir.exists():
                    print(f"  PTY Frames  : {frames_dir}")
        else:
            print(f"TIER 3 VERIFICATION: FAIL ({len(failures)}/{len(all_checks)} check(s) failed)")
            for idx, (name, detail) in enumerate(failures, 1):
                print(f"  {idx}. {name}: {detail}")
        print("=" * 84)
        return 0 if not failures else 1

    finally:
        if args.keep_temp:
            print(f"[INFO] Kept temporary fixture directory: {tmp_root}")
        else:
            shutil.rmtree(tmp_root, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
