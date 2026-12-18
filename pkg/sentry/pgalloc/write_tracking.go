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

package pgalloc

import (
	"math/bits"
	"slices"
	"time"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sync"
)

// WriteWindow is the granularity of write tracking in memory file offsets.
const WriteWindow = 64 << 10

// WriteProtector can revoke write access to application mappings of a
// MemoryFile. WriteProtect must wait for in-flight writes through the old
// mappings to finish.
type WriteProtector interface {
	// WriteProtect revokes write access to fr, or to the entire file
	// if fr is empty.
	WriteProtect(fr memmap.FileRange)
}

// WriteSnapshot describes a round of pre-copy. Written contains allocated
// ranges in the first round and modified windows in subsequent rounds.
// Freed records decommits since the last collection. Their windows are also
// in Written because the pages may have been reused or written again.
type WriteSnapshot struct {
	Size    uint64
	Written []memmap.FileRange
	Freed   []memmap.FileRange
}

// writeSet is a sparse bitmap. A word covers 4 MiB at WriteWindow granularity.
type writeSet map[uint64]uint64

func (s writeSet) add(fr memmap.FileRange, unit uint64) {
	if fr.Start >= fr.End {
		return
	}
	for first, last := fr.Start/unit, (fr.End-1)/unit; first <= last; {
		n := min(64-first%64, last-first+1)
		s[first/64] |= (uint64(1)<<n - 1) << (first % 64)
		first += n
	}
}

func appendRange(rs []memmap.FileRange, fr memmap.FileRange) []memmap.FileRange {
	if n := len(rs); n != 0 && rs[n-1].End == fr.Start {
		rs[n-1].End = fr.End
		return rs
	}
	return append(rs, fr)
}

