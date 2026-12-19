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

"""Run local systrap save/restore checks. See PRECOPY.md for the namespace setup."""

import argparse
import concurrent.futures
import contextlib
import dataclasses
import datetime
import errno
import itertools
import json
import os
import re
import select
import shutil
import subprocess
import tempfile
import threading
import time
from pathlib import Path

TICKS = os.sysconf("SC_CLK_TCK")


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def exited(pid):
    try:
        return Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[0] == "Z"
    except (FileNotFoundError, ProcessLookupError):
        return True


def wait_driver(proc, timeout):
    # Keep wait4 accounting without letting a stuck checkpoint hang a cell.
    try:
        fd = os.pidfd_open(proc.pid)
        try:
            poller = select.poll()
            poller.register(fd, select.POLLIN)
            if not poller.poll(int(timeout * 1000)):
                raise subprocess.TimeoutExpired(proc.args, timeout)
        finally:
            os.close(fd)
        _, status, usage = os.wait4(proc.pid, 0)
        proc.returncode = os.waitstatus_to_exitcode(status)
        return usage
    except BaseException:
        proc.kill()
        proc.wait()
        raise


def check_freshness(restored, before_cut):
    for counter in ("writes", "echoes"):
        require(
            restored[counter] >= before_cut[counter],
            f"stale restore: {counter} {restored[counter]} < {before_cut[counter]}",
        )


def reap():
    # This harness is PID 1 in its own namespace. Reap orphaned runtime
    # processes between commands, after the direct child has been waited on.
    while True:
        try:
            if os.waitpid(-1, os.WNOHANG)[0] == 0:
                return
        except ChildProcessError:
            return


def read_at(path, offset=0):
    with path.open("rb") as f:
        f.seek(offset)
        return f.read().decode(errors="replace")


def duration_ms(text):
    match = re.fullmatch(r"(?:(\d+)m)?([\d.]+)(ns|µs|ms|s)", text)
    minutes, n, unit = match.groups()
    return (
        60000 * int(minutes or 0)
        + float(n) * {"ns": 1e-6, "µs": 1e-3, "ms": 1, "s": 1000}[unit]
    )


def timestamp(line, epoch_ns):
    date = datetime.datetime.fromtimestamp(epoch_ns / 1e9, datetime.UTC)
    text = str(date.year) + line[1:21]
    t = datetime.datetime.strptime(text, "%Y%m%d %H:%M:%S.%f")
    return int(t.replace(tzinfo=datetime.UTC).timestamp() * 1e9)


def proc_stats(pid, maps=False):
    """CPU seconds, aggregate resident bytes, process count and optional maps."""
    cpu = rss = processes = lines = files = stub_lines = anon = backing = 0
    for path in Path("/proc").glob("[0-9]*/stat"):
        try:
            raw = path.read_text()
            fields = raw.rsplit(")", 1)[1].split()
            proc = path.parent
            # The live sandbox and its systrap stubs are in a private PID
            # namespace. They share the sandbox's innermost PID namespace.
            if fields[0] == "Z" or not os.path.samefile(
                proc / "ns/pid", f"/proc/{pid}/ns/pid"
            ):
                continue
            processes += 1
            cpu += sum(map(int, fields[11:15]))
            rss += int(fields[21]) * os.sysconf("SC_PAGESIZE")
            status = (proc / "status").read_text()
            if m := re.search(r"RssAnon:\s+(\d+)", status):
                anon += int(m[1]) * 1024
            if proc.name == str(pid):
                for f in (proc / "fd").iterdir():
                    try:
                        if os.readlink(f).startswith("/memfd:runsc-memory "):
                            backing = f.stat().st_blocks * 512
                            break
                    except FileNotFoundError:
                        pass
            if maps:
                n = (proc / "maps").read_text().count("\n")
                lines += n
                if proc.name != str(pid):
                    stub_lines += n
                files += len(list((proc / "fd").iterdir()))
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
    return {
        "cpu": cpu / TICKS,
        "rss": rss,
        "processes": processes,
        "maps": lines,
        "fds": files,
        "stub_maps": stub_lines,
        "app_bytes": backing,
        "anon": anon,
    }


