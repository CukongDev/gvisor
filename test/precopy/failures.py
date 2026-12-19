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


"""Exercise pre-copy errors in an isolated systrap runtime."""

import argparse
import contextlib
import hashlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from run import Guest, Run, dependencies, exited, read_at, require, restore, wait_driver


def wait_until(predicate, what, seconds=10):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        if predicate():
            return
        time.sleep(0.001)
    raise RuntimeError(f"timed out waiting for {what}")


def progress(guest):
    # Require new wake-ups, writes and replies, even after a failed cut.
    offset = guest.output.stat().st_size

    def advanced():
        data = read_at(guest.output, offset)
        require("ERROR " not in data and "MISMATCH" not in data, data[-500:])
        rows = [line.split() for line in data.split("\n")[:-1] if line.startswith("P ")]
        return len(rows) >= 2 and all(
            int(rows[-1][i]) > int(rows[0][i]) for i in (3, 4)
        )

    wait_until(advanced, "guest progress", 3)
    return guest.output.stat().st_size - offset


def submit(
    guest, image, flags=(), error=None, resume=True, precopy=True, inject=None, when=1
):
    cmd = guest.checkpoint_cmd(image, precopy=precopy, resume=resume, extra=flags)
    if inject:
        cmd = [
            "strace",
            "-o",
            os.devnull,
            "-f",
            "--seccomp-bpf",
            "-e",
            f"trace={inject}",
            "-e",
            f"inject={inject}:error=EIO:when={when}",
            *cmd,
        ]
    off = guest.err.stat().st_size
    proc = guest.launch(cmd)
    try:
        rc = proc.wait(timeout=90)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    log = read_at(guest.err, off)
    require(
        (rc != 0 and error in log) if error else rc == 0,
        f"checkpoint exited {rc}, expected {error}: {log[-1500:]}",
    )
    return log


def digest(image):
    result = {}
    for path in image.rglob("*"):
        if path.is_file():
            with path.open("rb") as f:
                result[str(path.relative_to(image))] = hashlib.file_digest(
                    f, "sha256"
                ).hexdigest()
    return result


def killed(guest, image, phase):
    # At every target point, kill only the checkpoint client. Leave the
    # sandbox and its controller intact. Observe phase boundaries externally.
    off = guest.err.stat().st_size
    boot = guest.boot.stat().st_size
    workspace = image.with_name(image.name + ".precopy")
    pending = workspace / "pending"
    pages = pending / "pages.img"
    cmd = guest.checkpoint_cmd(image, extra=["-precopy-lease=1s"])
    proc = guest.launch(cmd)

    def target():
        log = read_at(guest.err, off)
        require(proc.poll() is None, f"missed {phase}: {log[-1200:]}")
        if phase == "first":
            return (
                "Pre-copy tracking started" in log and "Pre-copy first pass" not in log
            )
        if phase == "round":
            return "Pre-copy first pass" in log and "Pre-copy cut starting" not in log
        if phase == "cut":
            return (
                "pausing all tasks" in read_at(guest.boot, boot)
                and "Pre-copy cut RPC took" not in log
            )
        return (
            "Pre-copy cut RPC took" in log
            and "Pre-copy packed" not in log
            and pages.exists()
            and pages.stat().st_blocks > 0
        )

    try:
        wait_until(target, phase)
    finally:
        proc.kill()
        proc.wait()
    when = time.monotonic()
    require(proc.returncode == -signal.SIGKILL, "driver did not die by SIGKILL")
    require(not digest(image) and pending.is_dir(), "interrupted image visible")
    progress(guest)
    if phase == "cut":
        wait_until(
            lambda: "Tasks resumed after save" in read_at(guest.boot, boot),
            "end of cut",
        )
        progress(guest)
    recovery = (time.monotonic() - when) * 1e3
    # Retry without a stop RPC from the dead client. A still-active session
    # rejects the retry. Allow scheduling time after the one-second lease.
    if phase in ("first", "round"):
        time.sleep(max(0, when + 1.15 - time.monotonic()))
    submit(guest, image)
    require(not any(workspace.iterdir()), "next save failed to clean staging")
    verified = restore(guest.run, image)
    shutil.rmtree(image)
    return {"case": "kill-" + phase, "progress_ms": recovery, "retry": verified}


