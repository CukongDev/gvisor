// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Checkpoint workload. SIGUSR1 drains the in-flight writes and checks all
// pages against their independent generation ledger. Every overwrite checks
// the preceding generation too, including writes just after a restore.

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ipc.h>
#include <sys/mman.h>
#include <sys/ptrace.h>
#include <sys/shm.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#include <atomic>
#include <initializer_list>
#include <memory>
#include <new>
#include <utility>

#include "test/util/io_uring_util.h"

namespace {

constexpr int kPage = 4096;
constexpr int64_t kMs = 1000000;
constexpr uint64_t kExtraIndex = 1ULL << 48;

[[noreturn]] void Fail(const char* where) {
  dprintf(1, "ERROR %s errno=%d (%s)\n", where, errno, strerror(errno));
  _exit(96);
}

void Check(bool ok, const char* where) {
  if (!ok) Fail(where);
}

int64_t Now(clockid_t id = CLOCK_MONOTONIC) {
  timespec ts;
  Check(clock_gettime(id, &ts) == 0, "clock_gettime");
  return static_cast<int64_t>(ts.tv_sec) * 1000000000 + ts.tv_nsec;
}

void SleepUntil(int64_t ns) {
  timespec ts = {ns / 1000000000, ns % 1000000000};
  int rc;
  do {
    rc = clock_nanosleep(CLOCK_MONOTONIC, TIMER_ABSTIME, &ts, nullptr);
  } while (rc == EINTR);
  Check(rc == 0, "clock_nanosleep");
}

void* Map(size_t size, int flags, int fd = -1) {
  void* p = mmap(nullptr, size, PROT_READ | PROT_WRITE,
                 flags | (fd < 0 ? MAP_ANONYMOUS : 0), fd, 0);
  Check(p != MAP_FAILED, "mmap");
  return p;
}

uint64_t Mix(uint64_t x) {
  x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9ULL;
  x = (x ^ (x >> 27)) * 0x94d049bb133111ebULL;
  return x ^ (x >> 31);
}

struct Page {
  uint64_t index;
  uint64_t generation;
  uint64_t checksum;
  uint64_t data[kPage / 8 - 3];
};
static_assert(sizeof(Page) == kPage);

uint64_t Digest(const Page& page) {
  uint64_t sum = Mix(page.index) ^ Mix(page.generation);
  for (uint64_t word : page.data) {
    sum = (sum << 7 | sum >> 57) ^ word;
  }
  return sum;
}

void Fill(Page* page, uint64_t index, uint64_t generation) {
  page->index = index;
  page->generation = generation;
  uint64_t x = Mix(index) ^ Mix(generation + 0x27262abc);
  for (uint64_t& word : page->data) {
    x += 0x9e3779b97f4a7c15ULL;
    word = Mix(x);
  }
  page->checksum = Digest(*page);
}

enum Region {
  kPipe,
  kSocket,
  kTmp,
  kRing,
  kShmFile,
  kRoot,
  kAnonA,
  kAnonB,
  kFileA,
  kFileB,
  kSysVA,
  kSysVB,
  kCow,
  kFork,
  kSoleOwner,
  kExec,
  kProc,
  kPtrace,
  kProtect,
  kRemap,
  kChurn,
  kRegionCount
};

// The ledger is separate from the pages it describes. Each entry has a
// single writer. The parent waits for all writers before the final check.
struct Control {
  std::atomic<bool> stop;
  std::atomic<uint64_t> errors;
  std::atomic<uint64_t> writes;
  std::atomic<uint64_t> forks;
  std::atomic<uint64_t> echoes;
  uint64_t ledger[kRegionCount];
};

Control* control;
std::atomic<bool> verify;
bool exact;
size_t count;
int rate;
Page* pages;
uint64_t* generations;
Page* slots[kRegionCount];
int files[kRegionCount];

void Verify(const Page& page, uint64_t index, uint64_t generation) {
  if (generation == 0) {
    static const Page zero = {};
    if (memcmp(&page, &zero, kPage) == 0) return;
  } else if (page.index == index && page.generation == generation &&
             page.checksum == Digest(page)) {
    return;
  }
  if (control->errors.fetch_add(1) < 8) {
    dprintf(1, "MISMATCH index=%llu expected=%llu got=%llu:%llu\n",
            static_cast<unsigned long long>(index),
            static_cast<unsigned long long>(generation),
            static_cast<unsigned long long>(page.index),
            static_cast<unsigned long long>(page.generation));
  }
}

uint64_t SlotIndex(Region region) {
  // The ring reads the most recent generation of the tmpfs file.
  return kExtraIndex + (region == kRing ? kTmp : region);
}

void CheckSlot(Region region) {
  Verify(*slots[region], SlotIndex(region), control->ledger[region]);
}

void Modify(Region region) {
  CheckSlot(region);
  uint64_t next = control->ledger[region] + 1;
  Fill(slots[region], kExtraIndex + region, next);
  control->ledger[region] = next;
}

void* Writer(void*) {
  uint64_t random = 1, sequence = 0;
  int64_t deadline = Now();
  unsigned credit = 0;
  while (!control->stop.load()) {
    // Issue one millisecond of work at a time. Do not replay a long pause
    // as an artificial burst after the sandbox resumes.
    credit += rate * 256;
    for (; credit >= 1000; credit -= 1000) {
      random = Mix(random + 1);
      size_t i = random % count;
      if (exact && (sequence & 1)) i = (sequence / 2) % count;
      // In the rate test, touch each page with a write first. Exchange the
      // index with its expected value so this also checks the old index.
      // Read-before-write adds a second fault on an unmapped page.
      if (!exact && generations[i]) {
        Check(__atomic_exchange_n(&pages[i].index, i, __ATOMIC_RELAXED) == i,
              "page index");
      }
      Verify(pages[i], i, generations[i]);
      if (exact && sequence % 16 == 0) {
        Check(madvise(pages + i, kPage, MADV_DONTNEED) == 0, "MADV_DONTNEED");
      }
      uint64_t next = generations[i] + 1;
      Fill(pages + i, i, next);
      generations[i] = next;
      control->writes.fetch_add(1);
      ++sequence;
    }
    deadline += kMs;
    const int64_t now = Now();
    if (now > deadline + 100 * kMs) deadline = now;
    if (deadline > now) SleepUntil(deadline);
  }
  return nullptr;
}

void* Pulse(void*) {
  for (;;) {
    const int64_t deadline = Now() + 5 * kMs;
    SleepUntil(deadline);
    const int64_t late = Now() - deadline;
    printf("P %lld %lld %llu %llu\n",
           static_cast<long long>(Now(CLOCK_REALTIME)),
           static_cast<long long>(late),
           static_cast<unsigned long long>(control->writes.load()),
           static_cast<unsigned long long>(control->echoes.load()));
  }
}

int tcp[2];

void Connect() {
  int listener = socket(AF_INET, SOCK_STREAM, 0);
  tcp[0] = socket(AF_INET, SOCK_STREAM, 0);
  sockaddr_in addr = {};
  addr.sin_family = AF_INET;
  addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
  socklen_t len = sizeof(addr);
  auto* sa = reinterpret_cast<sockaddr*>(&addr);
  Check(bind(listener, sa, len) == 0 && listen(listener, 1) == 0 &&
            getsockname(listener, sa, &len) == 0 &&
            connect(tcp[0], sa, len) == 0,
        "connecting TCP loopback");
  tcp[1] = accept(listener, nullptr, nullptr);
  Check(tcp[1] >= 0, "accept");
  close(listener);
  int one = 1;
  for (int fd : tcp) {
    Check(setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one)) == 0,
          "TCP_NODELAY");
  }
}