def disk_usage(image, driver=None, stage=None):
    # Include anonymous O_TMPFILE staging data, deduplicated by inode.
    files = {}
    paths = []
    work = image.with_name(image.name + ".precopy")
    for root in (image, work / "pending", work / "publishing"):
        try:
            paths.extend(root.rglob("*"))
        except FileNotFoundError:
            pass
    if driver is not None:
        paths += list(Path(f"/proc/{driver}/fd").glob("*"))
    for path in paths:
        try:
            if path.is_symlink():
                name = os.readlink(path)
                if not name.startswith(str(image)) and not (
                    stage and name.startswith(str(stage) + "/")
                ):
                    continue
            st = path.stat()
            files[st.st_dev, st.st_ino] = st.st_blocks * 512
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
    return sum(files.values())


def dependencies(workload):
    p = subprocess.run(
        ["ldd", workload],
        check=False,
        capture_output=True,
        text=True,
        env=dict(os.environ, LC_ALL="C"),
    )
    if p.returncode != 0:
        require(
            "not a dynamic executable" in p.stderr or "statically linked" in p.stdout,
            p.stderr,
        )
    require("not found" not in p.stdout, p.stdout)
    return [Path(s) for s in re.findall(r"(/\S+) \(0x", p.stdout)]


@dataclasses.dataclass
class Run:
    binary: Path
    workload: Path
    libraries: list
    tmp: Path
    mode: str
    size: int
    rate: int
    cpus: int
    sample_maps: bool = False
    driver_cpus: str = ""
    iouring: bool = False
    cgroup_root: Path | None = None
    sandbox_cpus: str = ""
    watchdog: float = 180


def move_members(src, dst):
    # A systrap stub can appear or exit while its parent is being moved.
    for _ in range(50):
        pids = (src / "cgroup.procs").read_text().split()
        if not pids:
            return
        for pid in pids:
            require(int(pid) > 1, f"unexpected PID {pid} in {src}")
            try:
                (dst / "cgroup.procs").write_text(pid)
            except ProcessLookupError:
                pass
    raise RuntimeError(f"could not drain {src}")


def remove_group(group):
    until = time.monotonic() + 5
    while True:
        try:
            group.rmdir()
            return
        except OSError as e:
            if e.errno != errno.EBUSY or time.monotonic() >= until:
                raise
            reap()
            time.sleep(0.01)