func (s writeSet) ranges(unit uint64) []memmap.FileRange {
	keys := make([]uint64, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var rs []memmap.FileRange
	for _, k := range keys {
		for word := s[k]; word != 0; {
			start := bits.TrailingZeros64(word)
			end := start + bits.TrailingZeros64(^(word >> start))
			rs = appendRange(rs, memmap.FileRange{
				Start: (k*64 + uint64(start)) * unit,
				End:   (k*64 + uint64(end)) * unit,
			})
			word &= ^uint64(0) << end
		}
	}
	return rs
}

type writeLog struct {
	written writeSet
	freed   writeSet

	// pending covers the part of the initial snapshot that can still be
	// mapped writable. It must be protected before copying. Keep recording
	// explicit marks there too, since allocations can fill snapshot holes.
	pending memmap.FileRange
}

func newWriteLog() writeLog {
	return writeLog{written: make(writeSet), freed: make(writeSet)}
}

// writeTracker is transient. The registry includes address spaces being
// constructed by fork and exec, even before they belong to a task.
type writeTracker struct {
	// opMu serializes collections. Never hold mu across a call into mm
	// or the allocator. Both can mark writes while holding their own locks.
	opMu sync.Mutex
	mu   sync.Mutex
	// +checklocks:mu
	managers map[WriteProtector]struct{}
	// +checklocks:mu
	always map[memmap.FileRange]func()
	// +checklocks:mu
	pinnedBytes uint64
	// +checklocks:mu
	generation uint64
	// +checklocks:mu
	log writeLog
	// +checklocks:mu
	lease time.Duration
	// +checklocks:mu
	expires time.Time
	// +checklocks:mu
	timer *time.Timer

	// paused gates asynchronous writes during the cut.
	paused atomicbitops.Bool

	// Keep the hot inactive check away from the registry lock and next
	// to the MemoryFile's file and chunks fields.
	active atomicbitops.Bool
}

// RegisterWriteProtector registers a mapper before it can grant write access.
// Repeated calls for the same mapper have no effect.
func (f *MemoryFile) RegisterWriteProtector(m WriteProtector) {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.managers == nil {
		t.managers = make(map[WriteProtector]struct{})
	}
	t.managers[m] = struct{}{}
}

// UnregisterWriteProtector removes a mapper with no remaining users.
func (f *MemoryFile) UnregisterWriteProtector(m WriteProtector) {
	t := &f.tracking
	t.mu.Lock()
	delete(t.managers, m)
	t.mu.Unlock()
}

// AddAlwaysWritten registers a range that can change without a write fault.
// The writer must register before checking AsyncWritesPaused. drain must
// wait for writes that passed the check to complete.
func (f *MemoryFile) AddAlwaysWritten(fr memmap.FileRange, drain func()) {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.always == nil {
		t.always = make(map[memmap.FileRange]func())
	}
	t.always[fr] = drain
}

// AsyncWritesPaused reports whether asynchronous writes must be dropped.
func (f *MemoryFile) AsyncWritesPaused() bool {
	return f.tracking.paused.Load()
}

// PauseAsyncWrites stops asynchronous writes and waits for outstanding
// deliveries. A writer registering after the snapshot will observe paused.
func (f *MemoryFile) PauseAsyncWrites() {
	t := &f.tracking
	t.mu.Lock()
	t.paused.Store(true)
	drains := make([]func(), 0, len(t.always))
	for _, drain := range t.always {
		drains = append(drains, drain)
	}
	t.mu.Unlock()
	for _, drain := range drains {
		drain()
	}
}

// ResumeAsyncWrites allows new asynchronous writes after a cut.
func (f *MemoryFile) ResumeAsyncWrites() {
	f.tracking.paused.Store(false)
}

// RemoveAlwaysWritten unregisters a range after its last writer has stopped.
func (f *MemoryFile) RemoveAlwaysWritten(fr memmap.FileRange) {
	// Writes since the previous collection still count even if the
	// registration ends before the next collection.
	f.MarkWritten(fr)
	t := &f.tracking
	t.mu.Lock()
	delete(t.always, fr)
	t.mu.Unlock()
}

// AddPinned accounts for bytes accessible to a device. A pin racing
// pre-copy invalidates the save before the device can start writing.
func (f *MemoryFile) AddPinned(n uint64) {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pinnedBytes += n
	if t.active.Load() {
		t.stopLocked()
	}
}

// RemovePinned removes n bytes of device mappings. Pins can be split or
// merged between pin and unpin.
func (f *MemoryFile) RemovePinned(n uint64) {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	if n > t.pinnedBytes {
		panic("unbalanced memory file pins")
	}
	t.pinnedBytes -= n
}

// TrackingWrites reports whether new mappings must be write-protected.
func (f *MemoryFile) TrackingWrites() bool {
	return f.tracking.active.Load()
}

// MarkWritten records fr after a write, or before granting write access
// while holding a lock that excludes WriteProtect. Load the flag directly
// to keep the inactive path small enough to inline.
func (f *MemoryFile) MarkWritten(fr memmap.FileRange) {
	if f.tracking.active.Load() {
		f.tracking.mark(fr, false)
	}
}

func (f *MemoryFile) markFreed(fr memmap.FileRange) {
	if f.tracking.active.Load() {
		f.tracking.mark(fr, true)
	}
}

func (t *writeTracker) mark(fr memmap.FileRange, freed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.log.written != nil {
		t.log.written.add(fr, WriteWindow)
		if freed {
			t.log.freed.add(fr, uint64(hostarch.PageSize))
		}
	}
}

// +checklocks:t.mu
func (t *writeTracker) managersLocked() []WriteProtector {
	ms := make([]WriteProtector, 0, len(t.managers))
	for m := range t.managers {
		ms = append(ms, m)
	}
	return ms
}

// StartWriteTracking starts a leased session and protects the whole file.
func (f *MemoryFile) StartWriteTracking(lease time.Duration) (uint64, WriteSnapshot, error) {
	id, s, err := f.StartBatchedWriteTracking(lease)
	if err == nil && s.Size != 0 {
		if err := f.ProtectWritesThrough(id, s.Size); err != nil {
			f.StopWriteTracking(id)
			return 0, WriteSnapshot{}, err
		}
	}
	return id, s, err
}

// StartBatchedWriteTracking starts a leased session. The session ID
// prevents delayed requests from touching a later save. ProtectWritesThrough
// must cover each range before it is copied, and the entire initial file
// before the first collection.
func (f *MemoryFile) StartBatchedWriteTracking(lease time.Duration) (uint64, WriteSnapshot, error) {
	if lease <= 0 {
		return 0, WriteSnapshot{}, linuxerr.EINVAL
	}
	t := &f.tracking
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	if t.active.Load() || t.pinnedBytes != 0 || f.IsAsyncLoading() {
		t.mu.Unlock()
		return 0, WriteSnapshot{}, linuxerr.EBUSY
	}
	t.generation++
	id := t.generation
	t.log = newWriteLog()
	t.lease = lease
	t.expires = time.Now().Add(lease)
	t.timer = time.AfterFunc(lease, func() { t.expire(id) })
	t.active.Store(true)
	t.mu.Unlock()

	f.mu.Lock()
	s := WriteSnapshot{Size: f.TotalSize()}
	for seg := f.memAcct.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		if !seg.ValuePtr().wasteOrReleasing {
			s.Written = appendRange(s.Written, seg.Range())
		}
	}
	f.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.renewLocked(id); err != nil {
		return 0, WriteSnapshot{}, err
	}
	t.log.pending.End = s.Size
	return id, s, nil
}