void Echo() {
  const uint64_t sent = control->echoes.load() + 1;
  for (int i = 0; i < 2; ++i) {
    uint64_t received;
    Check(send(tcp[i], &sent, sizeof(sent), MSG_NOSIGNAL) == sizeof(sent) &&
              recv(tcp[1 - i], &received, sizeof(received), MSG_WAITALL) ==
                  sizeof(received) &&
              received == sent,
          "TCP echo");
  }
  control->echoes.store(sent);
}

void* EchoLoop(void*) {
  while (!control->stop.load()) {
    Echo();
    usleep(10000);
  }
  return nullptr;
}

void MakeFile(Region r, const char* path, int n = 1) {
  int fd = open(path, O_CREAT | O_TRUNC | O_RDWR, 0600);
  Check(fd >= 0 && ftruncate(fd, n * kPage) == 0, path);
  files[r] = fd;
  Page page;
  Fill(&page, kExtraIndex + r, 1);
  Check(pwrite(fd, &page, kPage, 0) == kPage, "initial pwrite");
  slots[r] = static_cast<Page*>(Map(n * kPage, MAP_SHARED, fd));
  if (n == 2) slots[r + 1] = slots[r] + 1;
}

void PrepareShared() {
  MakeFile(kTmp, "/tmp/pages");
  MakeFile(kShmFile, "/dev/shm/pages");
  MakeFile(kRoot, "/root-pages");
  MakeFile(kFileA, "/tmp/twin", 2);
  MakeFile(kExec, "/tmp/exec");
  slots[kAnonA] = static_cast<Page*>(Map(2 * kPage, MAP_SHARED));
  slots[kAnonB] = slots[kAnonA] + 1;
  int shmid = shmget(IPC_PRIVATE, 2 * kPage, IPC_CREAT | 0600);
  Check(shmid >= 0, "shmget");
  slots[kSysVA] = static_cast<Page*>(shmat(shmid, nullptr, 0));
  Check(slots[kSysVA] != reinterpret_cast<void*>(-1), "shmat");
  Check(shmctl(shmid, IPC_RMID, nullptr) == 0, "shmctl");
  slots[kSysVB] = slots[kSysVA] + 1;
  for (int i = 0; i < kRegionCount; ++i) {
    if (!slots[i]) {
      const bool shared = i == kFork || i == kPtrace || i == kProc;
      slots[i] =
          static_cast<Page*>(Map(kPage, shared ? MAP_SHARED : MAP_PRIVATE));
    }
    Fill(slots[i], SlotIndex(static_cast<Region>(i)), 1);
    control->ledger[i] = 1;
  }
}