class Guest:
    """One OCI sandbox running the memory checker as its init process."""

    def __init__(self, run, label):
        self.run = run
        self.path = run.tmp / label
        self.name = "precopy-" + label
        self.output = self.path / "app.log"
        self.err = self.path / "runtime.log"
        self.pid_file = self.path / "pid"
        self.logs = self.path / "logs"
        self.groups = []

    def __enter__(self):
        self.path.mkdir()
        self.logs.mkdir()
        root = self.path / "rootfs"
        for folder in ["proc", "tmp", "dev/shm", "sys"]:
            (root / folder).mkdir(parents=True)
        shutil.copy2(self.run.workload, root / "app")
        for lib in self.run.libraries:
            target = root / lib.relative_to("/")
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(lib, target)
        spec = {
            "ociVersion": "1.0.2",
            "annotations": {"io.kubernetes.cri.container-name": "worker"},
            "process": {
                "terminal": False,
                "user": {"uid": 0, "gid": 0},
                "env": ["PATH=/"],
                "cwd": "/",
                "args": ["/app", self.run.mode, str(self.run.size), str(self.run.rate)],
            },
            "root": {"path": "rootfs", "readonly": False},
            "hostname": "precopy",
            "mounts": [
                {"type": "proc", "destination": "/proc", "source": "proc"},
                {"type": "tmpfs", "destination": "/tmp", "source": "tmpfs"},
                {"type": "tmpfs", "destination": "/dev/shm", "source": "tmpfs"},
            ],
            "linux": {
                "namespaces": [
                    {"type": name} for name in ("mount", "pid", "ipc", "uts")
                ]
                + [{"type": "network", "path": "/proc/1/ns/net"}]
            },
        }
        (self.path / "config.json").write_text(json.dumps(spec))
        return self

    def __exit__(self, *exc):
        try:
            if self.pid_file.exists():
                self.call("delete", "--force", check=False)
            reap()
            shutil.rmtree(self.path)
        finally:
            for group in self.groups:
                remove_group(group)

    def setup_groups(self):
        # Only write control files within this guest's new leaf groups.
        # The driver, monitor and other guests remain outside both.
        for limit in (str(5 << 30), "max"):
            group = Path(
                tempfile.mkdtemp(prefix="gvisor-precopy-", dir=self.run.cgroup_root)
            )
            self.groups.append(group)
            (group / "cpu.max").write_text(f"{self.run.cpus * 100000} 100000")
            (group / "memory.max").write_text(limit)

    @contextlib.contextmanager
    def saving(self):
        if not self.groups:
            yield
            return
        live, saving = self.groups
        try:
            move_members(live, saving)
            require(
                str(self.pid) in (saving / "cgroup.procs").read_text().split(),
                "sandbox outside checkpoint cgroup",
            )
            yield
        finally:
            move_members(saving, live)

    def group_usage(self):
        usage = {"cpu_usec": 0, "throttled_usec": 0, "memory": 0}
        for group in self.groups:
            stats = dict(
                line.split() for line in (group / "cpu.stat").read_text().splitlines()
            )
            usage["cpu_usec"] += int(stats["usage_usec"])
            usage["throttled_usec"] += int(stats["throttled_usec"])
            usage["memory"] += int((group / "memory.current").read_text())
        return usage

    def soak_stats(self):
        # With the workload bundle on tmpfs these two logs grow in the
        # guest cgroups. Record both sides of the charge separately.
        usage = {
            "log_bytes": sum(p.stat().st_blocks * 512 for p in (self.output, self.boot))
        }
        if self.groups:
            usage["shmem_bytes"] = sum(
                int(
                    dict(
                        line.split()
                        for line in (g / "memory.stat").read_text().splitlines()
                    )["shmem"]
                )
                for g in self.groups
            )
        return usage

    def command(self, action, *args):
        flags = [
            f"--root={self.path}/run",
            f"--shared-root={self.run.tmp.parent}/shared",
            "--platform=systrap",
            "--network=sandbox",
            "--host-settings=ignore",
            "--allow-suid",
            "--ignore-cgroups=true",
            "--log-format=json",
            "--alsologtostderr",
            f"--debug-log={self.logs}/",
            "--overlay2=root:self",
        ]
        if self.run.iouring:
            flags.append("--iouring")
        if action in ("create", "restore"):
            flags.append("--cpu-num-from-quota")
        if action == "start":
            flags.append("--allow-connected-on-save")
        cmd = [self.run.binary, *flags, action]
        if action == "kill":
            cmd.extend([self.name, *args])
        else:
            cmd.extend([*args, self.name])
        if action in ("create", "restore"):
            cpus = self.run.sandbox_cpus
            if not cpus and not self.groups and self.run.cpus:
                cpus = ",".join(
                    map(str, sorted(os.sched_getaffinity(0))[: self.run.cpus])
                )
            if cpus:
                cmd = ["taskset", "-c", cpus, *cmd]
            if self.groups:
                cmd = [
                    "sh",
                    "-ec",
                    'echo 0 > "$1/cgroup.procs"; shift; exec "$@"',
                    "precopy",
                    self.groups[0],
                    *cmd,
                ]
        if action == "checkpoint" and self.run.driver_cpus:
            cmd = ["taskset", "-c", self.run.driver_cpus, *cmd]
        return cmd

    def launch(self, cmd):
        with self.output.open("ab") as out, self.err.open("ab") as err:
            return subprocess.Popen(
                cmd, stdin=subprocess.DEVNULL, stdout=out, stderr=err
            )

    def call(self, action, *args, check=True):
        proc = self.launch(self.command(action, *args))
        try:
            status = proc.wait(timeout=120)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise
        if check and status:
            raise RuntimeError(f"{action} exited {status}: {read_at(self.err)[-1400:]}")
        return status

    def wait_for(self, marker, timeout=90):
        end = time.monotonic() + timeout
        offset = 0
        while time.monotonic() < end:
            text = read_at(self.output, offset)
            for line in text.splitlines():
                if line.startswith(("ERROR", "MISMATCH")):
                    raise RuntimeError(line)
                if line.startswith(marker):
                    return line
            offset += len(text[: text.rfind("\n") + 1].encode())
            time.sleep(0.01)
        raise RuntimeError(
            f"waiting for {marker}: {read_at(self.output)[-600:]} {read_at(self.err)[-600:]}"
        )

    def start(self, image=None):
        if self.run.cgroup_root:
            self.setup_groups()
        args = ["-bundle", self.path, "-pid-file", self.pid_file]
        if image:
            self.call("restore", *args, "-image-path", image, "-background", "-detach")
        else:
            self.call("create", *args)
            self.call("start")
            self.wait_for("READY")
        self.pid = int(self.pid_file.read_text())
        if self.groups:
            require(
                str(self.pid) in (self.groups[0] / "cgroup.procs").read_text().split(),
                "sandbox outside application cgroup",
            )
        self.boot = next(self.logs.glob("*.boot.*"))

    def verify(self, restored=False):
        self.call("kill", "USR1")
        if restored:
            self.call("wait", "-restore")
        line = self.wait_for("VERIFIED")
        pages, errors, writes, echoes, forks = map(int, line.split()[1:])
        require(pages == self.run.size * 256 and not errors and echoes >= 2, line)
        require(self.run.mode != "exact" or forks > 0, line)
        return {
            "pages": pages,
            "errors": errors,
            "writes": writes,
            "echoes": echoes,
            "forks": forks,
        }

    def checkpoint_cmd(self, image, precopy=True, resume=True, split=True, extra=()):
        args = ["-image-path", image, *extra]
        if precopy:
            args.append("-precopy")
        if resume:
            args.append("-leave-running")
        if split:
            args.extend(["-fs-checkpoint-paths", "rootfs/=worker:/"])
        return self.command("checkpoint", *args)


