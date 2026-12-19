# Copyright 2026 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Print timing and resource tables from run.py JSON lines."""

import argparse
import json
import math
from collections import defaultdict
from pathlib import Path
from statistics import median

MIB = 1 << 20


def load(paths):
    groups = defaultdict(list)
    for path in paths:
        with path.open() as f:
            for line in f:
                row = json.loads(line)
                key = (row["size"], row["rate"], row["precopy"])
                if row["ok"] and row["mode"] != "soak":
                    restored = row["restore"]
                    if (
                        restored["errors"]
                        or restored["pages"] != row["size"] * 256
                        or restored["echoes"] < 2
                    ):
                        raise ValueError(f"bad restore in {path}, cell {key}")
                    if "before_cut" in row and any(
                        restored[k] < row["before_cut"][k] for k in ("writes", "echoes")
                    ):
                        raise ValueError(f"stale restore in {path}, cell {key}")
                if row["mode"] == "soak" and not row["ok"]:
                    raise ValueError(f"aborted soak in {path}, cell {key}")
                if not row["ok"] and row["resume"] and "abort_progress_ms" not in row:
                    raise ValueError(f"unverified abort in {path}, cell {key}")
                groups[key].append(row)
    return sorted(groups.items())


def emit(*cells):
    print("| " + " | ".join(map(str, cells)) + " |")


def header(*names):
    emit(*names)
    emit(*(["---"] * len(names)))


def metrics(rows, key, scale=1, fmt=".1f", fn=median):
    values = [r[key] for r in rows if r.get(key) is not None]
    return format(fn(values) / scale, fmt) if values else "–"


def work_ratio(rows):
    # Weight each observation by the duration for which tracking was live.
    valid = [r for r in rows if "work_fraction" in r and "tracking_ms" in r]
    if not valid:
        return None
    before = sum(r["work_before"] * r["tracking_ms"] for r in valid)
    actual = sum(r["work_during"] * r["tracking_ms"] for r in valid)
    return actual / before


def check_matrix(groups, count):
    """Check the numeric pause and work targets on a full pair of runs."""
    seen = set()
    failures = []
    for (size, rate, pre), rows in groups:
        label = f"{size} MiB, {rate} MiB/s, {'pre-copy' if pre else 'ordinary'}"
        seen.add((size, rate, pre))
        expected = "rate" if pre else "control"
        if any(r["mode"] != expected or not r["resume"] for r in rows):
            failures.append(f"{label} requires {expected} runs with -leave-running")
        if sorted(r["iteration"] for r in rows) != list(range(1, count + 1)):
            failures.append(f"{label} has missing or duplicate attempts")
        if (not pre or rate <= 50) and not all(r["ok"] for r in rows):
            failures.append(f"{label} has aborted saves")
        if not pre:
            continue
        if rate <= 50:
            ratio = work_ratio(rows)
            if any("work_fraction" not in r for r in rows) or ratio is None:
                failures.append(f"{label} has missing work measurements")
            elif ratio < 0.90:
                failures.append(f"{label} work is {ratio:.2%}, below 90%")
        if size < 1024 and rate <= 50:
            continue
        if max(r["pause_ms"] for r in rows) >= 250:
            failures.append(f"{label} maximum pause reached 250 ms")
        completed = sorted(r["pause_ms"] for r in rows if r["ok"])
        if completed and completed[math.ceil(0.99 * len(completed)) - 1] >= 100:
            failures.append(f"{label} p99 of completed pauses reached 100 ms")
    for size in (256, 1024, 4096):
        for rate in (0, 10, 50, 100, 200):
            for pre in (False, True):
                if (size, rate, pre) not in seen:
                    failures.append(f"Missing {size} MiB, {rate} MiB/s, pre-copy={pre}")
    if failures:
        raise SystemExit("\n".join(failures))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("data", type=Path, nargs="+")
    parser.add_argument("--count", type=int)
    parser.add_argument(
        "--check", action="store_true", help="check the full pause and work matrix"
    )
    opts = parser.parse_args()
    groups = load(opts.data)
    header(
        "MiB",
        "MiB/s",
        "Save",
        "OK / abort",
        "p50",
        "p95",
        "p99",
        "Max",
        "Arm max",
        "FS",
        "FS share",
        "Total s",
        "Work",
    )
    for (size, rate, pre), rows in groups:
        if opts.count and len(rows) != opts.count:
            raise ValueError(f"{size}/{rate}/{pre} has {len(rows)} samples")
        pauses = sorted(r["pause_ms"] for r in rows)
        ok = sum(r["ok"] for r in rows)
        ratio = work_ratio(rows)
        shares = [
            r["fs_ms"] / r["sentry_pause_ms"]
            for r in rows
            if "fs_ms" in r and r.get("sentry_pause_ms", 0) > 0
        ]
        emit(
            size,
            rate,
            "Pre" if pre else "Ordinary",
            f"{ok} / {len(rows) - ok}",
            f"{median(pauses):.1f}",
            *(f"{pauses[math.ceil(p * len(pauses)) - 1]:.1f}" for p in (0.95, 0.99, 1)),
            metrics(rows, "arm_stall_ms", fn=max),
            metrics(rows, "fs_ms", fmt=".2f"),
            f"{median(shares):.3%}" if shares else "–",
            metrics(rows, "ms", 1000, ".2f"),
            f"{ratio:.1%}" if ratio is not None else "–",
        )
    print()
    header(
        "MiB",
        "MiB/s",
        "Save",
        "Copied MiB",
        "Final MiB",
        "CPU in s",
        "CPU out s",
        "Sandbox MiB",
        "Cgroup MiB",
        "Driver MiB",
        "Disk MiB",
    )
    for (size, rate, pre), rows in groups:
        emit(
            size,
            rate,
            "Pre" if pre else "Ordinary",
            metrics(rows, "copied_bytes", MIB),
            metrics(rows, "final_bytes", MIB),
            metrics(rows, "cpu_in_s", fmt=".2f"),
            metrics(rows, "cpu_out_s", fmt=".2f"),
            *(
                metrics(rows, key, MIB, fn=max)
                for key in ("sandbox_peak", "cgroup_peak", "driver_peak", "disk_peak")
            ),
        )
    print()
    header(
        "MiB",
        "MiB/s",
        "Tracking s",
        "Start RPC ms",
        "Longest batch ms",
        "First pass s",
        "Rounds",
        "Private KiB",
        "FS pages KiB",
        "Below 90%",
    )
    for (size, rate, pre), rows in groups:
        if not pre:
            continue
        ratios = [r["work_fraction"] for r in rows if "work_fraction" in r]
        fs_pages = [
            r["image_sizes"]["rootfs/pages.img"] / 1024
            for r in rows
            if "rootfs/pages.img" in r.get("image_sizes", {})
        ]
        emit(
            size,
            rate,
            metrics(rows, "tracking_ms", 1000, ".2f"),
            metrics(rows, "arm_ms"),
            metrics(rows, "protect_ms", fn=max),
            metrics(rows, "first_ms", 1000, ".2f"),
            f"{median(len(r['rounds']) for r in rows):g}",
            metrics(rows, "private_bytes", 1024),
            f"{median(fs_pages):g}" if fs_pages else "–",
            f"{sum(v < 0.90 for v in ratios)} / {len(ratios)}",
        )
    if opts.check:
        check_matrix(groups, opts.count or 30)


if __name__ == "__main__":
    main()