void WaitChild(pid_t pid) {
  int status;
  Check(waitpid(pid, &status, 0) == pid && WIFEXITED(status) &&
            WEXITSTATUS(status) == 0,
        "child failed");
}

// Each fork breaks COW in the child. After waitpid the parent has the
// remaining reference to its own page. The child also writes a shared
// mapping, then executes a fresh image with an inherited file.
void ForkLoop() {
  char fd[32];
  snprintf(fd, sizeof(fd), "%d", files[kExec]);
  while (!control->stop.load()) {
    int64_t next = Now() + 50 * kMs;
    CheckSlot(kExec);
    CheckSlot(kSoleOwner);
    pid_t child = fork();
    Check(child >= 0, "churn fork");
    if (child == 0) {
      Modify(kFork);
      Fill(slots[kSoleOwner], kExtraIndex + kSoleOwner, 991);
      Verify(*slots[kSoleOwner], kExtraIndex + kSoleOwner, 991);
      execl("/app", "/app", "exec", fd, nullptr);
      Fail("execve");
    }
    WaitChild(child);
    ++control->ledger[kExec];
    CheckSlot(kExec);
    Modify(kSoleOwner);
    control->forks.fetch_add(1);
    SleepUntil(next);
  }
  CheckSlot(kSoleOwner);
  _exit(0);
}

void SharedWriter() {
  uint64_t cow = 1;
  while (!control->stop.load()) {
    Modify(kAnonB);
    Modify(kFileB);
    Modify(kSysVB);
    Verify(*slots[kCow], kExtraIndex + kCow, cow);
    Fill(slots[kCow], kExtraIndex + kCow, cow + 1);
    ++cow;
    usleep(2000);
  }
  Verify(*slots[kCow], kExtraIndex + kCow, cow);
  _exit(0);
}

int pipe_fd[2], socket_fd[2], mem_fd;
pid_t tracer_child, shared_child, fork_child;

void BeginExtraWriters() {
  // Fork the small address spaces before allocating the large ledger arena.
  fork_child = fork();
  Check(fork_child >= 0, "fork loop");
  if (fork_child == 0) ForkLoop();
  shared_child = fork();
  Check(shared_child >= 0, "fork shared");
  if (shared_child == 0) SharedWriter();

  tracer_child = fork();
  Check(tracer_child >= 0, "fork tracee");
  if (tracer_child == 0) {
    Check(mprotect(slots[kProc], kPage, PROT_READ) == 0 &&
              mprotect(slots[kPtrace], kPage, PROT_READ) == 0,
          "read-only tracee");
    Check(ptrace(PTRACE_TRACEME, 0, nullptr, nullptr) == 0, "TRACEME");
    raise(SIGSTOP);
    _exit(0);
  }
  int status;
  Check(waitpid(tracer_child, &status, 0) == tracer_child && WIFSTOPPED(status),
        "tracee stop");
  char path[64];
  snprintf(path, sizeof(path), "/proc/%d/mem", tracer_child);
  mem_fd = open(path, O_WRONLY);
  Check(mem_fd >= 0, "open proc mem");
  Check(
      pipe(pipe_fd) == 0 && socketpair(AF_UNIX, SOCK_DGRAM, 0, socket_fd) == 0,
      "pipe and socketpair");
}