def parse_checkpoint(log, boot, start, end, pulses, rate):
    record = {"rounds": [], "copied_bytes": 0}
    tracking, cut = start, end
    last_round = None
    for line in log.splitlines():
        if "Pre-copy " not in line:
            continue
        t = timestamp(line, start)
        if m := re.search(r"tracking started in (\S+),", line):
            record["arm_ms"] = duration_ms(m[1])
            tracking = t - int(record["arm_ms"] * 1e6)
            armed = t
        if m := re.search(r"first pass took (\S+), copied (\d+)", line):
            record["first_ms"] = duration_ms(m[1])
            record["first_bytes"] = int(m[2])
            record["copied_bytes"] += int(m[2])
            if protection := re.search(r"longest protection ([\d.msnµ]+)", line):
                record["protect_ms"] = duration_ms(protection[1])
                # Include all protection batches in the stall bound.
                armed = t
        if m := re.search(
            r"round (\d+) took (\S+), collection (\S+), "
            r"dirty (\d+) bytes, copied (\d+)",
            line,
        ):
            last_round = t
            record["rounds"].append(
                {
                    "ms": duration_ms(m[2]),
                    "collect_ms": duration_ms(m[3]),
                    "dirty": int(m[4]),
                    "copied": int(m[5]),
                }
            )
            record["copied_bytes"] += int(m[5])
        if "cut starting" in line:
            cut = t
            record["cut_ns"] = t
        if m := re.search(r"cut RPC took (\S+),", line):
            record["rpc_ms"] = duration_ms(m[1])
        if m := re.search(
            r"packed (\d+) bytes, private (\d+) bytes, final (\d+)", line
        ):
            record.update(
                packed_bytes=int(m[1]), private_bytes=int(m[2]), final_bytes=int(m[3])
            )
            record["copied_bytes"] += int(m[1]) + int(m[2]) + int(m[3])
    for line in boot.splitlines():
        if "pausing all tasks" in line:
            record["paused_at"] = timestamp(line, start)
        if "Tasks resumed after save" in line and "paused_at" in record:
            record["sentry_pause_ms"] = (
                timestamp(line, start) - record["paused_at"]
            ) / 1e6
        if m := re.search(r"Split filesystem save took \[([^\]]+)", line):
            record["fs_ms"] = duration_ms(m[1])
        m = re.search(r"save scanning took (\S+) for (\d+) allocated bytes", line)
        if m and int(m[2]) > record.get("allocated", 0):
            record["scan_ms"], record["allocated"] = duration_ms(m[1]), int(m[2])
            if split := re.search(r"(\d+) bytes expected \+ (\d+) bytes new", line):
                record["known"], record["new"] = int(split[1]), int(split[2])
    # An abort at the round cap stops tracking before driver cleanup.
    # The pulse window for pause measurement still covers the full command.
    if "did not converge" in log:
        require(last_round is not None, "missing last live round")
        cut = last_round
    if "paused_at" in record:
        bound = min(cut, record["paused_at"])
        pulse = next((p for p in reversed(pulses) if p[0] < bound), None)
        require(pulse is not None, "missing source pulse before cut")
        record["before_cut"] = {
            "time_ns": pulse[0],
            "writes": pulse[2],
            "echoes": pulse[3],
        }
    events = [p for p in pulses if p[0] >= start and p[0] - p[1] - 5000000 <= end]
    require(events, "no pulse samples during save")
    record["pause_ms"] = max(p[1] for p in events) / 1e6
    record["late"] = [[p[0], p[1]] for p in events if p[1] > 20000000]
    if "arm_ms" in record:
        record["arm_stall_ms"] = (
            max(
                (
                    p[1]
                    for p in events
                    if tracking <= p[0] and p[0] - p[1] - 5000000 <= armed
                ),
                default=0,
            )
            / 1e6
        )
        record["tracking_ms"] = (cut - tracking) / 1e6
        record["tracking_end_ns"] = cut

    # Retain the two endpoints of each rate calculation for independent
    # checks of the interval and counter deltas in the JSON lines.
    record["work_samples"] = {}

    def work_rate(name, lo, hi):
        sample = [p for p in pulses if lo <= p[0] <= hi]
        if len(sample) < 2:
            return None
        a, b = sample[0], sample[-1]
        record["work_samples"][name] = [a, b]
        units = (b[2] - a[2]) / 256 if rate else b[3] - a[3]
        return units * 1e9 / (b[0] - a[0])

    before = start - 500000000
    record["baseline_pause_ms"] = (
        max((p[1] for p in pulses if before <= p[0] < start), default=0) / 1e6
    )
    record["work_before"] = work_rate("before", before, start)
    record["work_during"] = work_rate("during", tracking, cut)
    if "protect_ms" in record:
        record["work_first"] = work_rate("first", tracking, armed)
        record["work_rounds"] = work_rate("rounds", armed, cut)
    if record["work_before"] and record["work_during"] is not None:
        record["work_fraction"] = record["work_during"] / record["work_before"]
    return record