// ProtectWritesThrough protects the next part of the first pass, up to
// the exclusive, window-aligned file offset end. Writes through the old
// mappings precede the first copy. Later writes go into the live log.
func (f *MemoryFile) ProtectWritesThrough(id, end uint64) error {
	t := &f.tracking
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	if err := t.renewLocked(id); err != nil {
		t.mu.Unlock()
		return err
	}
	fr := t.log.pending
	if end <= fr.Start || end > fr.End || end%WriteWindow != 0 {
		t.mu.Unlock()
		return linuxerr.EINVAL
	}
	fr.End = end
	ms := t.managersLocked()
	t.mu.Unlock()
	for _, m := range ms {
		m.WriteProtect(fr)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.renewLocked(id); err != nil {
		return err
	}
	t.log.pending.Start = end
	return nil
}

func (t *writeTracker) expire(id uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.generation != id || t.timer == nil {
		return
	}
	if left := time.Until(t.expires); left > 0 {
		_ = t.timer.Reset(left)
	} else {
		t.stopLocked()
	}
}

// +checklocks:t.mu
func (t *writeTracker) renewLocked(id uint64) error {
	if t.generation != id || t.timer == nil {
		return linuxerr.EBUSY
	}
	now := time.Now()
	if !now.Before(t.expires) {
		t.stopLocked()
		return linuxerr.EBUSY
	}
	t.expires = now.Add(t.lease)
	return nil
}

// RenewWriteTracking renews the lease as the driver makes copy progress.
func (f *MemoryFile) RenewWriteTracking(id uint64) error {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.renewLocked(id)
}

// BeginWriteTrackingCut transfers the lease to the synchronous save. Its
// caller must defer StopWriteTracking, including on failures before pausing.
func (f *MemoryFile) BeginWriteTrackingCut(id uint64) error {
	t := &f.tracking
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.log.pending.Length() != 0 {
		return linuxerr.EBUSY
	}
	if err := t.renewLocked(id); err != nil {
		return err
	}
	_ = t.timer.Stop()
	t.timer = nil
	return nil
}

// CollectWrites swaps logs before revoking mappings. A store through a
// previously writable mapping is covered by the old log until WriteProtect
// returns. A new permission grant is recorded in the new log.
func (f *MemoryFile) CollectWrites(id uint64) (WriteSnapshot, error) {
	return f.collectWrites(id, false)
}

// FinalWrites collects the last writes without rearming mappings.
//
// Preconditions: BeginWriteTrackingCut succeeded and the kernel is paused.
func (f *MemoryFile) FinalWrites(id uint64) ([]memmap.FileRange, error) {
	s, err := f.collectWrites(id, true)
	return s.Written, err
}

func (f *MemoryFile) collectWrites(id uint64, final bool) (WriteSnapshot, error) {
	t := &f.tracking
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	if t.log.pending.Length() != 0 {
		t.mu.Unlock()
		return WriteSnapshot{}, linuxerr.EBUSY
	}
	var ms []WriteProtector
	if final {
		if !t.active.Load() || t.generation != id || t.timer != nil {
			t.mu.Unlock()
			return WriteSnapshot{}, linuxerr.EBUSY
		}
	} else {
		if err := t.renewLocked(id); err != nil {
			t.mu.Unlock()
			return WriteSnapshot{}, err
		}
		ms = t.managersLocked()
	}
	log := t.log
	t.log = newWriteLog()
	for fr := range t.always {
		log.written.add(fr, WriteWindow)
	}
	t.mu.Unlock()
	for _, m := range ms {
		m.WriteProtect(memmap.FileRange{})
	}
	s := WriteSnapshot{
		Size:    f.TotalSize(),
		Written: log.written.ranges(WriteWindow),
	}
	if !final {
		// The cut only consumes Written, which includes all freed
		// windows. Skip expanding the page-granularity log then.
		s.Freed = log.freed.ranges(uint64(hostarch.PageSize))
		if err := f.RenewWriteTracking(id); err != nil {
			return WriteSnapshot{}, err
		}
	}
	return s, nil
}

// StopWriteTracking drops id's log. Mappings regain write access on demand.
func (f *MemoryFile) StopWriteTracking(id uint64) {
	t := &f.tracking
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.generation == id {
		t.stopLocked()
	}
}

// +checklocks:t.mu
func (t *writeTracker) stopLocked() {
	t.active.Store(false)
	if t.timer != nil {
		_ = t.timer.Stop()
		t.timer = nil
	}
	t.log = writeLog{}
}
