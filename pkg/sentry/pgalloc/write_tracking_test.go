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
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

func startTracking(t *testing.T, f *MemoryFile) uint64 {
	t.Helper()
	id, _, err := f.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.StopWriteTracking(id) })
	return id
}

func collect(t *testing.T, f *MemoryFile, id uint64) WriteSnapshot {
	t.Helper()
	s, err := f.CollectWrites(id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWriteWindows(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr, err := f.Allocate(130*WriteWindow, AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DecRef(fr)
	f.MarkWritten(fr)
	id, first, err := f.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer f.StopWriteTracking(id)
	if first.Size != f.TotalSize() || !slices.Equal(first.Written, []memmap.FileRange{fr}) {
		t.Fatalf("initial snapshot %+v, want size %d and range %v", first, f.TotalSize(), fr)
	}
	if got := collect(t, f, id).Written; len(got) != 0 {
		t.Fatalf("untracked writes in first collection: %v", got)
	}
	f.MarkWritten(memmap.FileRange{Start: 1, End: 1})
	f.MarkWritten(memmap.FileRange{Start: WriteWindow - 1, End: WriteWindow + 1})
	f.MarkWritten(memmap.FileRange{Start: 2 * WriteWindow, End: 3 * WriteWindow})
	f.MarkWritten(memmap.FileRange{Start: 63*WriteWindow + 1, End: 129 * WriteWindow})
	always := memmap.FileRange{Start: 6 * WriteWindow, End: 6*WriteWindow + 1}
	f.AddAlwaysWritten(always, func() {})
	w := memmap.FileRange{Start: 6 * WriteWindow, End: 7 * WriteWindow}
	want := []memmap.FileRange{{End: 3 * WriteWindow}, w, {Start: 63 * WriteWindow, End: 129 * WriteWindow}}
	if got := collect(t, f, id).Written; !slices.Equal(got, want) {
		t.Errorf("first collection %v, want %v", got, want)
	}
	if got := collect(t, f, id).Written; !slices.Equal(got, []memmap.FileRange{w}) {
		t.Errorf("second collection %v, want %v", got, w)
	}
	f.RemoveAlwaysWritten(always)
	if got := collect(t, f, id).Written; !slices.Equal(got, []memmap.FileRange{w}) {
		t.Errorf("missed the last writes before unregister: got %v, want %v", got, w)
	}
	if got := collect(t, f, id).Written; len(got) != 0 {
		t.Errorf("unregistered range reported again: %v", got)
	}
}

type writeProtectorFunc func(memmap.FileRange)

func (p *writeProtectorFunc) WriteProtect(fr memmap.FileRange) { (*p)(fr) }

func TestProtectWritesThrough(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, f)
	var batches []memmap.FileRange
	p := writeProtectorFunc(func(r memmap.FileRange) {
		batches = append(batches, r)
	})
	f.RegisterWriteProtector(&p)
	defer f.UnregisterWriteProtector(&p)
	id, first, err := f.StartBatchedWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer f.StopWriteTracking(id)
	if err := f.ProtectWritesThrough(id, WriteWindow); err != nil {
		t.Fatal(err)
	}
	for _, end := range []uint64{0, WriteWindow, WriteWindow + 1, first.Size + WriteWindow} {
		if err := f.ProtectWritesThrough(id, end); !linuxerr.Equals(linuxerr.EINVAL, err) {
			t.Errorf("protect through %#x: got %v, want EINVAL", end, err)
		}
	}
	if _, err := f.CollectWrites(id); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("collection before protection finished: got %v, want EBUSY", err)
	}
	if err := f.BeginWriteTrackingCut(id); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("cut before protection finished: got %v, want EBUSY", err)
	}
	f.MarkWritten(fr)
	if err := f.ProtectWritesThrough(id, first.Size); err != nil {
		t.Fatal(err)
	}
	want := []memmap.FileRange{{End: WriteWindow}, {Start: WriteWindow, End: first.Size}}
	if !slices.Equal(batches, want) {
		t.Errorf("protected %v, want %v", batches, want)
	}
	if got := collect(t, f, id).Written; len(got) != 1 || !got[0].IsSupersetOf(fr) {
		t.Errorf("lost write between batches: got %v for %v", got, fr)
	}
}