def measure(guest, image, precopy, stage=None, extra=(), resume=True, split=True):
    if stage:
        extra = [*extra, f"-precopy-staging-dir={stage}"]
    cmd = guest.checkpoint_cmd(image, precopy, resume, split, extra)
    # Take the last 0.5 s of pulses for a within-guest baseline.
    pos = max(0, guest.output.stat().st_size - 16000)
    boot_pos, err_pos = guest.boot.stat().st_size, guest.err.stat().st_size
    before = proc_stats(guest.pid)
    before_groups = guest.group_usage()
    peak = {
        "cgroup": before_groups["memory"],
        "sandbox": before["app_bytes"] + before["anon"],
        "rss": before["rss"],
        "driver": 0,
        "disk": 0,
        "stub_maps": 0,
    }
    done = threading.Event()

    def sample(pid):
        while not done.is_set():
            stats = proc_stats(guest.pid, maps=guest.run.sample_maps)
            if guest.groups:
                peak["cgroup"] = max(peak["cgroup"], guest.group_usage()["memory"])
            peak["rss"] = max(peak["rss"], stats["rss"])
            peak["sandbox"] = max(peak["sandbox"], stats["app_bytes"] + stats["anon"])
            peak["stub_maps"] = max(peak["stub_maps"], stats["stub_maps"])
            try:
                status = Path(f"/proc/{pid}/status").read_text()
                if m := re.search(r"VmHWM:\s+(\d+)", status):
                    peak["driver"] = max(peak["driver"], int(m[1]) * 1024)
            except (FileNotFoundError, ProcessLookupError):
                pass
            peak["disk"] = max(peak["disk"], disk_usage(image, pid, stage))
            done.wait(0.025)

    start = time.time_ns()
    proc = guest.launch(cmd)
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        monitor = pool.submit(sample, proc.pid)
        try:
            usage = wait_driver(proc, guest.run.watchdog)
            end = time.time_ns()
        finally:
            done.set()
        # Propagate sampling errors instead of recording incomplete peaks.
        monitor.result()
    after = proc_stats(guest.pid)
    after_groups = guest.group_usage()
    # Include the first pulse after the RPC, even if a pause spanned the
    # end of the command. A stall inside printf also delays the next pulse.
    until = time.monotonic() + 2
    while True:
        app = read_at(guest.output, pos)
        rows = [
            tuple(map(int, row.split()[1:]))
            for row in app.split("\n")[:-1]
            if row.startswith("P ") and len(row.split()) == 5
        ]
        pulses = [
            (t, max(late, t - a[0] - 5000000), writes, echoes)
            for a, (t, late, writes, echoes) in itertools.pairwise(rows)
        ]
        post = [p for p in pulses if p[0] >= end]
        if not resume or time.monotonic() >= until:
            break
        # After an abort, require the writer and the original TCP stream
        # to make progress before the next attempt.
        if post and (
            not proc.returncode
            or (
                post[-1][3] > post[0][3]
                and (not guest.run.rate or post[-1][2] > post[0][2])
            )
        ):
            break
        time.sleep(0.01)
    err = read_at(guest.err, err_pos)
    boot = read_at(guest.boot, boot_pos)
    if "ERROR " in app or "MISMATCH" in app:
        raise RuntimeError(app[-1500:])
    if proc.returncode and not any(
        tag in err for tag in ("did not converge", "exceeds cut limit", "timed out")
    ):
        raise RuntimeError(
            f"checkpoint exited {proc.returncode}: {err[-1200:]}\n{boot[-1000:]}"
        )
    r = parse_checkpoint(err, boot, start, end, pulses, guest.run.rate)
    if guest.groups:
        r.update(
            cgroup_peak=peak["cgroup"],
            cgroup_cpu_s=(after_groups["cpu_usec"] - before_groups["cpu_usec"]) / 1e6,
            throttled_ms=(
                after_groups["throttled_usec"] - before_groups["throttled_usec"]
            )
            / 1e3,
        )
    r.update(
        start_ns=start,
        end_ns=end,
        ms=(end - start) / 1e6,
        ok=proc.returncode == 0,
        cpu_in_s=max(0, after["cpu"] - before["cpu"]),
        cpu_out_s=usage.ru_utime + usage.ru_stime,
        sandbox_peak=peak["sandbox"],
        rss_peak=peak["rss"],
        driver_peak=peak["driver"],
        wait4_peak=usage.ru_maxrss * 1024,
        stub_maps_peak=peak["stub_maps"],
        disk_peak=max(peak["disk"], disk_usage(image)),
    )
    if not r["ok"]:
        r["error"] = err.strip().splitlines()[-1][-400:]
        require(not (image / "checkpoint.img").exists(), "partial checkpoint published")
    else:
        require("before_cut" in r, "missing sandbox pause boundary")
        require(not precopy or "cut_ns" in r, "missing pre-copy cut boundary")
        if not resume:
            require(exited(guest.pid), "source still running after terminating save")
            r["source_exited"] = True
        sizes = {
            str(f.relative_to(image)): f.stat().st_size
            for f in image.rglob("*")
            if f.is_file()
        }
        r["image_sizes"] = sizes
        if not precopy:
            r["copied_bytes"] = sizes["pages.img"]
            # The large random arena is the largest memory file here.
            # The scan reports exactly how many of its bytes were queued.
            if "known" in r and "new" in r:
                r["private_bytes"] = sizes["pages.img"] - r["known"] - r["new"]
                require(r["private_bytes"] >= 0, "inconsistent application page count")
        elif "packed_bytes" not in r:
            raise RuntimeError("missing pre-copy log")
        r["copied_bytes"] += sizes.get("rootfs/pages.img", 0)
    if resume:
        require(post, "app did not resume after checkpoint")
        if not r["ok"]:
            require(post[-1][3] > post[0][3], "TCP did not progress after abort")
            if guest.run.rate:
                require(post[-1][2] > post[0][2], "writer did not progress after abort")
            r["abort_progress_ms"] = (post[-1][0] - end) / 1e6
    return r