std::unique_ptr<gvisor::testing::IOUring> ring;
gvisor::testing::IOUringParams ring_params;

void InitRing() {
  auto result = gvisor::testing::IOUring::InitIOUring(1, ring_params);
  if (result.ok()) {
    ring = std::move(result).ValueOrDie();
    printf("IOURING 0\n");
  } else {
    const int error = result.error().errno_value();
    Check(error == ENOSYS, "io_uring_setup");
    printf("IOURING %d\n", error);
  }
}

void RingRead() {
  CheckSlot(kRing);
  iovec vec = {slots[kRing], kPage};
  auto* sqe = ring->get_sqes();
  *sqe = {};
  sqe->opcode = IORING_OP_READV;
  sqe->fd = files[kTmp];
  sqe->addr = reinterpret_cast<uintptr_t>(&vec);
  sqe->len = 1;
  sqe->user_data = control->ledger[kTmp];
  ring->get_sq_array()[0] = 0;
  const uint32_t tail = ring->load_sq_tail();
  ring->store_sq_tail(tail + 1);
  // SIGUSR1 can interrupt the call before it consumes the submission.
  // Retry that entry without publishing it a second time.
  int submitted;
  do {
    submitted = ring->Enter(1, 1, IORING_ENTER_GETEVENTS, nullptr);
  } while (submitted == -1 && errno == EINTR && ring->load_sq_head() == tail);
  Check(submitted == 1 && ring->load_sq_head() == tail + 1, "io_uring_enter");
  const uint32_t head = ring->load_cq_head();
  Check(ring->load_cq_tail() == head + 1, "completion count");
  const auto& cqe = ring->get_cqes()[head % ring_params.cq_entries];
  Check(cqe.res == kPage && cqe.user_data == control->ledger[kTmp],
        "readv completion");
  ring->store_cq_head(head + 1);
  control->ledger[kRing] = control->ledger[kTmp];
}

void CopyOuts() {
  for (Region r : {kPipe, kSocket, kProc, kTmp, kShmFile, kRoot}) {
    CheckSlot(r);
    Page page;
    uint64_t next = control->ledger[r] + 1;
    Fill(&page, kExtraIndex + r, next);
    if (r == kPipe) {
      Check(write(pipe_fd[1], &page, kPage) == kPage &&
                read(pipe_fd[0], slots[r], kPage) == kPage,
            "pipe read");
    } else if (r == kSocket) {
      iovec vec = {slots[r], kPage};
      msghdr msg = {};
      msg.msg_iov = &vec;
      msg.msg_iovlen = 1;
      Check(send(socket_fd[0], &page, kPage, 0) == kPage &&
                recvmsg(socket_fd[1], &msg, 0) == kPage,
            "recvmsg");
    } else if (r == kProc) {
      Check(pwrite(mem_fd, &page, kPage,
                   reinterpret_cast<uintptr_t>(slots[r])) == kPage,
            "proc mem write");
    } else {
      Check(pwrite(files[r], &page, kPage, 0) == kPage, "pwrite");
      Check(munmap(slots[r], kPage) == 0, "unmap file");
      slots[r] = static_cast<Page*>(Map(kPage, MAP_SHARED, files[r]));
    }
    control->ledger[r] = next;
  }
  if (ring) RingRead();
  CheckSlot(kPtrace);
  Page p = *slots[kPtrace];
  ++p.generation;
  p.checksum = Digest(p);
  Check(ptrace(PTRACE_POKEDATA, tracer_child, &slots[kPtrace]->generation,
               p.generation) == 0 &&
            ptrace(PTRACE_POKEDATA, tracer_child, &slots[kPtrace]->checksum,
                   p.checksum) == 0,
        "POKEDATA");
  control->ledger[kPtrace] = p.generation;
}

void MappingWrites() {
  for (Region r : {kCow, kAnonA, kFileA, kSysVA}) Modify(r);
  Check(mprotect(slots[kProtect], kPage, PROT_READ) == 0, "protect read");
  CheckSlot(kProtect);
  Check(mprotect(slots[kProtect], kPage, PROT_READ | PROT_WRITE) == 0,
        "protect write");
  Modify(kProtect);

  void* dest = Map(kPage, MAP_PRIVATE);
  Check(mremap(slots[kRemap], kPage, kPage, MREMAP_FIXED | MREMAP_MAYMOVE,
               dest) == dest,
        "mremap");
  slots[kRemap] = static_cast<Page*>(dest);
  Modify(kRemap);

  CheckSlot(kChurn);
  Check(munmap(slots[kChurn], kPage) == 0, "munmap");
  slots[kChurn] = static_cast<Page*>(Map(kPage, MAP_PRIVATE));
  uint64_t next = control->ledger[kChurn] + 1;
  Fill(slots[kChurn], kExtraIndex + kChurn, next);
  control->ledger[kChurn] = next;
}

