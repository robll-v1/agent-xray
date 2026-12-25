#!/usr/bin/env python3
"""Tier 2 Verification Harness — Read-Only Real-Corpus Zero-Mutation & Performance Gate.

Snapshots (file_count, total_size, max_mtime_ns) and per-file metadata across all
five real local coding-agent directories (~/.astra, ~/.codex, ~/.gemini/antigravity,
~/.claude, ~/.kiro), runs `bin/agent-xray smoke --json` under `/usr/bin/time -l`,
re-snapshots to assert ZERO mutations / ZERO new -wal/-shm files, verifies
`go list -deps ./cmd/agent-xray` has ZERO `net/http` dependencies, validates strict
RFC-8259 JSON (zero NaN/Infinity) with non-zero sessions discovered across all 5
agents, and prints a clean summary table.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import platform
import re
import subprocess
import sys
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Dict, List, Optional, Set, Tuple

DEFAULT_EXCLUDED_ANTIGRAVITY_CONVS: Tuple[str, ...] = (
    "29137dc8-024f-452e-b512-e6621376b355",
)

CANONICAL_AGENTS: Tuple[str, ...] = (
    "codex",
    "astra",
    "antigravity",
    "kiro",
    "claude_code",
)

AGENT_ALIASES: Dict[str, str] = {
    "codex": "codex",
    "codex_cli": "codex",
    "astra": "astra",
    "astra_cli": "astra",
    "antigravity": "antigravity",
    "agy": "antigravity",
    "kiro": "kiro",
    "kiro_cli": "kiro",
    "claude_code": "claude_code",
    "claude-code": "claude_code",
    "claudecode": "claude_code",
    "claude": "claude_code",
}

WAL_SHM_SUFFIXES: Tuple[str, ...] = (
    "-wal",
    "-shm",
    "-journal",
    ".wal",
    ".shm",
)


@dataclass
class DirSnapshot:
    label: str
    root: Path
    exists: bool
    file_count: int = 0
    total_size: int = 0
    max_mtime_ns: int = 0
    files: Dict[str, Tuple[int, int]] = field(default_factory=dict)
    wal_shm_files: Set[str] = field(default_factory=set)
    excluded_count: int = 0
    stat_errors: int = 0


@dataclass
class DirDiff:
    label: str
    root: Path
    before: DirSnapshot
    after: DirSnapshot
    added: List[str] = field(default_factory=list)
    removed: List[str] = field(default_factory=list)
    modified: List[Tuple[str, int, int, int, int]] = field(default_factory=list)
    new_wal_shm: List[str] = field(default_factory=list)

    @property
    def passed(self) -> bool:
        return not (self.added or self.removed or self.modified or self.new_wal_shm)


@dataclass
class AgentSmokeStats:
    agent: str
    present: bool = False
    discovered: int = 0
    parsed: Optional[int] = None
    duration_ms: Optional[float] = None
    errors: int = 0
    panics: int = 0


def default_repo_root() -> Path:
    return Path(__file__).resolve().parent.parent


def _is_wal_shm(name: str) -> bool:
    lower = name.lower()
    return any(lower.endswith(suf) for suf in WAL_SHM_SUFFIXES)


def _matches_excluded_conv(rel_parts: Tuple[str, ...], excluded_convs: Set[str]) -> bool:
    if not excluded_convs:
        return False
    for part in rel_parts:
        if part in excluded_convs:
            return True
        for cid in excluded_convs:
            if part.startswith(cid + "."):
                return True
    return False


def snapshot_directory(
    label: str,
    root: Path,
    excluded_convs: Set[str],
    is_antigravity: bool = False,
) -> DirSnapshot:
    snap = DirSnapshot(label=label, root=root, exists=root.exists())
    if not snap.exists:
        return snap

    root_str = str(root)
    for dirpath, dirnames, filenames in os.walk(root_str, topdown=True, followlinks=False):
        rel_dir = os.path.relpath(dirpath, root_str)
        rel_dir_parts: Tuple[str, ...] = () if rel_dir == "." else tuple(Path(rel_dir).parts)

        if is_antigravity and excluded_convs:
            kept_dirs: List[str] = []
            for dname in dirnames:
                if _matches_excluded_conv(rel_dir_parts + (dname,), excluded_convs):
                    snap.excluded_count += 1
                else:
                    kept_dirs.append(dname)
            dirnames[:] = kept_dirs

        for fname in filenames:
            rel_parts = rel_dir_parts + (fname,)
            if is_antigravity and excluded_convs and _matches_excluded_conv(rel_parts, excluded_convs):
                snap.excluded_count += 1
                continue

            full_path = os.path.join(dirpath, fname)
            rel_path = "/".join(rel_parts)
            try:
                st = os.lstat(full_path)
            except (FileNotFoundError, PermissionError, OSError):
                snap.stat_errors += 1
                continue

            snap.files[rel_path] = (st.st_size, st.st_mtime_ns)
            snap.file_count += 1
            snap.total_size += st.st_size
            if st.st_mtime_ns > snap.max_mtime_ns:
                snap.max_mtime_ns = st.st_mtime_ns
            if _is_wal_shm(fname):
                snap.wal_shm_files.add(rel_path)

    return snap


def diff_snapshots(before: DirSnapshot, after: DirSnapshot) -> DirDiff:
    added = sorted(after.files.keys() - before.files.keys())
    removed = sorted(before.files.keys() - after.files.keys())
    modified: List[Tuple[str, int, int, int, int]] = []
    for rel in sorted(before.files.keys() & after.files.keys()):
        b_size, b_mtime = before.files[rel]
        a_size, a_mtime = after.files[rel]
        if b_size != a_size or b_mtime != a_mtime:
            modified.append((rel, b_size, a_size, b_mtime, a_mtime))
    new_wal_shm = sorted(after.wal_shm_files - before.wal_shm_files)
    return DirDiff(
        label=before.label,
        root=before.root,
        before=before,
        after=after,
        added=added,
        removed=removed,
        modified=modified,
        new_wal_shm=new_wal_shm,
    )


def check_go_deps_no_net_http(repo_root: Path, timeout: int) -> Tuple[bool, int, List[str], str]:
    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    try:
        proc = subprocess.run(
            ["go", "list", "-deps", "./cmd/agent-xray"],
            cwd=str(repo_root),
            env=env,
            capture_output=True,
            text=True,
            timeout=timeout,
        )
    except FileNotFoundError:
        return False, 0, [], "`go` binary not found in PATH"
    except subprocess.TimeoutExpired:
        return False, 0, [], f"`go list -deps` timed out after {timeout}s"

    if proc.returncode != 0:
        err = (proc.stderr or proc.stdout).strip()
        return False, 0, [], f"`go list -deps` exited {proc.returncode}: {err[:400]}"

    deps = [line.strip() for line in proc.stdout.splitlines() if line.strip()]
    if not deps:
        return False, 0, [], "`go list -deps` returned empty package list"

    offending = [d for d in deps if d == "net/http" or d.startswith("net/http/")]
    return len(offending) == 0, len(deps), offending, ""


def _parse_time_stderr(stderr_text: str, is_darwin: bool) -> Tuple[Optional[float], Optional[float], Optional[float]]:
    """Return (rss_mb, footprint_mb, real_sec) from /usr/bin/time stderr."""
    rss_mb: Optional[float] = None
    footprint_mb: Optional[float] = None
    real_sec: Optional[float] = None

    if is_darwin:
        m_rss = re.search(r"(\d+)\s+maximum resident set size", stderr_text)
        if m_rss:
            # On macOS (Darwin), getrusage ru_maxrss is reported in bytes.
            rss_mb = int(m_rss.group(1)) / (1024.0 * 1024.0)
        m_fp = re.search(r"(\d+)\s+peak memory footprint", stderr_text)
        if m_fp:
            footprint_mb = int(m_fp.group(1)) / (1024.0 * 1024.0)
        m_real = re.search(r"([0-9]+(?:\.[0-9]+)?)\s+real\b", stderr_text)
        if m_real:
            real_sec = float(m_real.group(1))
    else:
        m_rss = re.search(r"Maximum resident set size \(kbytes\):\s*(\d+)", stderr_text)
        if m_rss:
            rss_mb = int(m_rss.group(1)) / 1024.0

    return rss_mb, footprint_mb, real_sec


def run_smoke(
    bin_path: Path,
    home_dir: Path,
    limit: Optional[int],
    timeout: int,
) -> Dict[str, Any]:
    is_darwin = platform.system() == "Darwin"
    time_bin = Path("/usr/bin/time")
    cmd: List[str] = []
    if time_bin.exists():
        cmd.extend([str(time_bin), "-l" if is_darwin else "-v"])
    cmd.extend([str(bin_path), "smoke", "--json"])
    if limit is not None:
        cmd.extend(["--limit", str(limit)])

    env = os.environ.copy()
    env["HOME"] = str(home_dir)

    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        env=env,
        capture_output=True,
        text=True,
        timeout=timeout,
    )
    wall_s = time.monotonic() - t0
    rss_mb, footprint_mb, time_real_s = _parse_time_stderr(proc.stderr, is_darwin)
    return {
        "cmd": cmd,
        "returncode": proc.returncode,
        "stdout": proc.stdout,
        "stderr": proc.stderr,
        "wall_s": wall_s,
        "time_real_s": time_real_s,
        "rss_mb": rss_mb,
        "footprint_mb": footprint_mb,
    }


def _reject_non_finite(token: str) -> Any:
    raise ValueError(f"Non-finite JSON constant encountered: {token!r}")


def _walk_check_finite(obj: Any, path: str = "$") -> List[str]:
    bad: List[str] = []
    if isinstance(obj, float):
        if not math.isfinite(obj):
            bad.append(f"{path}={obj!r}")
    elif isinstance(obj, str):
        if obj.strip() in ("NaN", "Infinity", "-Infinity", "+Inf", "-Inf"):
            bad.append(f"{path}={obj!r}")
    elif isinstance(obj, dict):
        for k, v in obj.items():
            bad.extend(_walk_check_finite(v, f"{path}.{k}"))
    elif isinstance(obj, list):
        for idx, item in enumerate(obj):
            bad.extend(_walk_check_finite(item, f"{path}[{idx}]"))
    return bad


def _canonical_agent(raw: Any) -> Optional[str]:
    if not isinstance(raw, str):
        return None
    norm = raw.strip().lower().replace(" ", "_")
    return AGENT_ALIASES.get(norm)


def _first_int(d: Dict[str, Any], keys: Tuple[str, ...]) -> Optional[int]:
    for k in keys:
        if k in d and isinstance(d[k], (int, float)) and not isinstance(d[k], bool):
            return int(d[k])
    return None


def _first_float(d: Dict[str, Any], keys: Tuple[str, ...]) -> Optional[float]:
    for k in keys:
        if k in d and isinstance(d[k], (int, float)) and not isinstance(d[k], bool):
            return float(d[k])
    return None


def _extract_agent_entry(agent_name: str, entry: Dict[str, Any]) -> AgentSmokeStats:
    discovered = _first_int(
        entry,
        (
            "discovered",
            "discovered_count",
            "discovered_sessions",
            "sessions_discovered",
            "total_discovered",
            "sessions",
            "session_count",
            "count",
            "total_sessions",
            "found",
        ),
    )
    if discovered is None:
        discovered = 0

    parsed = _first_int(
        entry,
        (
            "parsed",
            "parsed_count",
            "parsed_sessions",
            "sessions_parsed",
            "sampled",
            "checked",
            "parse_count",
        ),
    )

    duration_ms = _first_float(
        entry,
        (
            "total_ms",
            "duration_ms",
            "elapsed_ms",
            "parse_duration_ms",
            "parse_ms",
            "discover_duration_ms",
            "discover_ms",
        ),
    )
    if duration_ms is None:
        d_ms = _first_float(entry, ("discover_ms", "discover_duration_ms"))
        p_ms = _first_float(entry, ("parse_ms", "parse_duration_ms"))
        if d_ms is not None or p_ms is not None:
            duration_ms = (d_ms or 0.0) + (p_ms or 0.0)

    errors_val = entry.get("errors")
    if isinstance(errors_val, list):
        errors = len(errors_val)
    else:
        errors = _first_int(entry, ("error_count", "errors", "failed", "failures", "parse_errors")) or 0

    panics = _first_int(entry, ("panics", "panic_count")) or 0

    return AgentSmokeStats(
        agent=agent_name,
        present=True,
        discovered=discovered,
        parsed=parsed,
        duration_ms=duration_ms,
        errors=errors,
        panics=panics,
    )


def extract_smoke_stats(payload: Any) -> Tuple[Dict[str, AgentSmokeStats], Optional[float], List[str]]:
    stats: Dict[str, AgentSmokeStats] = {a: AgentSmokeStats(agent=a) for a in CANONICAL_AGENTS}
    warnings: List[str] = []
    total_duration_ms: Optional[float] = None

    if not isinstance(payload, dict):
        warnings.append(f"Expected top-level JSON object from smoke --json, got {type(payload).__name__}")
        return stats, total_duration_ms, warnings

    total_duration_ms = _first_float(
        payload,
        ("duration_ms", "total_duration_ms", "elapsed_ms", "parse_duration_ms"),
    )

    container: Any = None
    for key in ("agents", "by_agent", "per_agent", "results", "adapters", "agent_stats"):
        if key in payload:
            container = payload[key]
            break

    if isinstance(container, list):
        for item in container:
            if not isinstance(item, dict):
                continue
            raw_name = (
                item.get("agent")
                or item.get("kind")
                or item.get("agent_kind")
                or item.get("name")
            )
            canon = _canonical_agent(raw_name)
            if canon:
                stats[canon] = _extract_agent_entry(canon, item)
    elif isinstance(container, dict):
        for raw_name, item in container.items():
            canon = _canonical_agent(raw_name)
            if canon and isinstance(item, dict):
                stats[canon] = _extract_agent_entry(canon, item)
            elif canon and isinstance(item, int):
                stats[canon] = AgentSmokeStats(agent=canon, present=True, discovered=item)
    else:
        # Fallback: check top-level keys matching agent names.
        for raw_name, item in payload.items():
            canon = _canonical_agent(raw_name)
            if canon and isinstance(item, dict):
                stats[canon] = _extract_agent_entry(canon, item)

    return stats, total_duration_ms, warnings


def _fmt_bytes_precise(num_bytes: int) -> str:
    val = float(num_bytes)
    for unit in ("B", "KiB", "MiB", "GiB", "TiB"):
        if val < 1024.0 or unit == "TiB":
            if unit == "B":
                return f"{int(val)} B"
            return f"{val:.2f} {unit}"
        val /= 1024.0
    return f"{num_bytes} B"


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    repo = default_repo_root()
    parser = argparse.ArgumentParser(
        description=(
            "Tier 2 Verification Harness: Read-Only Real-Corpus Zero-Mutation, "
            "Zero-Network (net/http), Strict JSON, and Performance/RSS Gate."
        )
    )
    parser.add_argument(
        "--bin",
        type=Path,
        default=repo / "bin" / "agent-xray",
        help="Path to compiled agent-xray binary (default: <repo>/bin/agent-xray)",
    )
    parser.add_argument(
        "--repo",
        type=Path,
        default=repo,
        help="Path to Agent X-Ray Go repository root (default: script parent dir)",
    )
    parser.add_argument(
        "--home",
        type=Path,
        default=Path.home(),
        help="Home directory containing the 5 agent folders (default: current user HOME)",
    )
    parser.add_argument(
        "--exclude-conv",
        action="append",
        default=[],
        metavar="UUID",
        help=(
            "Additional active Antigravity conversation UUID to exclude from mutation "
            "checks (repeatable; 29137dc8-024f-452e-b512-e6621376b355 is excluded by default)."
        ),
    )
    parser.add_argument(
        "--no-default-excludes",
        action="store_true",
        help="Do not exclude the default active Antigravity conversation UUID.",
    )
    parser.add_argument(
        "--limit",
        type=int,
        default=None,
        help="Optional --limit N forwarded to `agent-xray smoke --json`.",
    )
    parser.add_argument(
        "--timeout",
        type=int,
        default=120,
        help="Subprocess timeout in seconds (default: 120).",
    )
    parser.add_argument(
        "--max-rss-mb",
        type=float,
        default=0.0,
        help="Optional hard ceiling for peak RSS in MiB (0 = report without failing).",
    )
    parser.add_argument(
        "--skip-go-deps",
        action="store_true",
        help="Skip `go list -deps ./cmd/agent-xray` net/http check.",
    )
    parser.add_argument(
        "--report-json",
        type=Path,
        default=None,
        help="Optional output path to save structured Tier 2 verification report JSON.",
    )
    return parser.parse_args(argv)


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)
    bin_path: Path = args.bin.resolve()
    repo_root: Path = args.repo.resolve()
    home_dir: Path = args.home.resolve()

    excluded_convs: Set[str] = set()
    if not args.no_default_excludes:
        excluded_convs.update(DEFAULT_EXCLUDED_ANTIGRAVITY_CONVS)
    excluded_convs.update(c.strip() for c in args.exclude_conv if c.strip())

    failures: List[str] = []

    print("=" * 84)
    print("AGENT X-RAY — TIER 2: REAL-CORPUS ZERO-MUTATION, ZERO-NETWORK & PERFORMANCE GATE")
    print("=" * 84)
    print(f"Binary : {bin_path}")
    print(f"Repo   : {repo_root}")
    print(f"Home   : {home_dir}")
    print(f"Exclude: {sorted(excluded_convs) if excluded_convs else '(none)'}")

    if not bin_path.exists():
        print(f"\n[FAIL] Binary not found: {bin_path}")
        print(f'Build first with: cd "{repo_root}" && make build')
        return 1
    if not os.access(str(bin_path), os.X_OK):
        print(f"\n[FAIL] Binary is not executable: {bin_path}")
        return 1

    bin_size_mb = bin_path.stat().st_size / (1024.0 * 1024.0)
    print(f"BinSize: {bin_size_mb:.2f} MiB")

    # 1. Zero-network dependency proof (`go list -deps ./cmd/agent-xray`).
    go_deps_pass = True
    go_deps_total = 0
    go_deps_offending: List[str] = []
    go_deps_err = ""
    if not args.skip_go_deps:
        go_deps_pass, go_deps_total, go_deps_offending, go_deps_err = check_go_deps_no_net_http(
            repo_root, args.timeout
        )
        if not go_deps_pass:
            if go_deps_offending:
                failures.append(
                    f"Zero-network violation: net/http found in `go list -deps ./cmd/agent-xray`: {go_deps_offending}"
                )
            else:
                failures.append(f"`go list -deps ./cmd/agent-xray` failed: {go_deps_err}")

    # 2. Pre-run recursive snapshot of all 5 real agent directories.
    agent_dirs: List[Tuple[str, Path, bool]] = [
        ("~/.astra", home_dir / ".astra", False),
        ("~/.codex", home_dir / ".codex", False),
        ("~/.gemini/antigravity", home_dir / ".gemini" / "antigravity", True),
        ("~/.claude", home_dir / ".claude", False),
        ("~/.kiro", home_dir / ".kiro", False),
    ]

    snap_t0 = time.monotonic()
    before_snaps: Dict[str, DirSnapshot] = {}
    for label, path, is_agy in agent_dirs:
        before_snaps[label] = snapshot_directory(label, path, excluded_convs, is_antigravity=is_agy)
    snap_before_s = time.monotonic() - snap_t0

    # 3. Execute `bin/agent-xray smoke --json` under `/usr/bin/time -l`.
    try:
        smoke_res = run_smoke(bin_path, home_dir, args.limit, args.timeout)
    except subprocess.TimeoutExpired:
        failures.append(f"`agent-xray smoke --json` timed out after {args.timeout}s")
        smoke_res = {
            "returncode": -1,
            "stdout": "",
            "stderr": "timeout",
            "wall_s": float(args.timeout),
            "time_real_s": None,
            "rss_mb": None,
            "footprint_mb": None,
        }

    # 4. Post-run recursive snapshot of all 5 real agent directories.
    snap_t1 = time.monotonic()
    after_snaps: Dict[str, DirSnapshot] = {}
    diffs: List[DirDiff] = []
    for label, path, is_agy in agent_dirs:
        after_snap = snapshot_directory(label, path, excluded_convs, is_antigravity=is_agy)
        after_snaps[label] = after_snap
        diff = diff_snapshots(before_snaps[label], after_snap)
        diffs.append(diff)
        if not diff.passed:
            parts: List[str] = []
            if diff.added:
                parts.append(f"added={len(diff.added)}")
            if diff.removed:
                parts.append(f"removed={len(diff.removed)}")
            if diff.modified:
                parts.append(f"modified={len(diff.modified)}")
            if diff.new_wal_shm:
                parts.append(f"new_wal_shm={len(diff.new_wal_shm)}")
            failures.append(f"Mutation detected in {label}: " + ", ".join(parts))
    snap_after_s = time.monotonic() - snap_t1

    # 5. Validate smoke exit code, strict JSON (no NaN/Infinity), and 5-agent non-zero discovery.
    smoke_json_valid = False
    non_finite_hits: List[str] = []
    agent_stats: Dict[str, AgentSmokeStats] = {a: AgentSmokeStats(agent=a) for a in CANONICAL_AGENTS}
    json_duration_ms: Optional[float] = None
    parse_err: Optional[str] = None
    smoke_payload: Any = None

    if smoke_res["returncode"] != 0:
        failures.append(f"`agent-xray smoke --json` exited with status {smoke_res['returncode']}")
    else:
        raw_out = smoke_res["stdout"].strip()
        if not raw_out:
            parse_err = "empty stdout from `smoke --json`"
            failures.append(parse_err)
        else:
            try:
                smoke_payload = json.loads(raw_out, parse_constant=_reject_non_finite)
                smoke_json_valid = True
            except Exception as exc:
                parse_err = f"Invalid or non-finite JSON from `smoke --json`: {exc}"
                failures.append(parse_err)

    if smoke_json_valid:
        non_finite_hits = _walk_check_finite(smoke_payload)
        if non_finite_hits:
            failures.append(f"Non-finite JSON values detected: {non_finite_hits[:10]}")
        agent_stats, json_duration_ms, extract_warns = extract_smoke_stats(smoke_payload)
        for w in extract_warns:
            failures.append(w)

        for agent in CANONICAL_AGENTS:
            st = agent_stats[agent]
            if not st.present:
                failures.append(f"Agent '{agent}' missing from `smoke --json` output")
            elif st.discovered <= 0:
                failures.append(f"Agent '{agent}' discovered 0 sessions (expected > 0 across all 5 real agents)")
            if st.panics > 0:
                failures.append(f"Agent '{agent}' reported {st.panics} panic(s)")

    if args.max_rss_mb > 0 and smoke_res["rss_mb"] is not None:
        if smoke_res["rss_mb"] > args.max_rss_mb:
            failures.append(
                f"Peak RSS {smoke_res['rss_mb']:.2f} MiB exceeded ceiling {args.max_rss_mb:.2f} MiB"
            )

    # 6. Print clean summary tables.
    print("\n--- 1. Zero-Network Dependency Gate (`go list -deps ./cmd/agent-xray`) ---")
    if args.skip_go_deps:
        print("  SKIPPED (--skip-go-deps)")
    elif go_deps_pass:
        print(f"  PASS — 0 `net/http` packages across {go_deps_total} total Go dependencies")
    else:
        print(f"  FAIL — {go_deps_err or f'offending deps: {go_deps_offending}'}")

    print("\n--- 2. Real-Corpus Smoke Summary (`bin/agent-xray smoke --json`) ---")
    header = f"  {'Agent':<14} {'Discovered':>10} {'Parsed':>8} {'Duration(ms)':>13} {'Errors':>8} {'Status':>8}"
    print(header)
    print("  " + "-" * (len(header) - 2))
    total_disc = 0
    total_parsed = 0
    any_parsed = False
    for agent in CANONICAL_AGENTS:
        st = agent_stats[agent]
        total_disc += st.discovered
        if st.parsed is not None:
            total_parsed += st.parsed
            any_parsed = True
        parsed_str = str(st.parsed) if st.parsed is not None else "—"
        dur_str = f"{st.duration_ms:.1f}" if st.duration_ms is not None else "—"
        status_str = "PASS" if (st.present and st.discovered > 0 and st.panics == 0) else "FAIL"
        print(
            f"  {agent:<14} {st.discovered:>10d} {parsed_str:>8} {dur_str:>13} {st.errors:>8d} {status_str:>8}"
        )
    print("  " + "-" * (len(header) - 2))
    tot_parsed_str = str(total_parsed) if any_parsed else "—"
    tot_dur_str = f"{json_duration_ms:.1f}" if json_duration_ms is not None else f"{smoke_res['wall_s']*1000:.1f}"
    print(f"  {'TOTAL':<14} {total_disc:>10d} {tot_parsed_str:>8} {tot_dur_str:>13}")

    rss_str = f"{smoke_res['rss_mb']:.2f} MiB" if smoke_res["rss_mb"] is not None else "unavailable"
    fp_str = f"{smoke_res['footprint_mb']:.2f} MiB" if smoke_res["footprint_mb"] is not None else "n/a"
    print(
        f"\n  Exit Code: {smoke_res['returncode']} | Wall Time: {smoke_res['wall_s']*1000:.1f} ms "
        f"| Peak RSS: {rss_str} | Peak Footprint: {fp_str} "
        f"| Strict JSON (0 NaN/Inf): {'PASS' if (smoke_json_valid and not non_finite_hits) else 'FAIL'}"
    )
    if parse_err:
        print(f"  JSON Error: {parse_err}")
    if smoke_res["returncode"] != 0 and smoke_res["stderr"]:
        tail_lines = smoke_res["stderr"].strip().splitlines()[-20:]
        print("  Stderr tail:")
        for line in tail_lines:
            print(f"    {line}")

    print("\n--- 3. Zero-Mutation Filesystem Gate (Before vs After Snapshot) ---")
    z_hdr = (
        f"  {'Agent Dir':<22} {'Files (B->A)':>15} {'Total Size':>12} "
        f"{'Add/Mod/Rem':>12} {'New WAL/SHM':>12} {'Status':>8}"
    )
    print(z_hdr)
    print("  " + "-" * (len(z_hdr) - 2))
    for diff in diffs:
        files_ba = f"{diff.before.file_count}->{diff.after.file_count}"
        size_str = _fmt_bytes_precise(diff.after.total_size)
        amr = f"{len(diff.added)}/{len(diff.modified)}/{len(diff.removed)}"
        wal_str = str(len(diff.new_wal_shm))
        st_str = "PASS" if diff.passed else "FAIL"
        print(f"  {diff.label:<22} {files_ba:>15} {size_str:>12} {amr:>12} {wal_str:>12} {st_str:>8}")

    print(f"  (Snapshot overhead: pre={snap_before_s*1000:.0f} ms, post={snap_after_s*1000:.0f} ms)")
    for diff in diffs:
        if not diff.passed:
            print(f"\n  [MUTATION DETAIL] {diff.label} ({diff.root}):")
            for p in diff.added[:15]:
                print(f"    + ADDED      {p}")
            for p in diff.new_wal_shm[:15]:
                print(f"    ! NEW WAL/SHM {p}")
            for p, bs, asz, bm, am in diff.modified[:15]:
                print(f"    ~ MODIFIED   {p} (size {bs}->{asz}, mtime_ns {bm}->{am})")
            for p in diff.removed[:15]:
                print(f"    - REMOVED    {p}")

    overall_pass = len(failures) == 0
    print("\n" + "=" * 84)
    if overall_pass:
        print("TIER 2 VERIFICATION: PASS")
    else:
        print(f"TIER 2 VERIFICATION: FAIL ({len(failures)} failure(s))")
        for idx, msg in enumerate(failures, 1):
            print(f"  {idx}. {msg}")
    print("=" * 84)

    if args.report_json:
        report = {
            "passed": overall_pass,
            "failures": failures,
            "binary": str(bin_path),
            "binary_size_mb": round(bin_size_mb, 3),
            "excluded_antigravity_convs": sorted(excluded_convs),
            "go_deps_zero_net_http": {
                "skipped": args.skip_go_deps,
                "passed": go_deps_pass,
                "total_deps": go_deps_total,
                "offending": go_deps_offending,
                "error": go_deps_err,
            },
            "smoke": {
                "returncode": smoke_res["returncode"],
                "wall_ms": round(smoke_res["wall_s"] * 1000.0, 2),
                "peak_rss_mb": round(smoke_res["rss_mb"], 3) if smoke_res["rss_mb"] is not None else None,
                "peak_footprint_mb": (
                    round(smoke_res["footprint_mb"], 3)
                    if smoke_res["footprint_mb"] is not None
                    else None
                ),
                "json_valid": smoke_json_valid,
                "non_finite_hits": non_finite_hits,
                "agents": {
                    a: {
                        "present": st.present,
                        "discovered": st.discovered,
                        "parsed": st.parsed,
                        "duration_ms": st.duration_ms,
                        "errors": st.errors,
                        "panics": st.panics,
                    }
                    for a, st in agent_stats.items()
                },
            },
            "zero_mutation": {
                diff.label: {
                    "passed": diff.passed,
                    "before": {
                        "file_count": diff.before.file_count,
                        "total_size": diff.before.total_size,
                        "max_mtime_ns": diff.before.max_mtime_ns,
                        "excluded_count": diff.before.excluded_count,
                    },
                    "after": {
                        "file_count": diff.after.file_count,
                        "total_size": diff.after.total_size,
                        "max_mtime_ns": diff.after.max_mtime_ns,
                        "excluded_count": diff.after.excluded_count,
                    },
                    "added": diff.added[:50],
                    "removed": diff.removed[:50],
                    "modified": [
                        {
                            "path": p,
                            "before_size": bs,
                            "after_size": asz,
                            "before_mtime_ns": bm,
                            "after_mtime_ns": am,
                        }
                        for p, bs, asz, bm, am in diff.modified[:50]
                    ],
                    "new_wal_shm": diff.new_wal_shm[:50],
                }
                for diff in diffs
            },
        }
        args.report_json.parent.mkdir(parents=True, exist_ok=True)
        args.report_json.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")

    return 0 if overall_pass else 1


if __name__ == "__main__":
    sys.exit(main())
