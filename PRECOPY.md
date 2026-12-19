# Short-pause checkpoints on systrap

`runsc checkpoint -precopy` stages application memory while the sandbox runs.
It bounds the application data copied with tasks stopped. The kernel object
graph, private memory files and split filesystem checkpoints still have to
be saved while paused. A large writable overlay can dominate the pause.

This is an opt-in local checkpoint feature against
`ab42d66e60901d92ebf751f80ec3134f93504e05`. The design follows the
[write tracking and metadata-only parts of RFC 18322](https://github.com/gvisor/gvisor/issues/18322).
Related work includes [AKernel's tracking change](https://github.com/akernel-dev/gvisor/pull/24).
This independent implementation uses a live log. It produces a self-contained
checkpoint with the existing file names, page order, metadata and version
checks. It requires the same release on restore.

## Results at a glance

### Verified on the delivered code

The test runtime reports `b9864fb3b5dd`. The tests verified all 200
exactness images and four retries after background page loading. Across
the primary restores, the checker found zero mismatches in 32,768,000
pages. All 25 recovery checks and all 13 omitted-mark tests passed.
See [correctness](#exactness-and-recovery-results) and the
[writer inventory](#writer-audit-and-negative-tests).

**The performance targets remain unconfirmed on the delivered revision.**
The host has EBS storage and no local SSD. The full measurements and
30-minute soak were completed on earlier revisions. The latest changes
bind the driver to one connection, guard the staging workspace, merge
compatible PMAs inside each VMA and trim unplanned ends of dirty runs.
They also stop tracking immediately after a local file rejection and
recheck the sandbox process before changing a lifecycle CPU limit.

### Earlier three-vCPU results

Each entry shows **restored images out of 30 · p99 pause · work rate**
for pre-copy on `01b05cb60b1e`. With 30 samples, p99 equals the maximum.
The work rate is weighted by tracking duration. At 100 and 200 MiB/s
the earlier harness included cleanup time on round-limit aborts.
These trials used three cores, tmpfs staging and ext4 on EBS.

| MiB/s | 256 MiB | 1 GiB | 4 GiB |
| --- | --- | --- | --- |
| 0 | 30/30 · 38.1 ms · 99.7% | 30/30 · 14.3 ms · 99.7% | 30/30 · 26.5 ms · 99.7% |
| 10 | 30/30 · 15.8 ms · 99.9% | 30/30 · 16.1 ms · 99.9% | 30/30 · 17.9 ms · 99.9% |
| 50 | 30/30 · 14.9 ms · 94.2% | 30/30 · 20.1 ms · 95.7% | 30/30 · 16.0 ms · 95.8% |
| 100 | 29/30 · 27.2 ms · 88.3% | 15/30 · 19.1 ms · 92.2% | 27/30 · 18.8 ms · 79.9% |
| 200 | 21/30 · 23.0 ms · 61.3% | 30/30 · 29.1 ms · 57.3% | 19/30 · 17.2 ms · 61.9% |

At 50 MiB/s the following medians show both the application pause and
the full time until a checkpoint command returned. Below 90% counts
individual pre-copy attempts below the work target.

| App MiB | Base pause ms | Pre-copy pause ms | Base total s | Pre-copy total s | Restored | Live work | Below 90% |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 133.2 | 10.8 | 0.14 | 1.68 | 30/30 | 94.17% | 8/30 |
| 1024 | 562.3 | 12.1 | 0.58 | 8.82 | 30/30 | 95.73% | 4/30 |
| 4096 | 10,208.5 | 11.0 | 10.22 | 36.94 | 30/30 | 95.83% | 4/30 |

### Later timing subset

The following subset and the Go, huge-page and feature-disabled workload
experiments used `891505a84711`. The subset uses CPUs 0–2, a three-CPU
quota, ext4 output on EBS and tmpfs staging.

All 540 images in the 256 MiB series and 4 GiB at 50 MiB/s restored
and passed the ledger and TCP checks. The 256 MiB series includes
150 ordinary saves on the patched runtime.
At 50 MiB/s their median pause was 162.87 ms compared with 139.55 ms
on the base. The modes ran in consecutive groups. This comparison alone cannot
establish whether the code caused the difference.

At 4 GiB and 50 MiB/s on `891505a84711`, three of 30 individual attempts
fell below 90% of normal work even though the time-weighted rate was 95.5%.
The largest observed pause was 42.4 ms. The median command took 36.76 s,
including packing and sync. See [Reading the numbers](#reading-the-numbers)
for column definitions.

| MiB | MiB/s | Save | OK / abort | p50 | p95 | p99 | Max | Arm max | FS | FS share | Total s | Work |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | Ordinary | 30 / 0 | 154.4 | 175.9 | 185.9 | 185.9 | – | 3.24 | 2.254% | 0.17 | – |
| 256 | 0 | Pre | 30 / 0 | 7.8 | 15.7 | 20.1 | 20.1 | 15.7 | 0.86 | 10.063% | 1.54 | 99.7% |
| 256 | 10 | Ordinary | 30 / 0 | 161.8 | 186.6 | 229.7 | 229.7 | – | 2.24 | 1.483% | 0.18 | – |
| 256 | 10 | Pre | 30 / 0 | 9.4 | 17.3 | 17.6 | 17.6 | 8.3 | 0.55 | 6.373% | 1.59 | 99.6% |
| 256 | 50 | Ordinary | 30 / 0 | 139.5 | 172.1 | 185.8 | 185.8 | – | 0.94 | 0.653% | 0.15 | – |
| 256 | 50 | Pre | 30 / 0 | 9.4 | 18.5 | 20.1 | 20.1 | 5.6 | 0.54 | 5.096% | 1.61 | 94.9% |
| 256 | 100 | Ordinary | 30 / 0 | 170.9 | 207.3 | 217.5 | 217.5 | – | 3.00 | 1.764% | 0.19 | – |
| 256 | 100 | Pre | 30 / 0 | 12.9 | 20.7 | 26.4 | 26.4 | 10.6 | 1.06 | 9.470% | 1.74 | 58.5% |
| 256 | 200 | Ordinary | 30 / 0 | 173.0 | 191.1 | 217.8 | 217.8 | – | 1.89 | 1.079% | 0.19 | – |
| 256 | 200 | Pre | 30 / 0 | 12.2 | 24.5 | 26.3 | 26.3 | 8.2 | 0.60 | 5.207% | 1.84 | 39.2% |
| 4096 | 50 | Ordinary | 30 / 0 | 13987.6 | 16002.5 | 16291.6 | 16291.6 | – | 1.80 | 0.012% | 14.00 | – |
| 4096 | 50 | Pre | 30 / 0 | 11.0 | 31.5 | 42.4 | 42.4 | 17.1 | 0.56 | 4.839% | 36.76 | 95.5% |

| MiB | MiB/s | Save | Copied MiB | Final MiB | CPU in s | CPU out s | Sandbox MiB | Cgroup MiB | Driver MiB | Disk MiB |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | Ordinary | 256.7 | – | 0.20 | 0.01 | 272.1 | 538.6 | 12.0 | 256.8 |
| 256 | 0 | Pre | 513.8 | 0.1 | 0.26 | 0.50 | 270.3 | 277.3 | 13.3 | 258.8 |
| 256 | 10 | Ordinary | 256.7 | – | 0.21 | 0.01 | 271.9 | 542.6 | 12.0 | 256.8 |
| 256 | 10 | Pre | 543.8 | 4.4 | 0.57 | 0.55 | 273.7 | 280.6 | 13.7 | 266.0 |
| 256 | 50 | Ordinary | 256.7 | – | 0.19 | 0.01 | 270.8 | 542.1 | 11.7 | 256.8 |
| 256 | 50 | Pre | 673.6 | 9.5 | 0.83 | 0.57 | 272.0 | 279.4 | 13.7 | 258.0 |
| 256 | 100 | Ordinary | 256.7 | – | 0.21 | 0.01 | 271.7 | 543.0 | 11.8 | 256.8 |
| 256 | 100 | Pre | 686.3 | 9.1 | 1.04 | 0.65 | 272.7 | 280.1 | 13.8 | 259.0 |
| 256 | 200 | Ordinary | 256.7 | – | 0.23 | 0.01 | 272.4 | 543.5 | 11.9 | 256.8 |
| 256 | 200 | Pre | 777.3 | 10.5 | 1.34 | 0.75 | 270.7 | 278.3 | 14.2 | 262.0 |
| 4096 | 50 | Ordinary | 4104.2 | – | 3.50 | 0.01 | 4119.7 | 8365.9 | 11.8 | 4104.3 |
| 4096 | 50 | Pre | 10181.4 | 12.3 | 14.83 | 8.47 | 4121.9 | 4150.3 | 17.0 | 4114.6 |

| MiB | MiB/s | Tracking s | Start RPC ms | Longest batch ms | First pass s | Rounds | Private KiB | FS pages KiB | Below 90% |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | 0.22 | 0.5 | 7.8 | 0.21 | 1 | 0.0 | 0 | 0 / 30 |
| 256 | 10 | 0.25 | 0.5 | 5.1 | 0.23 | 1 | 0.0 | 0 | 0 / 30 |
| 256 | 50 | 0.31 | 0.5 | 7.2 | 0.21 | 3 | 0.0 | 0 | 5 / 30 |
| 256 | 100 | 0.38 | 0.9 | 12.6 | 0.25 | 3 | 0.0 | 0 | 30 / 30 |
| 256 | 200 | 0.45 | 0.6 | 11.7 | 0.27 | 3.5 | 0.0 | 0 | 30 / 30 |
| 4096 | 50 | 4.56 | 0.5 | 18.3 | 3.40 | 6 | 0.0 | 0 | 3 / 30 |

### Test coverage and historical comparisons

The full timing matrix, repeated-save, mapping churn, zero-page and
default-staging comparisons use the earlier `01b05cb60b1e` implementation.
They precede changes to packet-ring draining, PMA rearming and syncing
the stage and plan.

* [Correctness](#exactness-and-recovery-results) passed 200 repeated
  exactness restores, four retries after busy background loads and
  25 recovery checks. Removing each of the [13 marks](#writer-audit-and-negative-tests)
  triggered its corresponding test. The earlier
  [30-minute test](#repeated-saves-and-mapping-churn)
  completed 180 saves with stable application memory and open file counts.
* The earlier [timed saves](#timed-saves) included the 5 ms pulse during tracking
  and packing. At 4 GiB and 50 MiB/s the median pause dropped from
  18.13 s to 11.4 ms. Median command time increased from 18.14 to
  37.01 s. All 445 images restored. The five high-rate aborts left
  the source running.
* **Throughput depends on the workload and host.** Two low-rate cells
  missed the 90% target with a three-CPU quota and six eligible hardware
  threads. The [three-vCPU comparison](#three-vcpu-comparison) met it
  at every tested rate up to 50 MiB/s on aggregate. Some individual
  attempts fell below it. On that placement, 411 pre-copy images
  restored and 39 high-rate saves stopped at the round limit.
* **Storage matters.** The machine had EBS and no local SSD. The timing
  tables use a separate tmpfs staging directory. Both 4 GiB tests
  with [default staging on the image volume](#default-staging-on-the-image-volume)
  ran out of time. Budget for staging and [committed zeros](#cost-of-keeping-committed-zeros).
* See [ordinary saves](#ordinary-checkpoint-with-pre-copy-disabled)
  for the feature-disabled comparisons, [huge pages](#huge-page-cost)
  for the tracking window tradeoff and
  [assumptions](#assumptions-and-differences-from-the-code-map) for
  the limits of these results.

## Build and use

To apply the series, extract it outside the repository and use a clean
checkout of the exact base. The fourth patch adds this report. Set
`archive` to the absolute path of the patch archive.

```sh
series=$(mktemp -d)
tar -xzf "$archive" -C "$series"
(cd "$series" && sha256sum --check SHA256SUMS)
test "$(git rev-parse HEAD)" = "ab42d66e60901d92ebf751f80ec3134f93504e05" &&
    git am "$series"/patches/*.patch
```

Use the repository's Bazel wrapper. These examples assume the repository
root, Linux, Bash and local Bazel 9.3.3. Set `DOCKER_BUILD=false` only for
a local toolchain. Keep the whole release together. Use an empty output
directory for each build.

```sh
export DOCKER_BUILD=false
out=$(mktemp -d)
make build TARGETS='//:release //test/precopy:workload'
make RUNTIME_DIR="$out/runtime" "$out/runtime/runsc"
runtime="$out/runtime/runsc"
workload=$(realpath bazel-bin/test/precopy/workload)
```

For a running sandbox with a container named `worker`, pass the usual
global runtime flags on all commands. Here `worker` is the container name
recorded in the OCI spec. Use the actual name and ID of your sandbox.

```sh
"$runtime" --platform=systrap checkpoint -precopy -leave-running \
    -image-path "$image" -fs-checkpoint-paths rootfs/=worker:/ "$id"
"$runtime" --platform=systrap --cpu-num-from-quota restore \
    -bundle "$bundle" -image-path "$image" -pid-file "$pidfile" \
    -background -detach "$new_id"
```

| Checkpoint flag | Default | Meaning |
| --- | --- | --- |
| `-precopy` | false | Enable live staging. |
| `-precopy-staging-dir` | `<image-path>.precopy` | Directory for an anonymous sparse staging file. Must be outside the image. |
| `-precopy-final-bytes` | 33554432 | Finish the live rounds when a collected set fits in this many bytes. |
| `-precopy-cut-limit` | 134217728 | Fail the cut if the final set exceeds this many bytes. |
| `-precopy-max-rounds` | 10 | Maximum incremental collections after the first pass. |
| `-precopy-timeout` | 60s | Budget for setup, staging, the cut, packing and syncing before publication. |
| `-precopy-lease` | 10s | Expire tracking when the driver stops making progress. |

The byte options take integer byte counts. Duration options take Go
durations. The timeout is checked between operations, including copy chunks.
A blocked host I/O operation or an in-flight synchronous RPC can outlast
the budget. The cut limit applies to the rounded application write set.
Neither limit bounds time spent inside a single host syscall, a save hook,
the filesystem checkpoint or scheduler delays.

Compression must be `none`. The checkpoint gofer, host networking, GPU and
TPU proxies, other platforms, pending background page loads and live pins
are unsupported. The controller checks the actual platform even when the
CLI selects it automatically. After a background restore, wait for
`runsc wait -restore` before retrying a busy checkpoint. A pin acquired
during tracking invalidates the session. With `-leave-running` a failure
before publication leaves the application running, subject to the ordinary
runtime's handling of fatal resume or CPU-limit errors. Without it, a cut
ends the sandbox even if the cut fails. A failure before the cut leaves it
running in either mode.

When runsc applies a lifecycle CPU policy, serialize the checkpoint with
resource updates and cgroup replacement until the command exits. The
driver rechecks PID liveness before changing limits. If runsc recorded
a nonzero process identity using `pidfs`, it also checks that identity.
Without it, a reused PID can pass this check. Neither check detects a
quota change on a running sandbox.

Use a trusted local directory and a dedicated image path. The driver
requires sparse files, `O_TMPFILE`, hole punching, directory locks and
`renameat2` with `RENAME_NOREPLACE` and `RENAME_EXCHANGE`. The parent
of the image directory must be writable. The directory can be empty or
contain the previous complete layout for the
same bundle prefixes. Unrelated entries are rejected. Publication swaps
directories, so open the path again to read the new image. Do not mount
the image path itself as a separate filesystem. Keep enough free space for
the previous image, the new image and temporary allocation overhead.
Use the directory exclusively until the command exits. A competing
ordinary save does not take the pre-copy lock. The driver rechecks the
original directory identity and rejects an empty destination that
becomes populated. These checks cannot serialize external writers.

## What happens during a save

1. The Sentry checks eligibility and refreshes committed-page accounting
   while tasks run. It starts a leased log and returns the application
   file and allocated ranges. The driver checks for an anonymous regular
   read-write descriptor that supports `F_GET_SEALS`. It reopens the
   file read-only and closes the writable one. During the first pass it
   asks the Sentry to protect successive 128 MiB regions in file order
   before it copies them. It skips holes using `SEEK_DATA` and `SEEK_HOLE`. The log
   covers the still-writable suffix as pending first copy and records
   new allocations there too. A collection or cut cannot start until
   protection has reached the end of the initial file.
2. The log is a sparse bitmap of 64 KiB file windows. A collection swaps
   logs under a lock, then rearms every registered memory manager. It flags
   the tracked PMAs under `activeMu` and revokes potentially writable
   mappings in batches of at most 64 MiB. It releases the lock between
   batches. Each copy waits for revocation of its entire range. The
   returned set covers access through old writable mappings. A new write grant
   records its window in the new log. Sentry copies that take the PMA path
   hold `activeMu` until they finish. Rearming coalesces compatible
   private and shared writable PMAs within one VMA. It keeps copy-on-write
   boundaries because masked permissions can hide a read-only VMA.
3. Each round reports the current file size and both written and freed
   ranges. Freed windows also appear in the write set. The driver rereads
   them because an allocation can reuse the same offset. It punches zero
   runs in staging to preserve holes. It renews the lease during a long
   copy only as the copy advances. The driver uses the original control
   connection for all requests. Reuse of a socket name cannot redirect
   them to another sandbox. A session ID distinguishes successive saves
   on the same sandbox. The save lock excludes other saves even if the lease
   expires partway through revoking mappings.
4. The ordinary checkpoint RPC owns the entire pause, the lifecycle CPU
   raise and the cut. It takes ownership of the lease. The final collection
   runs after tasks and time stop. Pausing the root network stack alone
   does not stop all packet-ring writers. The cut gates new deliveries
   to application-memory rings and drains in-flight packets before
   saving either the ring state or its pages. It reopens delivery after
   both saves return, including on error. The application metadata
   uses known commits and `SEEK_DATA`. It keeps committed zero
   pages even when `-exclude-committed-zero-pages` is set. The pages writer
   identifies the application file by device and inode, reserves its output
   offsets and writes private files at their normal offsets. It includes
   the VDSO parameter page unconditionally and checks the cut limit on
   all dirty windows. It only stages each dirty run from its first
   planned page through its last and writes an anonymous plan. It never calls back to
   the driver. The Sentry uses its existing seccomp policy.
5. The Sentry receives write-only handles for the temporary files. After
   the RPC the driver calls `fdatasync` on both files before trusting the
   staged bytes. It validates the plan, packs application pages and
   punches consumed ranges as it goes. `-direct` applies to the pages
   file. The driver syncs image files and directories and publishes the
   complete tree by directory exchange. Packing and publication errors
   return to the CLI independently of the Sentry's resume work. The next
   attempt removes known files left in the locked sibling workspace by a
   killed driver. Anonymous files disappear when their last FD closes.

The staging file is private to the save. The sibling workspace holds the
pending image and plan even when staging is on another filesystem. Keep
the sibling workspace private to the runtime user. Only consume the image
directory after a successful CLI exit. `runsc wait -checkpoint`,
`runsc wait -fscheckpoint` and `/proc/gvisor/checkpoint` can report the
sandbox result before the driver finishes packing.

A retry removes incomplete files under `pending`. Just before exchange,
the driver renames that directory to `publishing`. A failure syncing
the two parent directories after exchange triggers a reverse exchange
and another sync of both directories. If recovery also fails, or the
driver dies during publication, a later attempt refuses to remove
`publishing`. Inspect both copies and move the one in the workspace
to a safe location before retrying. The published name can already
refer to the complete new image if the process died after the swap.

## Running the tests

The tracking, cut and driver tests live in their respective Go packages.
For the ordinary container tests select the platforms available on the
host. Run the named systrap tests even on a host without KVM.

```sh
units=(
    //pkg/sentry/pgalloc:pgalloc_test
    //pkg/sentry/mm:mm_test
    //pkg/sentry/fsutil:fsutil_test
    //pkg/sentry/fsimpl/tmpfs:tmpfs_test
    //pkg/sentry/fsimpl/gofer:gofer_test
    //pkg/sentry/fsimpl/erofs:erofs_test
    //pkg/sentry/fsimpl/iouringfs:iouringfs_test
    //pkg/sentry/kernel:kernel_test
    //pkg/sentry/socket/netstack/packetmmap:packetmmap_test
    //pkg/tcpip/transport/packet:packet_test
    //pkg/sentry/state/stateio:stateio_test
    //pkg/sentry/control:control_test
    //runsc/boot:boot_test
    //runsc/sandbox:sandbox_test
    //runsc/boot/sentryapi:sentryapi_test
)
make test TARGETS="${units[*]} //runsc/cmd:cmd_test //runsc:runsc_deps_test"
filter=$(git diff ab42d66e6090 -- '*_test.go' |
    sed -nE 's/^\+func (Test[[:alnum:]_]+)\(.*/\1/p' | paste -sd'|' -)
for config in race lockdep; do
    make test TARGETS="${units[*]}" \
      BAZEL_OPTIONS="--config=$config --test_filter=\"$filter\" --test_arg=-test.v --nocache_test_results"
done
make test TARGETS=//runsc/container:container_test \
  BAZEL_OPTIONS='--test_arg=--test_platforms=systrap --test_filter="TestCheckpointResume|TestSplitFSCheckpointRestore|TestWaitResume"'
python3 test/precopy/negative.py "$out/negative"
packages=(
    //pkg/tcpip/stack //pkg/tcpip/transport/packet
    //pkg/sentry/{pgalloc,mm,fsutil,kernel,loader,control}
    //pkg/sentry/fsimpl/{tmpfs,gofer,erofs,iouringfs}
    //pkg/sentry/socket/netstack/packetmmap
    //pkg/sentry/state/{stateio,checkpointfiles}
    //pkg/sentry/control/controlapi
    //runsc/{boot,boot/sentryapi,sandbox,cmd}
)
nogo=()
for pkg in "${packages[@]}"; do
    nogo+=("$pkg:${pkg##*/}_nogo")
done
make test TARGETS="${nogo[*]}"
make lint
make lint-cc
```

The Go static checks passed on 20 targets. The ordinary unit suite
passed on all 15 test targets. All 52 new Go tests
passed with the race detector and separately with lock validation.
Two race runs timed out in `systrap.newSubprocess` while
`startTestLoader` was initializing the platform for
`TestPrecopyCollectExcludesSave`. Neither reached the call to start
tracking. The affected binary passed on CPUs 3 and 7. All 15 race
targets then passed with those CPUs and `GOMAXPROCS=2`. The cause of
the startup stall remains unconfirmed. To repeat this check, choose
two available CPUs and run the following after defining `units` and
`filter` above.

```sh
make test TARGETS="${units[*]}" \
  BAZEL_OPTIONS="--config=race --run_under=\"/usr/bin/taskset -c 3,7\" --test_env=GOMAXPROCS=2 --test_filter=\"^($filter)\" --test_arg=-test.v --test_arg=-test.timeout=25s --nocache_test_results"
```

An earlier race run stalled in the test platform's ptrace helper
when cloning a subprocess. With the race detector, the unchanged
`TestPinnedPagesCopiedOnFork` also timed out
in that helper at `GOMAXPROCS` 1, 2 and 3. This happened on both the
base and patched revisions. The new tracking tests give the parent
and child recording address spaces. The live tests use the actual
systrap platform. The race selection excludes the unrelated ptrace
tests. To reproduce the host-specific timeout in a base checkout, run

```sh
make build TARGETS=//pkg/sentry/mm:mm_test BAZEL_OPTIONS=--config=race
for procs in 1 2 3; do
    GOMAXPROCS=$procs bazel-bin/pkg/sentry/mm/mm_test_/mm_test \
      -test.run='^TestPinnedPagesCopiedOnFork$' -test.v -test.timeout=7s
done
```

On this host AppArmor prevented the unprivileged user-namespace setup
in the command and container tests. There was no `/dev/kvm`. I built
the test binaries with Bazel and ran the checkpoint tests with their
runfiles, as root in private namespaces. With `mkfs.erofs` 1.9 on PATH,
the systrap selection passed 7 top-level command tests and 58 top-level
container tests. These included `TestCheckpointResume`,
`TestSplitFSCheckpointRestore`, all four `TestWaitResume` cases and the
EROFS variants. The adjusted TSC subtest skipped because it requires
KVM. This selection does not cover the full multi-platform container
suite.

When replaying the series, one `TestCheckpointStateEngineFlag` run
failed to print an ordinary compressed checkpoint. The statefile
printer reported `error printing state: unreachable` on the wire dump.
The same build passed on retry. The affected subtest passed another
30 times each on the base and the measured release. In 120 further
base runs, the same printer error occurred twice on the graph dump
in that subtest. The cause remains unconfirmed. These tests leave
pre-copy disabled.

The equivalent commands on a host with `mkfs.erofs` installed are

```sh
make build TARGETS='//runsc/cmd:cmd_test //runsc/container:container_test'
run_checkpoint_tests() (
    set -e
    local pkg=$1 selection=$2
    shift 2
    local target runfiles logs
    target=$(realpath "bazel-bin/runsc/$pkg/${pkg}_test_/${pkg}_test")
    runfiles="$target.runfiles"
    logs=$(mktemp -d)
    mkdir "$logs/tmp"
    cd "$runfiles/_main"
    sudo unshare --mount --net --pid --fork --mount-proc --ipc --uts \
      bash -c 'ip link set dev lo up && exec "$@"' checkpoint-tests \
      env RUNTIME="$runfiles/_main/release/runsc" \
      RUNFILES_DIR="$runfiles" TEST_SRCDIR="$runfiles" TEST_WORKSPACE=_main \
      TEST_TMPDIR="$logs/tmp" TEST_UNDECLARED_OUTPUTS_DIR="$logs" \
      "$target" -test.v -test.timeout=20m -test.run="$selection" "$@"
)
run_checkpoint_tests cmd 'TestCheckpointStateEngine|TestStatefile'
run_checkpoint_tests container '^(Test.*(Checkpoint|Restore)|TestWaitResume|TestSaveRestoreExec).*' --test_platforms=systrap
```

For the end-to-end tests use a Linux x86-64 test machine with 4 KiB
pages, `pidfd_open`, Python 3.12 or newer, `ip`, `taskset`, `ldd`,
`strace` with syscall injection and `--seccomp-bpf`, `mount` and `unshare`. Use trusted executables
and scratch storage outside all source trees. These commands run as root
to create nested namespaces, mount small temporary filesystems and run
systrap. The harness requires PID 1 in a new PID namespace and brings up
loopback in its own network namespace. It creates a minimal OCI bundle,
copies in the workload and its libraries, and deletes the test sandboxes.
Each successful image is restored with the release that created it,
except during the soak. Save the JSON lines and stdout separately. Use
fresh output names because `run.py` appends samples. The independent
driver watchdog defaults to 180 seconds. Set `--watchdog` in seconds
for longer tests. A watchdog kill fails the test. The soak requires
all saves to succeed.

```sh
mkdir -p "$out"/{tests,results,images}
run_precopy_test() {
    local binary=$1 label=$2
    shift 2
    sudo unshare --mount --net --pid --fork --mount-proc \
      python3 -B test/precopy/run.py "$binary" "$workload" \
      "$out/results/$label.jsonl" --work-dir "$out/tests" "$@"
}
exact=(--mode exact --sizes 256 1024 --rates 8 --count 50 --probe)
run_precopy_test "$runtime" exact "${exact[@]}"
run_precopy_test "$runtime" ring "${exact[@]}" --iouring
run_precopy_test "$runtime" direct --mode exact --direct --no-split
run_precopy_test "$runtime" exit --mode exact --exit
run_precopy_test "$runtime" abort --mode rate --rates 10 \
  --extra=-precopy-cut-limit=0
for engine in wire graph; do
    run_precopy_test "$runtime" "$engine" --mode exact --iouring \
      --extra="-state-engine=$engine"
done
sudo unshare --mount --net --pid --fork --mount-proc \
  python3 -B test/precopy/failures.py "$runtime" "$workload" \
  "$out/results/failures.jsonl" --work-dir "$out/tests"
```

For comparisons, build the complete release at the base revision in a
separate checkout and set `base_runtime` to its `runsc`. Set `image_dir`
and `stage_dir` to writable test directories on the desired filesystems.
The commands below use CPU IDs from the measurement host. Change the
affinity masks to match your host. The optional `--cgroup-root` must be
a writable cgroup v2 parent with the CPU and memory controllers already
enabled. The harness creates two temporary leaf groups per guest, moves
only its own test processes and removes the leaves on exit. It does not
reconfigure the parent. Omit `--cgroup-root` and `--sandbox-cpus` to use
the first three CPUs in the caller's affinity mask without creating
cgroups. Omit `--stage` to put staging next to the image.

For the reported exactness runs, add the `smt` options defined below to
each `run_precopy_test` call above. The direct I/O runs also use
`--stage "$stage_dir" --image-dir "$image_dir"` for tmpfs staging
and ext4 output.

```sh
quota=(--cgroup-root /sys/fs/cgroup --sandbox-cpus 0-2 --driver-cpus 3,7)
smt=(--cgroup-root /sys/fs/cgroup --sandbox-cpus 0-2,4-6 --driver-cpus 3,7)
run_precopy_test "$runtime" soak --mode soak --sizes 1024 --rates 10 \
  --count 180 --interval 10 "${quota[@]}"
churn=(--mode exact --sizes 1024 --rates 8 --count 24 --interval 10 "${smt[@]}")
run_precopy_test "$base_runtime" churn-base "${churn[@]}" --control
run_precopy_test "$runtime" churn-off "${churn[@]}" --control
run_precopy_test "$runtime" churn-pre "${churn[@]}"
run_precopy_test "$runtime" direct-split --mode exact --sizes 1024 \
  --rates 8 --count 1 --iouring --direct --stage "$stage_dir" \
  --image-dir "$image_dir" "${smt[@]}"
common=(--image-dir "$image_dir" "${quota[@]}" --sizes 256 1024 4096)
matrix=("${common[@]}" --rates 0 10 50 100 200 --count 30)
run_precopy_test "$base_runtime" base --mode control "${matrix[@]}"
run_precopy_test "$runtime" ordinary --mode control "${matrix[@]}"
run_precopy_test "$runtime" pre --mode rate --stage "$stage_dir" "${matrix[@]}"
run_precopy_test "$runtime" zero-pre --mode zeros --stage "$stage_dir" \
  "${common[@]}" --rates 0
run_precopy_test "$runtime" zero-control --mode zeros --control \
  "${common[@]}" --rates 0
run_precopy_test "$runtime" sibling --mode rate "${common[@]}" --rates 0 50
python3 test/precopy/report.py --count 30 --check "$out/results/"{base,pre}.jsonl
```

The `--check` command prints the tables and exits nonzero if any cell
misses a pass mark. To repeat the [CPU placement](#three-vcpu-comparison)
experiment, substitute the `smt` array for `quota` in `common` and use
fresh output names.

These commands group trials by release for convenience. The measurements
rotated the order of the builds between cells. The evidence archive
contains the exact order, per-attempt records and repeat scripts.

### What the workload checks

Each random page has an index, generation and checksum. A separate ledger
records the last completed write. Each writer checks the previous contents
before replacing them. On request the program lets an in-flight write
finish, joins the writers, checks all pages against the ledger and exercises
its original established TCP connection in both directions. This catches
a stale page even when it would have been overwritten before the final
scan. The sum of ledger increments must equal the separate counter of
completed overwrites. The TCP test uses guest loopback across saves.

The exactness mode also runs sequential stores, `MADV_DONTNEED` and
rewrites, pipe reads, `recvmsg`, tmpfs and `/dev/shm` writes followed by
mapping, shared file and anonymous writes, SysV shared memory, a root
overlay file, fork and copy-on-write, sole ownership, `mprotect`,
`mremap`, mapping churn, ptrace and `/proc/<pid>/mem` writes to read-only
mappings, and `execve`. A child forks on a 50 ms schedule throughout
tracking. The fork unit test also operates on a child before any task owns
it. The IO ring variant performs `IORING_OP_READV` and checks completions.
The first restore of each exactness cell tries a new pre-copy immediately.
If loading is still active it must fail busy, then succeed after waiting.
The resulting second image is checked as well.

For each measured image the last complete pulse before the cut supplies
lower bounds for completed writes and TCP replies. The restored counters
must meet those bounds. This rejects a consistent but older checkpoint,
which can pass a ledger check alone. Verification allows the guest to
advance before checking the counters. These bounds cannot rule out a
small rollback that the guest catches up with before verification.
A terminating save must leave the original process gone or a zombie
before restore starts.

The failure harness sends SIGKILL only to the checkpoint client. It
observes the phase from the command and Sentry logs and the allocation
of blocks in the pending pages file. It also stalls a client with
SIGSTOP, waits out the lease and checks rejection of that stale session.
A separate test moves the control socket after tracking starts and
checks that the driver finishes on its original connection and that
the resulting image restores. The harness uses small tmpfs mounts for real out-of-space errors. It injects
`EIO` into driver writes, staging and plan data syncs, image sync and
directory exchange with
`strace`. It verifies previous images by SHA-256 and by restoring them.
The driver unit tests also cover staging read failure and rollback
after a failed parent directory sync.

## Writer audit and negative tests

`test/precopy/negative.py` first checks the inventory and runs unmodified
tests. It copies one package to a temporary Bazel package root, suppresses
one mark there, then requires the named Go assertion to fail. A build
failure, a timeout or another failing test does not count as detection.
Use `--mark grant-write` to repeat one mutation. There is no runtime
option to disable a mark. Paths in the table are relative to `pkg/sentry/`.

| Mark | Call site | Test that failed without it |
| --- | --- | --- |
| allocate | `pgalloc/pgalloc.go:771` | `TestAllocateAndDecommitTracked` |
| decommit | `pgalloc/pgalloc.go:1232` | `TestAllocateAndDecommitTracked` |
| internal-copy | `pgalloc/pgalloc.go:1649` | `TestCopyFromTracked` |
| grant-write | `mm/write_tracking.go:146` | `TestWriteTrackingFault` |
| partial-translation | `mm/write_tracking.go:158` | `TestWriteTrackingTranslations/partial` |
| tmpfs-overwrite | `fsimpl/tmpfs/regular_file.go:1001` | `TestTrackedFileWrites` |
| truncate | `fsutil/file_range_set.go:269` | `TestTrackedFileWrites` |
| gofer-cache | `fsimpl/gofer/regular_file.go:536` | `TestTrackedCacheWrite` |
| io-uring | `fsimpl/iouringfs/buffer.go:157` | `TestTrackedRingWriteback` |
| packet-ring | `socket/netstack/packetmmap/ring_buffer.go:102` | `TestRingAlwaysWritten` |
| always-written-end | `pgalloc/write_tracking.go:203` | `TestWriteWindows` |
| vdso-update | `kernel/vdso.go:159` | `TestTrackedKernelWrites` |
| vdso-cut | `kernel/kernel.go:1085` | `TestFinalWritesIncludesIdleVDSO` |

The audit covered all `MapInternal` callers regardless of requested access,
`Allocate`, `ReaderFunc`, decommit, manual zeroing, mapping slices,
`DataFD`, memory file descriptors and new memfds. The write paths found
at the base revision fall into these groups.

* Allocation covers new anonymous pages, recycling, manual zeroing,
  huge-page population, copy-on-write and eager fork copies. It marks the
  retained prefix even on a short reader with an error. Explicit decommit,
  the background releaser and their manual-zero fallback share a mark.
* The PMA path covers user stores, permission-ignoring copies, systrap
  patching, Sentry copyout, vectored I/O and futex atomics. Shared anonymous
  mappings, memfd, SysV shared memory and the AIO mapping use allocation,
  tmpfs or PMA writes. Partial translations can return a writable prefix
  even on error. The prefix needs a mark before the caller copies into it.
* File writes cover tmpfs, including disk-backed `pwritev2`, the gofer
  cache and partial-page clearing on truncate. `MemoryFile.CopyFrom` shares
  a single post-copy mark between erofs inline tails, kcov and the loader's
  initial VDSO ELF copy. The parameter page has a separate periodic writer
  and a separate final inclusion.
* IO ring header and completion writes pass through `writebackWindow`.
  The mark covers direct views and split mappings. `TestTrackedRingMappings`
  exercises header and completion offsets in the real memory file before
  and after remapping. The packet endpoint registers the ring before
  its first packet, including after restart. Removing a registration marks the
  final writes before ring destruction.
* Asynchronous page loading and live device pins exclude pre-copy.
  GPU, TPU, VFIO and RDMA device mappings can bypass ordinary write
  faults. The systrap stub uses its own file. Private memory files do
  not participate in the application write log.

## Exactness and recovery results

The measured build identifies itself as `b9864fb3b5dd`. Only comments
in `runsc/sandbox/precopy.go` and this report changed after that build.
The fourth patch contains only the
workload, harness and report. Changes to the tests and report change
the Git revision in a new build. Restore each image with its own build.
Each cell used one source, with the application still running between
saves. The experimental io_uring flag is off by default. The default
workload observed `ENOSYS` from setup.
With `--iouring` the same workload submitted reads and checked the
completion queue. Fork counts below are cumulative on the last restored
copy of the source. The immediate background probe ran once per cell.

| MiB | io_uring | Verified saves | Pages checked | Errors | Busy / retried | Forks at last cut |
| --- | --- | --- | --- | --- | --- | --- |
| 256 | default | 50 | 3,276,800 | 0 | 1 / 1 | 1,347 |
| 1024 | default | 50 | 13,107,200 | 0 | 1 / 1 | 6,472 |
| 256 | on | 50 | 3,276,800 | 0 | 1 / 1 | 2,073 |
| 1024 | on | 50 | 13,107,200 | 0 | 1 / 1 | 6,739 |

All 200 primary images passed the ledger, checksum and TCP checks. The final
scans checked 32,768,000 pages plus 655,360 pages in the four retries.

The immediate attempts failed busy in all four cells. Both state engines
passed separate 256 MiB io_uring checks. A 256 MiB image created with
`-direct` on ext4 without the split bundle restored with 4 KiB of private
pages. A separate save without `-leave-running` restored after source
exit. A 1 GiB split `-direct` checkpoint with io_uring enabled also
restored on ext4, with all 262,144 pages correct, 4 KiB in the root
bundle and zero private bytes in the main pages file. The rate workload
keeps its writable root empty.

An earlier io_uring trial stopped during verification when the signal to
start the checker interrupted `io_uring_enter`. The test now retries an
interrupted entry only while the submission head is unchanged. It still
checks that the queue advanced by one and returned the correct completion.
The table is a fresh run of all four cells. These are correctness tests.
The concurrent build and the mapping churn make these timings unsuitable
for the pause comparison.

### Failures

All 25 checks in `failures.py` passed, including verification of the
source. In the four kill tests the original directory stayed empty and
the next save cleaned the workspace. The progress times include observing
new writes and TCP replies. In the cut case they include observing the
end of the pause. They exclude waiting to retry a pre-cut kill with a
one-second lease.

| Driver killed during | Progress observed after kill (ms) | Fresh save and restore |
| --- | --- | --- |
| first | 17.5 | pass |
| round | 17.8 | pass |
| cut | 33.3 | pass |
| pack | 9.9 | pass |

Moving the control socket after tracking started did not interrupt the
save. The image restored all 65,536 pages correctly. The same test on
`891505a84711` stopped at the first attempted reconnection and left the
source running without publishing an image.

Sending 31 split filesystem bundles would require 129 descriptors.
The RPC client rejected the payload locally. On `8fe8962a5bf0` an
immediate retry was refused while the lease was still active. The
driver now uses the healthy connection to cancel tracking. An immediate
retry reached the cut despite the first request's one-minute lease.

A separate 256 MiB run with a runsc-owned cgroup used a two-CPU quota
and a 2× lifecycle policy. The log placed the raise after the live
rounds. The quota in `cpu.max` returned to two CPUs after a successful
cut, a rejected cut and the local descriptor rejection. The source
and the restored workload each verified 65,536 pages. The evidence
includes `bench/cpu_policy.py` to repeat this check. A separate
`bench/cpu_liveness.py` run injected `EIO` into `pidfd_open` after
the final live round. No CPU increase, cut or publication occurred.
The source kept running and an immediate retry reached the cut.

The concurrent command, expired client, round cap, timeout, final byte
cap, unsupported compression, nested staging path and checkpoint gofer
were rejected. The exit test observed failure when the source went away.
The cut failure without resume terminated the sandbox. With resume, a
separate forced zero-byte cut limit left the source writing and answering
TCP within 13.0 ms of command exit. Five runs of `TestTrackingLease` checked
tracking one nanosecond before expiry and at expiry after renewal.

The staging write failed cleanly under injected I/O error and on a
16 MiB tmpfs. During packing, the pages file ran out of space on a
288 MiB tmpfs containing a previous image. The previous image also
survived injected errors syncing the stage, plan and pages file and
exchanging the directories. All five comparisons preserved every file
byte for byte and the old images restored. The watchdog reaped a blocked
child, and the freshness check rejected an older valid image.
The driver unit tests also passed an injected directory sync failure
after exchange and a staging read error.

Three additional live tests stopped the driver after packing had
started. Two truncated the anonymous staging file for buffered and
direct output respectively. Both failed on a short read. The third
killed the driver after verifying that a second pre-copy was refused.
In all three cases the source kept writing and answering TCP, and all
seven files of the previous image kept their hashes. The previous image
and its later replacement each restored with 65,536 correct pages.
See `bench/post_resume.py` in the evidence archive for this experiment.

## Measurement environment

* Linux `7.0.0-1021-aws` on x86-64. Intel Xeon Platinum 8259CL at
  2.50 GHz, four cores, eight hardware threads. 32,478,500 KiB of RAM
  (30.97 GiB), no swap, 4 KiB pages. Go 1.27.4, Bazel 9.3.3 and
  Python 3.14.4.
* The only block device was a nonrotating 170 GiB Amazon EBS volume.
  Images were on ext4 on that volume. **There was no local SSD.**
  The matrix used a separate tmpfs staging directory. This consumes
  host RAM outside the sandbox. The default sibling staging path was
  exercised in correctness and failure tests. On this volume, staging
  and packing 4 GiB on the same EBS disk can exhaust the 60 s budget.
  An early 4 GiB trial did so. The storage figures below apply to this
  host and are not a reproduction of the Linode SSD environment.
* The timing table for `891505a84711` used CPUs 0–2. Each
  was a separate core. The earlier main matrix, repeated saves, default
  staging tests and committed-zero comparisons also allowed sibling
  CPUs 4–6, as did the exactness and mapping churn runs.
  Both placements used `cpu.max=300000 100000` and
  `memory.max=5368709120`. For the timed save the harness moved the
  guest to a sibling group with the same quota
  and `memory.max=max`, then moved it back. The checkpoint driver used 3
  and 7, siblings on the fourth physical core, outside both groups.
  The harness managed the limits and passed `--ignore-cgroups=true`
  to runsc. With this option runsc reads its inherited CPU quota.
  There was no separate lifecycle CPU policy. It used systrap, netstack,
  directfs, root self-overlay, JSON logging, `--allow-suid`,
  `--host-settings=ignore`, CPU-count and connected-save flags. A private
  network namespace contained only loopback. Each image included the
  `rootfs/=worker:/` bundle unless testing the no-split path.
* The control is the requested base revision. The pre-copy and
  feature-disabled comparisons use the same patched release. Each
  restore uses the exact same binary as its save. The CLI syncs pre-copy
  images before exchange. The ordinary local writer can return before
  all dirty cache pages are durable. Total times include those respective
  semantics and exclude restore and verification.

### Reading the numbers

The timed workload holds incompressible, deterministic pseudorandom
4 KiB pages. One thread updates random pages at the selected rate. It
uses an exchange of the expected page index as its first write so it can
validate the previous page without incurring a separate read fault first.
It issues work in 1 ms batches and does not replay a backlog over 100 ms.
The idle case measures TCP echo transactions. Another thread sleeps until
5 ms from the previous iteration. The longest lateness during each command
includes arming, all rounds, the cut, packing and syncing. The harness
takes the larger of the monotonic lateness and the excess realtime gap
between pulses. It includes the first overlapping pulse after return.
It retains timestamps and durations for every delay over 20 ms.

Durations in the pause table are milliseconds unless marked as seconds.
p50 is the median. p95 and p99 are nearest-rank percentiles across all
attempts in the cell. With 30 attempts, p99 equals the maximum. Arm max
is the largest pulse delay from the start RPC through the end of the
first copy. It bounds the start stall, including live accounting and
every protection batch. It is distinct from elapsed RPC time. FS is
the median elapsed split-filesystem save inside the pause. FS share is
the median ratio of this time to the Sentry's logged pause. It overlaps
other work, so it cannot be added to the other timings. Total is median
command wall time. Work is the ratio of measured operations during live
tracking to the operation rate in the immediately preceding 0.5 s of
that same source, weighted by tracking duration. The cut and pack are
outside that interval.

Copied MiB counts data written to staging, the final copy and the packed
and private pages, including rootfs page data. It excludes state and
metadata. Resource columns use median copied bytes, final application
bytes and CPU seconds per attempt. In is CPU time for the Sentry and
its stubs from `/proc`. Out is the checkpoint command's `wait4` CPU
time. The monitor and separate gofer processes are excluded. Peaks
are the maximum across the cell, sampled about every 25 ms. Sandbox
is application memfd blocks plus aggregate anonymous resident bytes,
avoiding counting the entire shared file for each stub. Cgroup sums
`memory.current` across the two leaves, including charges to the gofer,
page tables and file cache. Driver is the
CLI's resident high-water mark. Disk counts allocated blocks in the
pending and published trees and anonymous staging and plan files,
deduplicated by device and inode. It includes tmpfs storage. These are
process and file estimates. The cgroup maximum is the largest sampled
sum of `memory.current`. The harness does not read `memory.peak`.

## Timed saves

These full timing tables use the earlier `01b05cb60b1e` runtime and
six eligible CPU threads. Work, tracking time and live writer rates
at the round limit include cleanup on this build. This affects five
high-rate rejections. The current harness records the last round as
the end of tracking on those rejections.

The matrix has 30 attempts for each combination of memory, writer rate
and mode. Each set of 30 used one source. The three modes rotated in
order between cells. **Ordinary** is the original build. **Pre** is
the patched build with default pre-copy settings except for the staging
directory. The [off comparison](#ordinary-checkpoint-with-pre-copy-disabled)
shows the patched build with pre-copy disabled. All 45 sources passed
their final checks.

Of 1,350 attempts, 1,345 produced images. All 1,345 restored and passed
their memory, ledger and established TCP checks. This covered 617,218,048
pages. Pre-copy accounted for 445 images and 204,341,248 of these pages.
There were five high-rate aborts. The resource and timing statistics
include aborted attempts wherever the observation exists. Metrics that
require a cut or a completed image use only attempts that reached that
step.

### Application pause and elapsed time

| MiB | MiB/s | Save | OK / abort | p50 | p95 | p99 | Max | Arm max | FS | FS share | Total s | Work |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | Ordinary | 30 / 0 | 136.6 | 165.0 | 180.2 | 180.2 | – | 0.42 | 0.300% | 0.15 | – |
| 256 | 0 | Pre | 30 / 0 | 4.4 | 9.3 | 12.4 | 12.4 | 12.4 | 0.37 | 6.333% | 1.51 | 99.7% |
| 256 | 10 | Ordinary | 30 / 0 | 142.5 | 164.0 | 190.6 | 190.6 | – | 0.48 | 0.318% | 0.15 | – |
| 256 | 10 | Pre | 30 / 0 | 7.0 | 11.3 | 12.8 | 12.8 | 5.0 | 0.49 | 6.758% | 1.61 | 99.7% |
| 256 | 50 | Ordinary | 30 / 0 | 154.4 | 182.2 | 200.0 | 200.0 | – | 0.49 | 0.313% | 0.17 | – |
| 256 | 50 | Pre | 30 / 0 | 9.5 | 16.5 | 19.7 | 19.7 | 14.3 | 0.73 | 6.186% | 1.73 | 77.9% |
| 256 | 100 | Ordinary | 30 / 0 | 161.7 | 215.9 | 283.5 | 283.5 | – | 0.69 | 0.409% | 0.18 | – |
| 256 | 100 | Pre | 30 / 0 | 11.9 | 19.4 | 24.4 | 24.4 | 9.9 | 0.45 | 4.014% | 1.77 | 81.0% |
| 256 | 200 | Ordinary | 30 / 0 | 150.2 | 181.2 | 205.7 | 205.7 | – | 0.46 | 0.300% | 0.16 | – |
| 256 | 200 | Pre | 30 / 0 | 10.7 | 15.2 | 15.3 | 15.3 | 6.5 | 0.46 | 4.602% | 1.82 | 49.0% |
| 1024 | 0 | Ordinary | 30 / 0 | 564.5 | 748.8 | 753.3 | 753.3 | – | 0.44 | 0.078% | 0.58 | – |
| 1024 | 0 | Pre | 30 / 0 | 5.7 | 12.8 | 18.5 | 18.5 | 12.8 | 0.43 | 7.739% | 8.40 | 99.4% |
| 1024 | 10 | Ordinary | 30 / 0 | 566.9 | 668.3 | 696.8 | 696.8 | – | 0.47 | 0.083% | 0.58 | – |
| 1024 | 10 | Pre | 30 / 0 | 5.7 | 11.9 | 14.2 | 14.2 | 7.1 | 0.46 | 7.571% | 8.43 | 99.7% |
| 1024 | 50 | Ordinary | 30 / 0 | 595.0 | 673.5 | 690.3 | 690.3 | – | 0.60 | 0.093% | 0.61 | – |
| 1024 | 50 | Pre | 30 / 0 | 9.9 | 15.0 | 16.7 | 16.7 | 9.2 | 0.52 | 5.106% | 8.84 | 90.4% |
| 1024 | 100 | Ordinary | 30 / 0 | 638.2 | 742.3 | 761.3 | 761.3 | – | 0.46 | 0.072% | 0.65 | – |
| 1024 | 100 | Pre | 26 / 4 | 10.2 | 16.9 | 30.0 | 30.0 | 16.9 | 0.50 | 5.216% | 9.11 | 77.4% |
| 1024 | 200 | Ordinary | 30 / 0 | 645.8 | 787.5 | 920.5 | 920.5 | – | 0.77 | 0.112% | 0.66 | – |
| 1024 | 200 | Pre | 30 / 0 | 9.5 | 17.8 | 36.0 | 36.0 | 10.7 | 0.58 | 5.021% | 9.10 | 40.9% |
| 4096 | 0 | Ordinary | 30 / 0 | 18023.5 | 18859.9 | 19000.7 | 19000.7 | – | 0.46 | 0.003% | 18.04 | – |
| 4096 | 0 | Pre | 30 / 0 | 8.9 | 31.9 | 32.1 | 32.1 | 32.1 | 0.53 | 7.116% | 35.63 | 97.6% |
| 4096 | 10 | Ordinary | 30 / 0 | 17303.9 | 18135.4 | 18241.5 | 18241.5 | – | 0.50 | 0.003% | 17.32 | – |
| 4096 | 10 | Pre | 30 / 0 | 8.8 | 27.8 | 33.1 | 33.1 | 33.1 | 0.60 | 7.542% | 36.05 | 99.7% |
| 4096 | 50 | Ordinary | 30 / 0 | 18128.6 | 18724.0 | 19146.4 | 19146.4 | – | 0.47 | 0.003% | 18.14 | – |
| 4096 | 50 | Pre | 30 / 0 | 11.4 | 18.8 | 24.5 | 24.5 | 18.8 | 0.54 | 5.363% | 37.01 | 89.2% |
| 4096 | 100 | Ordinary | 30 / 0 | 17446.4 | 17934.8 | 18092.4 | 18092.4 | – | 0.46 | 0.003% | 17.46 | – |
| 4096 | 100 | Pre | 30 / 0 | 11.3 | 26.1 | 28.2 | 28.2 | 22.0 | 0.78 | 7.763% | 37.56 | 63.6% |
| 4096 | 200 | Ordinary | 30 / 0 | 17325.2 | 18432.3 | 18518.6 | 18518.6 | – | 0.44 | 0.003% | 17.34 | – |
| 4096 | 200 | Pre | 29 / 1 | 11.8 | 37.9 | 55.1 | 55.1 | 37.9 | 0.61 | 5.236% | 37.77 | 48.0% |

### Bytes, CPU time and peak resources

| MiB | MiB/s | Save | Copied MiB | Final MiB | CPU in s | CPU out s | Sandbox MiB | Cgroup MiB | Driver MiB | Disk MiB |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | Ordinary | 256.7 | – | 0.19 | 0.01 | 269.6 | 541.0 | 11.7 | 256.8 |
| 256 | 0 | Pre | 513.7 | 0.1 | 0.28 | 0.49 | 269.8 | 278.0 | 13.5 | 257.9 |
| 256 | 10 | Ordinary | 256.7 | – | 0.20 | 0.01 | 270.6 | 540.9 | 11.7 | 256.8 |
| 256 | 10 | Pre | 545.2 | 4.0 | 0.77 | 0.58 | 272.5 | 281.2 | 13.5 | 258.0 |
| 256 | 50 | Ordinary | 256.7 | – | 0.22 | 0.01 | 269.7 | 541.7 | 11.8 | 256.8 |
| 256 | 50 | Pre | 664.9 | 8.2 | 1.21 | 0.70 | 271.2 | 279.8 | 13.6 | 258.1 |
| 256 | 100 | Ordinary | 256.7 | – | 0.23 | 0.01 | 269.6 | 542.0 | 11.7 | 256.8 |
| 256 | 100 | Pre | 899.9 | 17.6 | 1.33 | 0.73 | 270.6 | 279.2 | 14.2 | 258.0 |
| 256 | 200 | Ordinary | 256.7 | – | 0.22 | 0.01 | 270.2 | 541.7 | 11.8 | 256.8 |
| 256 | 200 | Pre | 957.0 | 12.0 | 1.54 | 0.77 | 269.9 | 278.1 | 14.1 | 258.0 |
| 1024 | 0 | Ordinary | 1026.2 | – | 0.75 | 0.01 | 1039.3 | 2104.7 | 11.9 | 1026.3 |
| 1024 | 0 | Pre | 2052.7 | 0.1 | 1.67 | 2.10 | 1039.3 | 1049.9 | 13.4 | 1028.3 |
| 1024 | 10 | Ordinary | 1026.2 | – | 0.75 | 0.01 | 1039.7 | 2106.5 | 11.9 | 1026.3 |
| 1024 | 10 | Pre | 2146.7 | 3.3 | 3.03 | 2.13 | 1039.6 | 1052.4 | 13.6 | 1027.6 |
| 1024 | 50 | Ordinary | 1026.2 | – | 0.79 | 0.01 | 1039.6 | 2106.8 | 11.8 | 1026.3 |
| 1024 | 50 | Pre | 2634.7 | 8.8 | 4.67 | 2.49 | 1039.7 | 1052.1 | 14.4 | 1028.2 |
| 1024 | 100 | Ordinary | 1026.2 | – | 0.86 | 0.01 | 1039.0 | 2106.4 | 11.7 | 1026.3 |
| 1024 | 100 | Pre | 3069.3 | 9.2 | 5.77 | 2.74 | 1039.8 | 1052.3 | 16.9 | 1028.5 |
| 1024 | 200 | Ordinary | 1026.2 | – | 0.90 | 0.01 | 1039.9 | 2107.8 | 11.7 | 1026.3 |
| 1024 | 200 | Pre | 2808.4 | 6.5 | 6.70 | 2.73 | 1039.1 | 1052.2 | 15.1 | 1029.5 |
| 4096 | 0 | Ordinary | 4104.2 | – | 4.31 | 0.01 | 4117.8 | 8357.8 | 11.8 | 4104.3 |
| 4096 | 0 | Pre | 8208.7 | 0.1 | 7.96 | 8.16 | 4116.6 | 4139.4 | 13.6 | 4109.4 |
| 4096 | 10 | Ordinary | 4104.2 | – | 4.53 | 0.01 | 4118.2 | 8365.9 | 11.7 | 4104.3 |
| 4096 | 10 | Pre | 8551.2 | 2.8 | 14.78 | 8.43 | 4117.7 | 4148.9 | 14.4 | 4108.0 |
| 4096 | 50 | Ordinary | 4104.2 | – | 4.29 | 0.01 | 4117.7 | 8364.8 | 11.7 | 4104.3 |
| 4096 | 50 | Pre | 10031.2 | 5.2 | 19.27 | 9.18 | 4121.9 | 4150.7 | 17.1 | 4107.5 |
| 4096 | 100 | Ordinary | 4104.2 | – | 4.06 | 0.01 | 4118.1 | 8364.3 | 12.0 | 4104.3 |
| 4096 | 100 | Pre | 10459.7 | 4.1 | 24.47 | 9.85 | 4124.7 | 4155.9 | 18.1 | 4109.5 |
| 4096 | 200 | Ordinary | 4104.2 | – | 4.14 | 0.01 | 4117.1 | 8365.3 | 11.9 | 4104.3 |
| 4096 | 200 | Pre | 11244.3 | 6.5 | 25.67 | 9.83 | 4127.0 | 4159.8 | 18.0 | 4106.4 |

### Live tracking and private data

Tracking, Start RPC, First pass and Rounds are medians. Longest batch
is the largest protection RPC latency in the cell. The last column
counts saves with work below 90% of their own baseline.

| MiB | MiB/s | Tracking s | Start RPC ms | Longest batch ms | First pass s | Rounds | Private KiB | FS pages KiB | Below 90% |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | 0.22 | 0.4 | 1.3 | 0.21 | 1 | 0.0 | 0 | 1 / 30 |
| 256 | 10 | 0.27 | 0.6 | 10.2 | 0.25 | 1 | 0.0 | 0 | 0 / 30 |
| 256 | 50 | 0.38 | 0.6 | 17.2 | 0.27 | 3 | 0.0 | 0 | 24 / 30 |
| 256 | 100 | 0.47 | 0.6 | 8.4 | 0.24 | 5 | 0.0 | 0 | 23 / 30 |
| 256 | 200 | 0.51 | 0.5 | 16.4 | 0.25 | 5 | 0.0 | 0 | 30 / 30 |
| 1024 | 0 | 0.92 | 0.5 | 2.5 | 0.92 | 1 | 0.0 | 0 | 0 / 30 |
| 1024 | 10 | 0.98 | 0.5 | 8.3 | 0.92 | 2 | 0.0 | 0 | 0 / 30 |
| 1024 | 50 | 1.39 | 0.6 | 13.9 | 0.98 | 4.5 | 0.0 | 0 | 10 / 30 |
| 1024 | 100 | 1.66 | 0.5 | 44.1 | 0.95 | 6 | 0.0 | 0 | 23 / 30 |
| 1024 | 200 | 1.60 | 0.6 | 21.0 | 1.04 | 4 | 0.0 | 0 | 30 / 30 |
| 4096 | 0 | 3.57 | 0.5 | 6.6 | 3.57 | 1 | 0.0 | 0 | 1 / 30 |
| 4096 | 10 | 3.99 | 0.5 | 11.6 | 3.75 | 3 | 0.0 | 0 | 0 / 30 |
| 4096 | 50 | 4.93 | 0.6 | 21.4 | 3.75 | 5 | 0.0 | 0 | 12 / 30 |
| 4096 | 100 | 5.48 | 0.7 | 22.6 | 3.97 | 5 | 0.0 | 0 | 30 / 30 |
| 4096 | 200 | 5.75 | 0.6 | 27.9 | 3.83 | 6 | 0.0 | 0 | 30 / 30 |

All 270 low-rate attempts completed. At 1 GiB and 4 GiB all
180 completed with p99 and maximum pauses below both limits. The
largest observed delay in those cells was 33.12 ms. The slowest
tracking start RPC took 183.98 ms on the first 4 GiB, 50 MiB/s trial.
That first pass had a maximum application delay of 4.46 ms. Across
all 450 attempts the largest pulse delay during the first copy,
including the start RPC, was 37.85 ms. The largest final set copied inside the
pause was 33,488,896 bytes. The upper layer held no page data in these
cells. The split filesystem checkpoint wrote metadata and a small
archive. No additional private pages went to the main pages file.

The **90% work target was missed** in two of the nine low-rate cells
under this CPU placement. At 50 MiB/s the time-weighted rates were
77.94% at 256 MiB, 90.42% at 1 GiB and 89.20% at 4 GiB. Even in cells
that passed on aggregate, individual saves sometimes fell below 90%.
The last column counts these attempts. Across the nine cells, 48 of
270 were below 90%. No pre-copy attempt in the matrix reported cgroup
CPU throttling. At 4 GiB and 50 MiB/s, the writer averaged 47.3 MiB/s
during initial staging and 35.9 MiB/s in the live rounds, using the
arithmetic mean of per-save rates. Each round can force a new write
fault even for a previously hot window.

During development I tried arming the entire memory file before
copying. In a separate 30-attempt pilot at 4 GiB and 50 MiB/s, 29
images completed, one timed out syncing, median pause was 14.39 ms
and work was 78.75%. A three-attempt pilot of batched arming completed
all three and achieved 92.43%. The pilots used different CPU placement
or sample counts and are excluded from the tables. The larger sample
above gives a less optimistic estimate for batched arming.

### High write rates and rejected saves

The rate in the second column is the requested rate. Live MiB/s is
the measured writer rate while tracking, weighted by live time. Max
success and Max abort separate the two outcomes. Progress is the
longest time from a failed command's exit to observing both new TCP
replies and new page writes in the original sandbox.

| MiB | MiB/s | Restored | Round cap | Cut cap | Timeout | Max success ms | Max abort ms | Progress ms | Live MiB/s |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 100 | 30 | 0 | 0 | 0 | 24.44 | – | – | 81.03 |
| 256 | 200 | 30 | 0 | 0 | 0 | 15.31 | – | – | 97.97 |
| 1024 | 100 | 26 | 4 | 0 | 0 | 30.05 | 7.98 | 13.87 | 77.38 |
| 1024 | 200 | 30 | 0 | 0 | 0 | 36.00 | – | – | 81.75 |
| 4096 | 100 | 30 | 0 | 0 | 0 | 28.17 | – | – | 63.66 |
| 4096 | 200 | 29 | 1 | 0 | 0 | 55.05 | 10.36 | 14.22 | 95.96 |

All five rejected saves exhausted the ten incremental rounds. No
checkpoint was visible at the image path. Both sources passed the
full ledger and TCP checks after their last attempts. The remaining
175 high-rate images restored. Faster requested writers often spent
more time handling faults and wrote much less than requested. A save
that converged in this test might fail to converge for an application
that can actually sustain 100 or 200 MiB/s during tracking.

## Three-vCPU comparison

The earlier runtime, `01b05cb60b1e`, used the same 3-CPU quota in two
series. These are historical measurements from before the review
fixes. They show how much the result can change on this host. The
driver used CPUs 3 and 7 in both series. The six-thread placement let
the guest use either hardware thread of each of the three remaining
cores. The three-vCPU placement used CPUs 0, 1 and 2.

| Guest CPUs | Attempts including controls | Pre-copy restored | Round limit | 256 MiB work | 1 GiB work | 4 GiB work |
| --- | --- | --- | --- | --- | --- | --- |
| 0–2, 4–6 | 1,350 | 445 | 5 | 77.94% | 90.42% | 89.20% |
| 0–2 | 990 | 411 | 39 | 94.17% | 95.73% | 95.83% |

Work here is for the 50 MiB/s writer. The first series missed the
aggregate 90% target in two cells. In the second series, every cell at
0–50 MiB/s met that target. Of 270 individual attempts in each series,
48 and 16 respectively fell below it. Across the two series all 2,296
published images passed their restore checks. The 44 aborted attempts
were at higher rates. The earlier high-rate work intervals included
the abort cleanup time. The current harness ends those intervals at
the last round log and records the counter samples for each rate.

The CPU placements were tested at different times. For the ordinary
4 GiB checkpoint with a 50 MiB/s writer the median pause also changed,
from 18.13 to 10.21 seconds. In a separate experiment with 24 alternating
pairs of new 4 GiB guests at 50 MiB/s, I forced each cut to fail with
`-precopy-cut-limit=0` to measure live tracking alone. All 48 sources
passed verification. Neither mask hit the round limit. Aggregate work
was 90.55% and 92.56% for six and three eligible threads respectively.
The medians were 90.84% and 93.79% (`benchstat`, p = 0.320). The
median tracking times were 5.09 and 5.20 seconds (p = 0.301). This
comparison did not establish a significant effect from CPU placement
alone.

An earlier pilot protected the whole application file up front.
At 4 GiB and 50 MiB/s, 29 of 30 images completed and one timed out
syncing. The median pause was 14.39 ms and work was 78.75%. A pilot
of batched protection completed three attempts with 92.43% work.
The placements or sample sizes differed, so these pilots cannot
isolate the effect of batching.

## Ordinary checkpoint with pre-copy disabled

Base and Off used identical ordinary checkpoint commands on the original
and earlier `01b05cb60b1e` releases. All 900 images passed. Pause and total time are
medians, except for the p99 column. Work is the median rate during the
0.5 s preceding each checkpoint, in TCP exchanges/s for an idle arena
and MiB/s for a writer. A rate-limited thread has little headroom to
detect small performance changes. A separate saturated test follows.

| MiB | MiB/s | Base pause ms | Off pause ms | Base work | Off work | Off OK | Off p99 ms | Off total s |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | 136.57 | 141.77 | 89.32 | 89.25 | 30 | 163.62 | 0.15 |
| 256 | 10 | 142.49 | 144.29 | 10.00 | 10.00 | 30 | 176.96 | 0.16 |
| 256 | 50 | 154.42 | 147.08 | 49.99 | 50.03 | 30 | 199.14 | 0.16 |
| 256 | 100 | 161.72 | 148.60 | 100.02 | 99.97 | 30 | 177.94 | 0.16 |
| 256 | 200 | 150.16 | 150.47 | 199.96 | 199.99 | 30 | 181.82 | 0.16 |
| 1024 | 0 | 564.47 | 645.78 | 88.92 | 86.56 | 30 | 806.01 | 0.66 |
| 1024 | 10 | 566.86 | 582.08 | 10.00 | 10.00 | 30 | 722.31 | 0.59 |
| 1024 | 50 | 595.04 | 560.47 | 49.99 | 50.02 | 30 | 654.74 | 0.57 |
| 1024 | 100 | 638.22 | 607.29 | 99.99 | 99.97 | 30 | 725.93 | 0.62 |
| 1024 | 200 | 645.84 | 587.76 | 199.95 | 200.00 | 30 | 839.10 | 0.60 |
| 4096 | 0 | 18023.50 | 17938.26 | 88.70 | 89.10 | 30 | 18423.17 | 17.95 |
| 4096 | 10 | 17303.91 | 17773.53 | 10.00 | 10.01 | 30 | 18810.16 | 17.79 |
| 4096 | 50 | 18128.64 | 18042.52 | 50.00 | 49.99 | 30 | 19039.53 | 18.06 |
| 4096 | 100 | 17446.39 | 17132.61 | 100.00 | 99.98 | 30 | 18209.39 | 17.14 |
| 4096 | 200 | 17325.18 | 17117.95 | 200.03 | 199.98 | 30 | 17859.43 | 17.13 |

The geometric mean of the 15 median pauses fell by 0.91% with
pre-copy disabled. In comparisons of the 30 observations per build,
`benchstat` reported five pause differences at p < 0.05. The first
two were increases of 3.81% at 256 MiB idle and 14.40% at 1 GiB idle.
There was a 2.71% increase at 4 GiB and 10 MiB/s. At 1 GiB the
50 and 200 MiB/s pauses fell by 5.81% and 8.99%. The comparisons
used sequential runs of each mode and can include differences in host
conditions. No correction for multiple comparisons was applied.

### Alternating the two ordinary builds

Two work comparisons in the first series also had p < 0.05. TCP
throughput at 1 GiB idle fell 2.65%. At 256 MiB and 50 MiB/s the
writer rate rose 0.08%. I repeated the six distinct cells that had a
nominal difference in pause or work. Each repeat used 30 pairs and
a new sandbox per attempt. The build that ran first switched every
pair. The six-thread CPU mask and other settings stayed the same.
All values in ms are medians. Paired delta is the median of the
individual ratios of Off to Base pause, minus one. The p values compare
the two distributions using `benchstat`.

| MiB | MiB/s | Base ms | Off ms | Pause p | Paired delta | Base work | Off work | Work p |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | 168.22 | 168.53 | 0.676 | -0.47% | 89.18 | 89.16 | 0.532 |
| 256 | 50 | 168.99 | 168.20 | 0.878 | -0.22% | 50.00 | 49.99 | 0.286 |
| 1024 | 0 | 647.76 | 636.08 | 0.423 | -1.52% | 89.14 | 89.20 | 0.741 |
| 1024 | 50 | 652.22 | 638.67 | 0.321 | -1.14% | 50.00 | 49.99 | 0.260 |
| 1024 | 200 | 640.50 | 643.78 | 0.623 | +0.83% | 200.08 | 199.98 | 0.242 |
| 4096 | 10 | 14247.66 | 13862.91 | 0.017 | -0.92% | 10.00 | 10.00 | 0.644 |

All 360 images and sources passed. No repeat showed a significant
increase in pause or loss of work. The only significant pause
difference at the 0.05 level was at 4 GiB and 10 MiB/s. There the
patched median was 2.70% lower. The earlier comparison at that rate
had found a 2.71% increase. The direction did not persist. In the
alternating test the patched build was slower in 11 of 30 pairs.
The observed differences do not establish a repeatable regression.

The three-vCPU run also included 30 ordinary saves per build and
size at 50 MiB/s. All 180 images passed. At 1 GiB the median pause
was 562.26 ms on Base and 553.37 ms on Off (p = 0.449). At 4 GiB it
was 10,208.55 ms and 10,034.26 ms (p = 0.213). At 256 MiB it rose
from 133.16 ms to 152.22 ms (+14.31%, p < 0.001). The 30 alternating
pairs below retest this last case on the same three vCPUs. All 60
images passed. The increase did not recur at p < 0.05.

| MiB | MiB/s | Base ms | Off ms | Pause p | Paired delta | Base work | Off work | Work p |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 50 | 160.62 | 164.59 | 0.423 | +1.84% | 50.02 | 50.01 | 0.901 |

### Work without a checkpoint

This test and the next two sections use the earlier runtime, `891505a84711`.

I alternated the base and patched releases in 36 pairs per workload.
Each trial started a fresh sandbox with CPUs 0–2 and 4–6, the same
three-CPU quota, a 128 MiB arena and a writer set to 8,192 MiB/s to
saturate it. The concurrent workload also exercised the exactness
paths, including io_uring. After 0.5 s of warmup I measured the
writer, established TCP stream and cgroup CPU time for two seconds,
then verified the entire arena. All 144 sources passed. None reported
CPU throttling.

| Workload | Base MiB/s | Off MiB/s | Rate p | Base CPU s/s | Off CPU s/s | Base ready ms | Off ready ms |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Random writer | 1,921.4 | 1,915.9 | 0.484 | 1.194 | 1.195 | 240.5 | 239.8 |
| Concurrent writers | 245.7 | 242.6 | 0.767 | 2.226 | 2.227 | 261.3 | 261.2 |

The columns are medians. Ready includes starting runsc and initializing
the arena. Neither workload showed a significant change in throughput.
CPU use, startup time and TCP rate also had no significant difference
at the 0.05 level (all p ≥ 0.165). These results cannot exclude small
regressions.

### Go benchmarks with pre-copy off

I ran the pgalloc save and checkpoint file benchmarks in 48 alternating
pairs on CPUs 0–2 with `GOMAXPROCS=3` and `-test.benchmem`. The save
benchmarks used one iteration per run on 256 MiB. The temporary directory
was on tmpfs. The file benchmarks used five iterations per run on ordinary
wire checkpoints from separate 16 MiB workloads. Each benchmark used the
corresponding release's checkpoint and passed its round-trip test.
Time and allocation counts are medians. The p values are for time per
operation from `benchstat`.

| Go benchmark | Base ms | Off ms | p | Base allocs/op | Off allocs/op |
| --- | --- | --- | --- | --- | --- |
| `SaveToCommittedZeroPages/resume` | 104.121 | 102.905 | 0.103 | 9654 | 9654 |
| `SaveToCommittedZeroPages/exit-after-saving` | 38.283 | 37.741 | 0.115 | 9185 | 9185 |
| `SaveToDiskBacked/file=memfd/written=1pct` | 2.512 | 2.488 | 0.980 | 1537 | 1537 |
| `SaveToDiskBacked/file=memfd/written=100pct` | 12.004 | 11.951 | 0.962 | 68 | 68 |
| `SaveToDiskBacked/file=tempdir/written=1pct` | 2.518 | 2.527 | 0.870 | 1537 | 1537 |
| `SaveToDiskBacked/file=tempdir/written=100pct` | 12.011 | 11.884 | 0.433 | 68 | 61 |
| `CheckpointFile/DecodeGC` | 10.425 | 10.383 | 0.552 | 35151 | 35152 |
| `CheckpointFile/Decode` | 8.673 | 8.621 | 0.773 | 35148 | 35148 |
| `CheckpointFile/Encode` | 2.120 | 2.084 | 0.796 | 469 | 469 |
| `CheckpointFile/DecodeStatefile` | 8.737 | 8.855 | 0.773 | 35146 | 35146 |
| `CheckpointFile/EncodeStatefile` | 2.452 | 2.447 | 0.997 | 577 | 577 |

The geometric mean of these times fell 0.57%. None of the 11 time
comparisons reached p < 0.05. Nine median allocation counts were
identical. The fully written temporary file case had seven fewer
allocations per operation (p = 0.424). `DecodeGC` had one additional
allocation per operation (p = 0.023), with no significant change in
allocated bytes (p = 0.217). These are nominal p values without
correction for multiple comparisons. The input state files differed
by 31 bytes. Both pages files were 17,035,264 bytes and both metadata
files were 675 bytes. In the x86-64 pgalloc test binary the compiler
inlined the flag check in `Allocate`, `CopyFrom` and
`decommitOrManuallyZero`. The branch skips the log update when the
flag is clear.

## Huge page cost

The host policy was `madvise` for transparent huge pages and `never`
for shmem. To measure actual huge mappings, I built two experimental
releases with `MemoryFileOpts.ExpectHugepages` enabled. Only the second
variant expanded the isolated and marked region to 2 MiB on a huge PMA.
I requested `MADV_COLLAPSE` through a separate read-only alias of the
application file, without changing host policy. I checked the stub's
`ShmemPmdMapped` in `/proc/<pid>/smaps` before every trial. The first
setup attempt had 278 MiB mapped this way and stopped before timing
because it was below the 512 MiB minimum. I stopped the Bazel server
and allowed up to eight collapse attempts during setup. All 56 fresh
guests met the minimum on the first attempt. They started with
904–1,026 MiB of huge mappings, including mappings outside the arena.
These experimental changes are absent from the runtime patches.

The workload was 1 GiB at 50 MiB/s with tmpfs staging and images.
The sandbox had affinity to CPUs 0–2 and the driver to 3 and 7.
There was no additional cgroup quota in this experiment. I alternated
24 pairs of fresh sandboxes with `-precopy-max-rounds=1` and
`-precopy-final-bytes=0`. Every probe ended at the round limit.
Total measures command time through that rejection. Collection measures
the first incremental collection RPC. Dirty is the size of its write
set. Two separate pairs sampled the stub 360 ms into the first pass.
The PMD columns show MiB mapped with huge page table entries before and
during that pass. The VMA count covers the application file in the stub.
Each sampled process started with 39 such VMAs. All figures are medians.
Two more pairs used the default limits to test full saves.

| PMA window | Trials | Total ms | Collection ms | Dirty MiB | Writer MiB/s | Before PMD MiB | During PMD MiB | During VMAs | Full OK / abort |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 64 KiB | 24 | 1048.1 | 22.5 | 281.9 | 49.9 | 908.0 | 396.0 | 1102.0 | 2 / 0 |
| 2 MiB | 24 | 1331.4 | 2.4 | 1014.4 | 50.0 | 908.0 | 886.0 | 47.5 | 0 / 2 |

With 2 MiB windows, collection time fell 89.17% and sandbox CPU
time fell from 0.985 to 0.610 CPU seconds. The stub retained more
huge mappings. The first write set rose from 281.9 to 1,014.4 MiB,
driver CPU time rose from 1.071 to 1.379 CPU seconds and the
one-round test took 27.04% longer (all five comparisons p < 0.001).
The writer ran at 49.88 and 50.00 MiB/s respectively.

The two full saves with 64 KiB windows finished in four and three
rounds. They restored correctly with source pauses of 15.52 and
30.79 ms. Both 2 MiB trials reported about 1,026 MiB of writes in
the second round and exhausted all ten rounds. Their pauses were
4.47 and 4.91 ms. Both guests made progress within 14 ms of command
exit. All 56 sources passed their checks. I kept 64 KiB windows for
huge PMAs because the larger windows prevented convergence here.

## Repeated saves and mapping churn

From here through the default staging comparison, results are from
`01b05cb60b1e`, with CPUs 0–2 and 4–6 available to the sandbox.

The 1 GiB source wrote 10 MiB/s for 30 minutes. All 180 pre-copy
saves to tmpfs succeeded. Starts were within 266 ms of the ten-second
schedule. The last command ended 1,792.02 seconds after the first
started. After the last interval the source passed the TCP and ledger
checks with 262,144 pages, 4,608,793 writes and zero errors. The worst
pause in this run was 33.83 ms.

| Before save | First | Median 1–30 | Median 31–60 | Median 61–90 | Median 91–120 | Median 121–150 | Median 151–180 | Last | Max |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Application MiB | 1026.22 | 1026.22 | 1026.22 | 1026.22 | 1026.22 | 1026.22 | 1026.22 | 1026.22 | 1026.22 |
| Anonymous MiB | 7.02 | 11.40 | 12.38 | 11.84 | 11.91 | 12.27 | 12.01 | 11.99 | 14.69 |
| Cgroups MiB | 1042.82 | 1049.36 | 1051.53 | 1053.71 | 1055.68 | 1058.67 | 1060.90 | 1061.74 | 1062.80 |
| Open FDs | 240 | 240 | 240 | 240 | 240 | 240 | 240 | 240 | 240 |
| Stub maps | 316 | 200 | 200 | 200 | 200 | 200 | 200 | 200 | 316 |
| Processes | 6 | 6 | 6 | 6 | 6 | 6 | 6 | 6 | 6 |

The final snapshot after 30 minutes had 192 stub mappings, 240 open FDs
and 11.11 MiB of anonymous resident memory. The application file stayed
at 1,076,072,448 bytes. Anonymous memory warmed up and fluctuated. The
cgroup totals include growing test logs on tmpfs. Between saves 99 and
176 the two cgroups' combined `shmem` rose by 6,074,368 bytes. Allocated
bytes of `app.log` and the Sentry boot log grew by exactly that amount.
At all three spot checks (98, 99 and 176), subtracting these two logs
left 1,076,346,880 bytes of `shmem`. These readings show no sustained
growth in sandbox resources attributable to these saves.

### Forks and mapping churn

The exactness workload exhibits different behavior. I repeated it for
four minutes per build with a 1 GiB arena and 8 MiB/s of writes, saving
every ten seconds and checking each restore. This workload continually
forks, runs new programs, calls `MADV_DONTNEED`, moves mappings and
tears down pages. It is separate from the steady-write soak above.
All 72 restores and all three sources passed.

| Save | Images checked | Forks | Writes | Stub maps at start | Stub maps at end | Open FDs at start | Open FDs at end | Last memfd MiB | Last restored maps |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| base | 24 | 4,256 | 437,397 | 1,177 | 189,689 | 720 | 720 | 1026.80 | 189,720 |
| ordinary | 24 | 4,272 | 438,372 | 1,146 | 190,017 | 720 | 720 | 1026.66 | 190,084 |
| pre | 24 | 4,616 | 475,234 | 1,158 | 45,861 | 720 | 720 | 1026.81 | 207,144 |

Here `base` and `ordinary` are ordinary saves on the original and patched
builds. `pre` uses pre-copy. The table shows source counts before
attempts 1 and 24, guest counters in the last restored image, and the
last restored stub count after touching all pages. These sources ran
for equal wall time. The shorter pauses let the pre-copy guest perform
more work. The last restores had about 434, 434 and 436 stub mappings
per 1,000 writes, respectively.

There is substantial mapping growth under churn even on the base
revision. Source anonymous memory also rose from 8–9 MiB to 28–33 MiB.
The pre-copy source had fewer resident mappings before the last save.
That did not prevent high counts after the full restore check. This
experiment does not establish a bound on long-term fragmentation under
churn. Deployments with frequent mapping changes should watch this
separately from checkpoint leaks.

## Cost of keeping committed zeros

I wrote zeros to every sixteenth page and pseudorandom bytes to the
others. Each size used a fresh source and one split checkpoint per mode
on the patched build. These are logical sizes of all image files in
MiB. Loaded is the application's memfd allocation after background load
completed and before the checker touched the arena.

| MiB | Ordinary image MiB | Pre image MiB | Increase MiB | Loaded ordinary MiB | Loaded pre MiB | Increase MiB |
| --- | --- | --- | --- | --- | --- | --- |
| 256 | 240.915 | 256.786 | 15.871 | 240.719 | 256.719 | 16.000 |
| 1024 | 962.857 | 1026.282 | 63.426 | 962.215 | 1026.215 | 64.000 |
| 4096 | 3850.638 | 4104.283 | 253.645 | 3848.215 | 4104.215 | 256.000 |

All six images passed. The larger loaded footprints match the 6.25%
of the arena that was zero. The ordinary image has more page metadata
because the omitted zeros split its extents. For example, on the 4 GiB
workload `pages_meta.img` was 2,474,423 bytes for ordinary save and 587
bytes for pre-copy. Once the checker accessed every page, the two
restored application files had equal allocated sizes at each scale.

## Default staging on the image volume

This is a separate check of the default `<image-path>.precopy` path.
Both the anonymous staging file and the new image were on the same
EBS filesystem. There was one attempt per row. The main timing comparison
uses tmpfs staging. Rounds counts completed live rounds.

| MiB | MiB/s | Result | Wall s | Pause ms | First pass s | Rounds | Peak disk MiB | Restore errors |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 256 | 0 | OK | 1.46 | 16.3 | 0.19 | 1 | 257.8 | 0 |
| 256 | 50 | OK | 1.62 | 14.5 | 0.22 | 3 | 258.0 | 0 |
| 1024 | 0 | OK | 9.57 | 13.8 | 0.81 | 1 | 1027.4 | 0 |
| 1024 | 50 | OK | 9.86 | 19.2 | 0.79 | 5 | 1027.6 | 0 |
| 4096 | 0 | timeout | 60.29 | 11.9 | 18.83 | 1 | 4105.5 | – |
| 4096 | 50 | timeout | 60.33 | 20.6 | 18.34 | 1 | 4104.2 | – |

The 4 GiB idle command ran out of time while packing after resume.
The 50 MiB/s command ran out of time in the second live round before
the cut. Neither published an image. The original TCP streams and
workloads progressed within 31 and 34 ms of the respective errors.
Both sources then passed a full check of 1,048,576 pages. This storage
configuration **misses the 4 GiB completion target** at the default
timeout. On a bandwidth-limited volume, use a separate fast staging
filesystem with room for the application data. A tmpfs of this size
requires corresponding host memory.

## Assumptions and differences from the code map

* The base is `ab42d66e6090`. The default checkpoint compression is
  `CompressionLevelNone` in `pkg/state/statefile/statefile.go`, despite
  the older comment on `CheckpointCompression`. The default for excluding
  committed zero pages is true. Pre-copy ignores the exclusion flag only for
  application memory. It does not try to deduplicate committed zeros.
* `runsc/boot/restore.go` also contains the save path. The only functional
  hunk there is in `saveWithOpts`. No image decoder, restore RPC, version
  check, page ordering, protobuf version or on-disk format changes.
  The new FD pair and page plan are local to one save. The plan is never
  an input to restore. The ordinary writer uses both `ReleaseFD` and
  `dup` for incoming descriptors, depending on the file.
* A write flag on a PMA is transient. An unflagged PMA can still be
  writable during the first pass only if covered by the pending part of
  the log or by an explicit mark. A newly allocated anonymous translation
  is already covered by `Allocate`. File translations must start protected.
  A fork can register a child after a collection has taken its registry
  snapshot. The child has no live mappings yet and starts protected in
  that case. The registry includes memory managers under construction.
  `Kernel.Start` registers existing task and pending exec images before
  starting task goroutines, including after a restore.
* The hot inactive write marks test an atomic flag. Some bookkeeping
  necessarily runs before a save is requested. Memory managers register
  and unregister, pins are counted until unpin, and packet rings register
  on first delivery. PMA permission and merge checks include a bit.
  The write log, lease, protection passes, plan and outside copier run
  only on request. Stopping drops the log immediately. Surviving protected
  mappings regain write access on demand. The first stale write fault
  in a VMA clears stale tracking bits in that VMA in one pass.
* `MapInternal` does not enforce read-only views. The audit found an
  additional write in `loader.PrepareVDSO` and a writable prefix on a
  partial translation. The base's `updateCq` has no callers. The active
  io_uring path writes through `sharedBuffer`. The submission entries are
  written by the application. The sequence-counter swap on a VDSO update
  can also modify the page on an error return.
* The main memory file is the regular, seekable application memfd. The
  copy relies on monotonically growing file size and on reliable
  `SEEK_DATA` for this backing. Known-committed accounting is refreshed
  while live to reduce the amount of seeking in the cut. The cut fails
  if it cannot safely use the metadata-only path. Large decommits, device
  activity or a very fragmented address space can still prevent convergence.
  Live collections report page-level decommits as well as rounded writes.
  The final collection expands only the rounded set. Exceptionally
  fragmented live replies can exceed the existing 64 MiB JSON message
  limit in `pkg/urpc` and fail the save.
* The split root path matches the container **name** in the spec. The
  harness supplies `io.kubernetes.cri.container-name=worker`. Its writable
  root file is on the self-overlay's upper layer. A focused test exercises
  the gofer cache directly. The TCP check covers a bidirectional established
  connection in one sandbox, with the default netstack. It cannot establish
  behavior for an off-host peer or a host network.
* The driver has the same local authority as a normal checkpoint command.
  A save uses one dedicated image path. Keep other writers and consumers
  away from that path until the command returns. A driver killed before the
  cut can leave tracking until the last progress lease expires. A driver
  killed during the cut cannot prevent that RPC from completing. After
  resume, loss of the driver can leave an unpublished workspace. A retry
  with the same layout removes incomplete `pending` files. A leftover
  `publishing` directory needs the recovery check described above.
* The ordinary lifecycle CPU policy still runs in the checkpoint client.
  A supervisor that configures a separate lifecycle cgroup quota must
  handle the death of that client during the quota change. The lease
  controls write tracking only. The benchmark supervisor moves the
  sandbox back to the application group even when the command fails.
* The checkpoint RPC reports completion of the cut to the Sentry and
  starts ordinary resume work. For a pre-copy image, a successful
  `runsc checkpoint` exit is the indication that packing and publication
  finished. In-sandbox waiters do not observe a later driver failure.
* The ordinary `-save-restore-exec-argv` lifecycle is unchanged. If a
  hook quiesces an application and a later step of the cut fails, the
  kernel can resume without running the paired post-resume hook. The
  measurements used no application hooks. A hook that requires a
  matching resume action needs its own failure recovery.