@contextlib.contextmanager
def small_disk(path, mib):
    path.mkdir()
    subprocess.run(
        [
            "mount",
            "-t",
            "tmpfs",
            "-o",
            f"size={mib}M,nosuid,nodev,noexec",
            "tmpfs",
            path,
        ],
        check=True,
    )
    try:
        yield
    finally:
        subprocess.run(["umount", path], check=True)


def concurrent(guest, image):
    off = guest.err.stat().st_size
    proc = guest.launch(guest.checkpoint_cmd(image, extra=["-precopy-lease=2s"]))
    try:
        wait_until(
            lambda: "Pre-copy tracking started" in read_at(guest.err, off), "tracking"
        )
        proc.send_signal(signal.SIGSTOP)
        second = guest.run.tmp / "second"
        submit(guest, second, error="locking sandbox for pre-copy")
        submit(guest, second, error="pre-copy already in progress", precopy=False)
        progress(guest)
        time.sleep(2.1)
        # The competing commands also log EBUSY. Check only the resumed client.
        off = guest.err.stat().st_size
        proc.send_signal(signal.SIGCONT)
        require(proc.wait(timeout=10) != 0, "stale lease accepted")
        log = read_at(guest.err, off)
        require("busy" in log.lower(), f"expected expired lease: {log[-500:]}")
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    require(not digest(image), "stalled client published a checkpoint")
    progress(guest)
    return {"case": "concurrent-and-stalled"}


def rejected_files(guest, image):
    # The image, staging and plan need five files. Each of the 31
    # bundles, including rootfs, adds four. uRPC rejects more than 128.
    flags = ["-precopy-lease=1m"]
    flags.extend(f"-fs-checkpoint-paths=part{i}/=other{i}:/" for i in range(30))
    log = submit(guest, image, flags, error="too many files")
    require("Pre-copy cut starting" in log, "file rejection before the cut request")
    require(not digest(image), "image after local file rejection")
    # A healthy control connection must release the lease immediately.
    submit(guest, image, ["-precopy-cut-limit=0"], error="exceeds cut limit")
    require(not digest(image), "image after retry exceeded the cut limit")
    progress(guest)
    return {"case": "rejected-files-and-retry"}


def renamed_socket(guest, image):
    # A saved sandbox ID can be reused. Only the original connection is
    # allowed to collect the write log or supply the kernel state.
    sock = guest.path / "run" / f"runsc-{guest.name}.sock"
    moved = sock.with_suffix(".moved")
    off = guest.err.stat().st_size
    proc = guest.launch(guest.checkpoint_cmd(image))
    try:
        wait_until(
            lambda: "Pre-copy tracking started" in read_at(guest.err, off), "tracking"
        )
        sock.rename(moved)
        try:
            require(
                "Pre-copy first pass" not in read_at(guest.err, off),
                "missed first pass before renaming the control socket",
            )
            require(proc.wait(timeout=90) == 0, read_at(guest.err, off)[-1200:])
        finally:
            moved.rename(sock)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    progress(guest)
    verified = restore(guest.run, image)
    shutil.rmtree(image)
    return {"case": "renamed-socket", "verified": verified}