def restore(run, image, label="restored", probe=False, before_cut=None):
    with Guest(run, label) as guest:
        t = time.monotonic()
        guest.start(image)
        elapsed = (time.monotonic() - t) * 1e3
        result = {"return_ms": elapsed}
        if probe:
            retry = run.tmp / "retry"
            args = guest.checkpoint_cmd(retry)
            before = guest.err.stat().st_size
            proc = guest.launch(args)
            status = proc.wait(timeout=90)
            msg = read_at(guest.err, before)
            result["refused_background"] = bool(status and "busy" in msg.lower())
            if status:
                require(result["refused_background"], msg[-1000:])
                guest.call("wait", "-restore")
                require(
                    guest.launch(args).wait(timeout=90) == 0, read_at(guest.err)[-1000:]
                )
            result["retry"] = restore(run, retry, "reloaded", before_cut=before_cut)
            shutil.rmtree(retry)
        # The checker reads every page and can fault holes back in. Measure
        # the idle restored footprint before asking it to touch any pages.
        if not run.rate:
            guest.call("wait", "-restore")
            result["loaded"] = proc_stats(guest.pid, maps=True)
        result.update(guest.verify(restored=bool(run.rate)))
        if before_cut is not None:
            check_freshness(result, before_cut)
        result["after_load"] = proc_stats(guest.pid, maps=True)
        return result