func TestCollectSwapsBeforeProtection(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, f)
	id := startTracking(t, f)
	p := writeProtectorFunc(func(memmap.FileRange) { f.MarkWritten(fr) })
	f.RegisterWriteProtector(&p)
	if got := collect(t, f, id).Written; len(got) != 0 {
		t.Fatalf("mark during protection was returned too early: %v", got)
	}
	f.UnregisterWriteProtector(&p)
	if got := collect(t, f, id).Written; !slices.Equal(got, []memmap.FileRange{fr}) {
		t.Fatalf("mark lost during protection: %v, want %v", got, fr)
	}
}

func TestMarkRacingCollection(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, f)
	id := startTracking(t, f)
	for i := 0; i < 1000; i++ {
		done := make(chan struct{})
		go func() {
			f.MarkWritten(fr)
			close(done)
		}()
		a := collect(t, f, id)
		<-done
		b := collect(t, f, id)
		if !slices.Equal(append(a.Written, b.Written...), []memmap.FileRange{fr}) {
			t.Fatalf("mark in successive collections %v, %v, want %v exactly once", a, b, fr)
		}
	}
}

func TestAllocateAndDecommitTracked(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	id := startTracking(t, f)
	fr, err := f.Allocate(2*WriteWindow, AllocOpts{
		Mode: AllocateAndWritePopulate,
		ReaderFunc: func(dsts safemem.BlockSeq) (uint64, error) {
			if got := collect(t, f, id).Written; len(got) != 0 {
				t.Errorf("allocation reported before ReaderFunc completed: %v", got)
			}
			return safemem.ZeroSeq(dsts)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DecRef(fr)
	if got := collect(t, f, id); got.Size != f.TotalSize() || !slices.Equal(got.Written, []memmap.FileRange{fr}) {
		t.Fatalf("allocation snapshot %+v, want range %v, size %d", got, fr, f.TotalSize())
	}
	page := memmap.FileRange{Start: fr.Start, End: fr.Start + uint64(hostarch.PageSize)}
	f.Decommit(page)
	s := collect(t, f, id)
	if !slices.Equal(s.Freed, []memmap.FileRange{page}) || !slices.Equal(s.Written, []memmap.FileRange{{Start: fr.Start, End: fr.Start + WriteWindow}}) {
		t.Errorf("decommit snapshot %+v for page %v", s, page)
	}
	if err := f.BeginWriteTrackingCut(id); err != nil {
		t.Fatal(err)
	}
	f.Decommit(page)
	if got, err := f.FinalWrites(id); err != nil || !slices.Equal(got, s.Written) {
		t.Errorf("final decommit returned %v, %v, want %v, nil", got, err, s.Written)
	}
}

func TestTrackingLease(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	var id uint64
	synctest.Test(t, func(t *testing.T) {
		const lease = 10 * time.Second
		var err error
		id, _, err = f.StartWriteTracking(lease)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.StartWriteTracking(time.Minute); !linuxerr.Equals(linuxerr.EBUSY, err) {
			t.Fatalf("overlapping session: got %v, want EBUSY", err)
		}
		time.Sleep(lease / 2)
		if err := f.RenewWriteTracking(id); err != nil {
			t.Fatal(err)
		}
		time.Sleep(lease - time.Nanosecond)
		synctest.Wait()
		if !f.TrackingWrites() {
			t.Fatal("renewed lease expired early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if f.TrackingWrites() {
			t.Fatal("tracking remained active after lease expiration")
		}
	})
	next := startTracking(t, f)
	f.StopWriteTracking(id)
	if _, err := f.CollectWrites(id); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("expired session: got %v, want EBUSY", err)
	}
	if err := f.BeginWriteTrackingCut(next); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CollectWrites(next); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("collection during cut: got %v, want EBUSY", err)
	}
	if _, err := f.FinalWrites(next); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedShortAllocation(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	id := startTracking(t, f)
	fr, err := f.Allocate(2*WriteWindow, AllocOpts{
		ReaderFunc: func(dsts safemem.BlockSeq) (uint64, error) {
			n, err := safemem.ZeroSeq(dsts.TakeFirst64(WriteWindow))
			if err != nil {
				return n, err
			}
			return n, linuxerr.EIO
		},
	})
	if fr.Length() != WriteWindow || !linuxerr.Equals(linuxerr.EIO, err) {
		t.Fatalf("short allocation returned %v, %v, want one window and EIO", fr, err)
	}
	defer f.DecRef(fr)
	// The releaser may also have decommitted the unused suffix.
	if got := collect(t, f, id).Written; len(got) == 0 || !got[0].IsSupersetOf(fr) {
		t.Errorf("retained prefix %v missing from %v", fr, got)
	}
}

func TestTrackingRefusesAsyncLoadAndPins(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	f.asyncPageLoad.Store(&asyncMemoryFileLoad{})
	_, _, err := f.StartWriteTracking(time.Minute)
	f.asyncPageLoad.Store(nil)
	if !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("start during load: got %v, want EBUSY", err)
	}
	id := startTracking(t, f)
	f.AddPinned(2 * WriteWindow)
	f.RemovePinned(WriteWindow)
	if _, err := f.CollectWrites(id); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("collection after pin: got %v, want EBUSY", err)
	}
	if _, _, err := f.StartWriteTracking(time.Minute); !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Errorf("pinned memory: got %v, want EBUSY", err)
	}
	f.RemovePinned(WriteWindow)
	startTracking(t, f)
}

