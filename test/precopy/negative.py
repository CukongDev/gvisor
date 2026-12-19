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

"""Use an isolated Bazel package overlay to suppress one write mark per run."""

import argparse
import json
import os
import shutil
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
# Name, path below pkg/sentry, statement prefix, package/test, Go test.
MARKS = [
    (
        "allocate",
        "pgalloc/pgalloc.go",
        "f.MarkWritten(fr)",
        "pgalloc",
        "TestAllocateAndDecommitTracked",
    ),
    (
        "decommit",
        "pgalloc/pgalloc.go",
        "f.markFreed(fr)",
        "pgalloc",
        "TestAllocateAndDecommitTracked",
    ),
    (
        "internal-copy",
        "pgalloc/pgalloc.go",
        "f.MarkWritten(memmap.",
        "pgalloc",
        "TestCopyFromTracked",
    ),
    (
        "grant-write",
        "mm/write_tracking.go",
        "mm.mf.MarkWritten(seg.",
        "mm",
        "TestWriteTrackingFault",
    ),
    (
        "partial-translation",
        "mm/write_tracking.go",
        "mm.mf.MarkWritten(t.",
        "mm",
        "TestWriteTrackingTranslations/partial",
    ),
    (
        "tmpfs-overwrite",
        "fsimpl/tmpfs/regular_file.go",
        "fs.mf.MarkWritten(",
        "fsimpl/tmpfs",
        "TestTrackedFileWrites",
    ),
    (
        "truncate",
        "fsutil/file_range_set.go",
        "mf.MarkWritten(",
        "fsimpl/tmpfs",
        "TestTrackedFileWrites",
    ),
    (
        "gofer-cache",
        "fsimpl/gofer/regular_file.go",
        "mf.MarkWritten(",
        "fsimpl/gofer",
        "TestTrackedCacheWrite",
    ),
    (
        "io-uring",
        "fsimpl/iouringfs/buffer.go",
        "b.mf.MarkWritten(",
        "fsimpl/iouringfs",
        "TestTrackedRingWriteback",
    ),
    (
        "packet-ring",
        "socket/netstack/packetmmap/ring_buffer.go",
        "rb.mf.AddAlwaysWritten(",
        "socket/netstack/packetmmap",
        "TestRingAlwaysWritten",
    ),
    (
        "always-written-end",
        "pgalloc/write_tracking.go",
        "f.MarkWritten(fr)",
        "pgalloc",
        "TestWriteWindows",
    ),
    (
        "vdso-update",
        "kernel/vdso.go",
        "defer v.mf.MarkWritten(",
        "kernel",
        "TestTrackedKernelWrites",
    ),
    (
        "vdso-cut",
        "kernel/kernel.go",
        "k.mf.MarkWritten(",
        "kernel",
        "TestFinalWritesIncludesIdleVDSO",
    ),
]


def target(package):
    return f"//pkg/sentry/{package}:{Path(package).name}_test"


def check_inventory():
    sentry = ROOT / "pkg/sentry"
    for path in sentry.rglob("*.go"):
        if path.name.endswith("_test.go"):
            continue
        for index, line in enumerate(path.read_text().splitlines(), 1):
            calls = (".MarkWritten(", ".markFreed(", ".AddAlwaysWritten(")
            if not any(call in line for call in calls) or line.lstrip().startswith(
                "//"
            ):
                continue
            if not any(
                path == sentry / file and line.lstrip().startswith(prefix)
                for _, file, prefix, _, _ in MARKS
            ):
                raise SystemExit(f"Missing mutation test for {path}:{index}")


def run(targets, log, flags):
    opts = os.environ.get("BAZEL_OPTIONS", "")
    args = [
        "make",
        "test",
        "DOCKER_BUILD=false",
        f"TARGETS={targets}",
        f"BAZEL_OPTIONS={opts} --nocache_test_results {flags}",
    ]
    with log.open("w") as out:
        result = subprocess.run(
            args, check=False, cwd=ROOT, stdout=out, stderr=subprocess.STDOUT
        )
    return result.returncode


def check(mark, output):
    name, file, prefix, package, test = mark
    src = Path("pkg/sentry") / file
    log = output / f"{name}.log"
    with tempfile.TemporaryDirectory() as temp:
        # Shadows a package only for this invocation. The real checkout
        # remains usable even if the test runner is killed.
        dst = Path(temp) / src
        shutil.copytree((ROOT / src).parent, dst.parent)
        lines = dst.read_text().splitlines(keepends=True)
        (index,) = [
            i for i, line in enumerate(lines) if line.lstrip().startswith(prefix)
        ]
        lines[index] = "if false { " + lines[index].strip() + " }\n"
        dst.write_text("".join(lines))
        result = run(
            target(package),
            log,
            f"--package_path={temp}:%workspace% --test_filter={test}",
        )
    # A compiler error, timeout, or unrelated failure is not a detection.
    detected = result != 0 and f"--- FAIL: {test} (" in log.read_text()
    return {
        "mark": name,
        "source": f"{src}:{index + 1}",
        "test": test,
        "detected": detected,
        "log": log.name,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--mark", choices=[m[0] for m in MARKS], action="append")
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    check_inventory()
    marks = [m for m in MARKS if not args.mark or m[0] in args.mark]
    targets = sorted({target(m[3]) for m in marks})
    if run(" ".join(targets), args.output / "control.log", ""):
        raise SystemExit("Unmodified tests failed. See control.log.")
    results = []
    for mark in marks:
        row = check(mark, args.output)
        print(json.dumps(row), flush=True)
        results.append(row)
    (args.output / "results.json").write_text(json.dumps(results, indent=2) + "\n")
    if not all(row["detected"] for row in results):
        raise SystemExit("At least one missing mark was not detected.")


if __name__ == "__main__":
    main()