def write_row(out, r):
    out.write(json.dumps(r, separators=(",", ":")) + "\n")
    out.flush()
    print(
        r["mode"],
        r["size"],
        r["rate"],
        r["iteration"],
        r["ok"],
        f"pause {r['pause_ms']:.2f} ms total {r['ms']:.1f} ms",
        f"work {r.get('work_fraction', 0):.3f}",
        r.get("error", ""),
        flush=True,
    )


def exercise(run, options, out):
    arm = options.mode != "control" and not options.control
    with (
        Guest(run, "source") as guest,
        tempfile.TemporaryDirectory(dir=options.image_dir or run.tmp) as images,
    ):
        guest.start()
        io_uring = (
            int(guest.wait_for("IOURING").split()[1]) if run.mode == "exact" else None
        )
        if options.iouring:
            require(io_uring == 0, "io_uring not enabled")
        time.sleep(0.55)
        start = time.monotonic()
        image = Path(images) / "image"
        for i in range(options.count):
            if options.interval:
                time.sleep(max(0, start + i * options.interval - time.monotonic()))
            if image.exists():
                shutil.rmtree(image)
            # Do not include the previous restore, or its page checker, in
            # the baseline work interval of a timed sample.
            if i and not options.interval and options.mode in ("rate", "control"):
                time.sleep(0.55)
            stats = proc_stats(guest.pid, maps=True)
            if guest.groups:
                stats["cgroup_bytes"] = guest.group_usage()["memory"]
            if options.mode == "soak":
                stats.update(guest.soak_stats())
            extra = ["-direct"] if options.direct else []
            extra.extend(options.extra)
            with guest.saving():
                r = measure(
                    guest,
                    image,
                    arm,
                    options.stage if arm else None,
                    extra,
                    resume=not options.exit,
                    split=not options.no_split,
                )
            r.update(
                mode=options.mode,
                size=run.size,
                rate=run.rate,
                iteration=i + 1,
                source=stats,
                version=options.version,
                precopy=arm,
                io_uring=io_uring,
                direct=options.direct,
                split=not options.no_split,
                resume=not options.exit,
                driver_cpus=run.driver_cpus,
                sandbox_cpus=run.sandbox_cpus,
                cpus=run.cpus,
                stage=str(options.stage or "default"),
                extra=options.extra,
            )
            if r["ok"] and options.mode != "soak":
                r["restore"] = restore(
                    run,
                    image,
                    probe=options.probe and i == 0,
                    before_cut=r["before_cut"],
                )
            if options.mode in ("exact", "soak"):
                require(r["ok"], r.get("error"))
            write_row(out, r)
            reap()
        if options.interval:
            time.sleep(
                max(0, start + options.interval * options.count - time.monotonic())
            )
        if not options.exit:
            if options.mode == "soak":
                print(
                    "end of soak",
                    json.dumps(proc_stats(guest.pid, maps=True) | guest.soak_stats()),
                    flush=True,
                )
            print("source verified", guest.verify(), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("workload", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--work-dir", type=Path, required=True)
    parser.add_argument("--image-dir", type=Path)
    parser.add_argument("--driver-cpus", default="")
    parser.add_argument("--sandbox-cpus", default="")
    parser.add_argument(
        "--cgroup-root",
        type=Path,
        help="writable cgroup v2 parent with CPU and memory controllers enabled",
    )
    parser.add_argument(
        "--mode", choices=["rate", "control", "exact", "zeros", "soak"], default="rate"
    )
    parser.add_argument("--sizes", type=int, nargs="+", default=[256])
    parser.add_argument("--rates", type=int, nargs="+", default=[8])
    parser.add_argument("--count", type=int, default=1)
    parser.add_argument("--interval", type=float, default=0)
    parser.add_argument(
        "--watchdog", type=float, default=180, help="driver timeout in seconds"
    )
    parser.add_argument("--cpus", type=int, default=3)
    parser.add_argument("--probe", action="store_true")
    parser.add_argument("--iouring", action="store_true")
    parser.add_argument("--stage", type=Path)
    parser.add_argument("--sample-maps", action="store_true")
    parser.add_argument("--control", action="store_true")
    parser.add_argument("--direct", action="store_true")
    parser.add_argument("--exit", action="store_true")
    parser.add_argument("--no-split", action="store_true")
    parser.add_argument("--extra", action="append", default=[])
    opts = parser.parse_args()
    require(opts.watchdog > 0, "watchdog must be positive")
    require(
        os.getpid() == 1 and os.geteuid() == 0,
        "run in private mount, PID and network namespaces as documented in PRECOPY.md",
    )
    require(
        not opts.exit or opts.count == 1, "one save per source without -leave-running"
    )
    os.environ["TZ"] = "UTC"
    subprocess.run(["ip", "link", "set", "dev", "lo", "up"], check=True)
    libs = dependencies(opts.workload.resolve())
    opts.version = subprocess.check_output(
        [opts.binary, "--version"], text=True
    ).splitlines()[0]
    opts.work_dir.mkdir(parents=True, exist_ok=True)
    if opts.stage:
        opts.stage = opts.stage.resolve()
    if opts.image_dir:
        opts.image_dir = opts.image_dir.resolve()
        opts.image_dir.mkdir(parents=True, exist_ok=True)
    opts.output.parent.mkdir(parents=True, exist_ok=True)
    with opts.output.open("a") as out:
        for size in opts.sizes:
            for rate in opts.rates:
                with tempfile.TemporaryDirectory(dir=opts.work_dir.resolve()) as tmp:
                    mode = opts.mode if opts.mode in ("exact", "zeros") else "rate"
                    run = Run(
                        opts.binary.resolve(),
                        opts.workload.resolve(),
                        libs,
                        Path(tmp),
                        mode,
                        size,
                        rate,
                        opts.cpus,
                        opts.sample_maps,
                        opts.driver_cpus,
                        opts.iouring,
                        opts.cgroup_root,
                        opts.sandbox_cpus,
                        opts.watchdog,
                    )
                    exercise(run, opts, out)


if __name__ == "__main__":
    main()