def exercises(run):
    # An unresponsive client must fail the test, not count as a clean abort.
    child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])
    try:
        wait_driver(child, 0.05)
        raise RuntimeError("driver watchdog did not fire")
    except subprocess.TimeoutExpired:
        require(child.returncode == -signal.SIGKILL, "watchdog did not reap driver")
    yield {"case": "watchdog"}

    image = run.tmp / "image"
    with Guest(run, "source") as guest:
        guest.start()
        for phase in ("first", "round", "cut", "pack"):
            yield killed(guest, image, phase)
        yield rejected_files(guest, image)
        yield renamed_socket(guest, image)
        yield concurrent(guest, image)
        for name, flags, error in [
            (
                "max-rounds",
                ["-precopy-max-rounds=1", "-precopy-final-bytes=0"],
                "did not converge",
            ),
            ("timeout", ["-precopy-timeout=1ms"], "timed out"),
            ("cut-limit", ["-precopy-cut-limit=0"], "exceeds cut limit"),
            (
                "compression",
                ["-compression=flate-best-speed"],
                "requires -compression=none",
            ),
            (
                "nested-stage",
                [f"-precopy-staging-dir={image}/data"],
                "staging must be outside",
            ),
        ]:
            submit(guest, image, flags, error)
            progress(guest)
            require(not digest(image), f"partial image after {name}")
            yield {"case": name}
        (image / "gcs_opts.json").write_text("{}")
        submit(guest, image, error="not supported with GCS")
        (image / "gcs_opts.json").unlink()
        yield {"case": "checkpoint-gofer"}
        log = submit(guest, image, error="input/output error", inject="pwrite64")
        require("staging memory" in log, "write failure outside staging")
        require(not digest(image), "image published after EIO")
        progress(guest)
        yield {"case": "stage-eio"}

        submit(guest, image)
        before = digest(image)
        for case, syscall, when, phase in (
            ("stage-sync-eio", "fdatasync", 1, "syncing staging file"),
            ("plan-sync-eio", "fdatasync", 2, "syncing page plan"),
            ("sync-eio", "fsync", 1, "syncing pages file"),
            ("exchange-eio", "renameat2", 2, "publishing pre-copy image"),
        ):
            log = submit(
                guest, image, error="input/output error", inject=syscall, when=when
            )
            require(
                "Pre-copy cut RPC took" in log and phase in log,
                f"failure outside {phase}: {log[-900:]}",
            )
            progress(guest)
            require(before == digest(image), f"{case} changed the previous image")
            yield {"case": case, "previous": restore(run, image)}
        # The old image is internally consistent but stale for a new save.
        rows = [
            line.split()
            for line in read_at(guest.output).split("\n")[:-1]
            if line.startswith("P ")
        ]
        pulse = {"writes": int(rows[-1][3]), "echoes": int(rows[-1][4])}
        try:
            restore(run, image, before_cut=pulse)
        except RuntimeError as e:
            require("stale restore:" in str(e), str(e))
        else:
            raise RuntimeError("accepted stale checkpoint")
        yield {"case": "stale-image"}
        shutil.rmtree(image)

        small = run.tmp / "small"
        with small_disk(small, 16):
            submit(guest, image, [f"-precopy-staging-dir={small}"], "no space left")
            require(
                not digest(image) and not any(small.iterdir()),
                "leftovers after stage error",
            )
            progress(guest)
            yield {"case": "stage-enospc"}

        # Leave room for one valid image and a partial replacement.
        with small_disk(run.tmp / "limited", run.size + 32):
            saved = run.tmp / "limited" / "image"
            flags = [f"-precopy-staging-dir={run.tmp}/scratch"]
            submit(guest, saved, flags)
            before = digest(saved)
            log = submit(guest, saved, flags, error="no space left")
            require(
                "writing pages file" in log and "Pre-copy cut RPC took" in log,
                f"failure outside packing: {log[-900:]}",
            )
            progress(guest)
            require(before == digest(saved), "previous checkpoint changed")
            verified = restore(run, saved)
            yield {"case": "pack-enospc", "previous": verified}
        yield {"case": "source", "verified": guest.verify()}

    with Guest(run, "exiting") as guest:
        guest.start()
        off = guest.err.stat().st_size
        proc = guest.launch(guest.checkpoint_cmd(image))
        try:
            wait_until(
                lambda: "Pre-copy tracking started" in read_at(guest.err, off),
                "tracking before exit",
            )
            guest.call("kill", "KILL")
            require(
                proc.wait(timeout=20) != 0 and not digest(image),
                "save survived source exit",
            )
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()
        yield {"case": "sandbox-exit"}

    with Guest(run, "terminating") as guest:
        guest.start()
        submit(
            guest,
            image,
            ["-precopy-cut-limit=0"],
            error="exceeds cut limit",
            resume=False,
        )
        wait_until(lambda: exited(guest.pid), "exit after cut failure")
        require(not digest(image), "failed non-resume save published an image")
        yield {"case": "cut-limit-without-resume"}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("workload", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--work-dir", required=True, type=Path)
    args = parser.parse_args()
    require(
        os.getpid() == 1 and os.geteuid() == 0,
        "use private mount, PID and network namespaces",
    )
    subprocess.run(["ip", "link", "set", "dev", "lo", "up"], check=True)
    args.work_dir.mkdir(exist_ok=True, parents=True)
    with (
        tempfile.TemporaryDirectory(dir=args.work_dir.resolve()) as tmp,
        args.output.open("w") as out,
    ):
        run = Run(
            args.binary.resolve(),
            args.workload.resolve(),
            dependencies(args.workload.resolve()),
            Path(tmp),
            "rate",
            256,
            20,
            3,
        )
        for case in exercises(run):
            print(json.dumps(case), file=out, flush=True)
            print(case["case"], "passed", flush=True)


if __name__ == "__main__":
    main()