void StopExtraWriters() {
  WaitChild(shared_child);
  WaitChild(fork_child);
  Check(ptrace(PTRACE_CONT, tracer_child, nullptr, nullptr) == 0,
        "continue tracee");
  WaitChild(tracer_child);
  for (int i = 0; i < kRegionCount; ++i) {
    // Only the fork loop can check its private sole-owner page.
    if (i != kSoleOwner) CheckSlot(static_cast<Region>(i));
  }
}

int ExecWrite(int fd) {
  auto* p = static_cast<Page*>(Map(kPage, MAP_SHARED, fd));
  Check(p->index == kExtraIndex + kExec && p->checksum == Digest(*p),
        "exec data");
  Fill(p, kExtraIndex + kExec, p->generation + 1);
  return 0;
}

}  // namespace

int main(int argc, char* argv[]) {
  if (argc == 3 && strcmp(argv[1], "exec") == 0)
    return ExecWrite(atoi(argv[2]));
  if (argc != 4 || getpagesize() != kPage) {
    fprintf(stderr,
            "usage: %s exact|rate|zeros MiB MiB/s (4 KiB pages required)\n",
            argv[0]);
    return 2;
  }
  setbuf(stdout, nullptr);
  exact = strcmp(argv[1], "exact") == 0;
  const bool zeros = strcmp(argv[1], "zeros") == 0;
  count = static_cast<size_t>(atoi(argv[2])) * 256;
  rate = atoi(argv[3]);
  Check(count > 0 && rate >= 0, "arguments");
  control = new (Map(sizeof(Control), MAP_SHARED)) Control{};
  if (exact) {
    PrepareShared();
    BeginExtraWriters();
  }
  pages = static_cast<Page*>(Map(count * kPage, MAP_PRIVATE));
  generations =
      static_cast<uint64_t*>(Map(count * sizeof(uint64_t), MAP_PRIVATE));
  for (size_t i = 0; i < count; ++i) {
    if (zeros && i % 16 == 0) {
      memset(pages + i, 0, kPage);
    } else {
      Fill(pages + i, i, 1);
      generations[i] = 1;
    }
  }
  signal(SIGUSR1, [](int) { verify.store(true); });
  Connect();
  Echo();
  pthread_t pulse, writer, echo;
  Check(pthread_create(&pulse, nullptr, Pulse, nullptr) == 0, "pulse thread");
  Check(pthread_create(&echo, nullptr, EchoLoop, nullptr) == 0, "TCP thread");
  if (rate)
    Check(pthread_create(&writer, nullptr, Writer, nullptr) == 0,
          "writer thread");

  if (exact) {
    InitRing();
    CopyOuts();
    MappingWrites();
  }
  printf("READY %zu\n", count);
  while (!verify.load()) {
    if (exact) {
      CopyOuts();
      MappingWrites();
    }
    usleep(exact ? 3000 : 10000);
  }
  control->stop = true;
  if (rate) Check(pthread_join(writer, nullptr) == 0, "join writer");
  Check(pthread_join(echo, nullptr) == 0, "join echo");
  if (exact) StopExtraWriters();
  // A stale page and a stale ledger entry can agree. Cross-check the
  // ledger against the separate count of completed overwrites as well.
  uint64_t writes = 0;
  for (size_t i = 0; i < count; ++i) {
    Verify(pages[i], i, generations[i]);
    uint64_t initial = (zeros && i % 16 == 0) ? 0 : 1;
    Check(generations[i] >= initial, "initial generation");
    writes += generations[i] - initial;
  }
  Check(writes == control->writes.load(), "ledger count");
  Echo();
  printf("VERIFIED %zu %llu %llu %llu %llu\n", count,
         static_cast<unsigned long long>(control->errors.load()),
         static_cast<unsigned long long>(control->writes.load()),
         static_cast<unsigned long long>(control->echoes.load()),
         static_cast<unsigned long long>(control->forks.load()));
  for (;;) pause();
}