func TestCopyFromTracked(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr, err := f.Allocate(2*WriteWindow, AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DecRef(fr)
	id := startTracking(t, f)
	if n, err := f.CopyFrom(fr, safemem.BlockSeqOf(safemem.BlockFromSafeSlice([]byte{1}))); err != nil || n != 1 {
		t.Fatalf("CopyFrom returned %d, %v", n, err)
	}
	want := memmap.FileRange{Start: fr.Start, End: fr.Start + WriteWindow}
	if got := collect(t, f, id).Written; !slices.Equal(got, []memmap.FileRange{want}) {
		t.Errorf("copy recorded %v, want %v", got, want)
	}
}

func TestTrackReleasedPages(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr, err := f.Allocate(WriteWindow, AllocOpts{Mode: AllocateAndCommit})
	if err != nil {
		t.Fatal(err)
	}
	id := startTracking(t, f)
	f.DecRef(fr)
	// Wait for the releaser, not just the transition to waste.
	for end := time.Now().Add(5 * time.Second); ; {
		s := collect(t, f, id)
		if len(s.Freed) != 0 {
			if !slices.Equal(s.Freed, []memmap.FileRange{fr}) || !slices.Equal(s.Written, s.Freed) {
				t.Fatalf("released %v, got %+v", fr, s)
			}
			break
		}
		if time.Now().After(end) {
			t.Fatalf("release of %v was not reported", fr)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPauseAsyncWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var f MemoryFile
		release := make(chan struct{})
		f.AddAlwaysWritten(memmap.FileRange{End: WriteWindow}, func() {
			if !f.AsyncWritesPaused() {
				t.Error("writers still admitted while draining")
			}
			<-release
		})
		paused := make(chan struct{})
		go func() {
			f.PauseAsyncWrites()
			close(paused)
		}()
		synctest.Wait()
		select {
		case <-paused:
			t.Fatal("pause did not wait for delivery")
		default:
		}
		// A first delivery can register while other rings drain.
		f.AddAlwaysWritten(memmap.FileRange{Start: WriteWindow, End: 2 * WriteWindow}, func() {})
		if !f.AsyncWritesPaused() {
			t.Error("late registration could write during pause")
		}
		close(release)
		<-paused
		f.ResumeAsyncWrites()
		if f.AsyncWritesPaused() {
			t.Error("asynchronous writes remained paused")
		}
	})
}
