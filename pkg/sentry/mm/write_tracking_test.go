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

package mm

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

// trackingPlatform records mapping permissions for every address space,
// including fork children, without starting a host subprocess for each.
type trackingPlatform struct {
	platform.Platform
}

func (trackingPlatform) NewAddressSpace(platform.AddressSpaceOptions) (platform.AddressSpace, error) {
	return &trackingAS{}, nil
}

func trackingMemoryManager(ctx context.Context, t *testing.T) *MemoryManager {
	t.Helper()
	p := trackingPlatform{platform.FromContext(ctx)}
	return testMemoryManager(context.WithValue(ctx, platform.CtxPlatform, p), t)
}

type trackingAS struct {
	platform.NoAddressSpaceIO
	writable bool
	unmaps   int
}

func (*trackingAS) Release()                                                       {}
func (*trackingAS) PreFork()                                                       {}
func (*trackingAS) PostFork()                                                      {}
func (*trackingAS) PrepareForPtrace(context.Context, platform.MemoryManager) error { return nil }
func (*trackingAS) UserModifiedGS(context.Context, platform.MemoryManager) error   { return nil }

func (as *trackingAS) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	as.writable = at.Write
	return nil
}

func (as *trackingAS) Unmap(addr hostarch.Addr, length uint64) {
	as.writable = false
	as.unmaps++
}

func trackWrites(t *testing.T, mf *pgalloc.MemoryFile) func() []memmap.FileRange {
	t.Helper()
	id, _, err := mf.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mf.StopWriteTracking(id) })
	return func() []memmap.FileRange {
		t.Helper()
		s, err := mf.CollectWrites(id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Written
	}
}

func testTrackingMapping(t *testing.T, ctx context.Context, mm *MemoryManager) hostarch.Addr {
	t.Helper()
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length: 4 * pgalloc.WriteWindow, Private: true,
		Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mm.CopyOut(ctx, addr, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestWriteTrackingFirstPass(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	if _, err := mm.CopyOut(ctx, addr, make([]byte, 4*pgalloc.WriteWindow), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	mm.activeMu.RLock()
	fr := mm.pmas.FindSegment(addr).fileRange()
	mm.activeMu.RUnlock()
	if fr.Length() < 2*pgalloc.WriteWindow {
		t.Fatalf("initial pma %v too small for test", fr)
	}
	id, s, err := mm.mf.StartBatchedWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer mm.mf.StopWriteTracking(id)
	end := (fr.Start + pgalloc.WriteWindow) &^ (pgalloc.WriteWindow - 1)
	if err := mm.mf.ProtectWritesThrough(id, end); err != nil {
		t.Fatal(err)
	}
	second := addr + hostarch.Addr(end-fr.Start)
	protected := func(a hostarch.Addr) bool {
		mm.activeMu.RLock()
		defer mm.activeMu.RUnlock()
		return mm.pmas.FindSegment(a).ValuePtr().writeTracked
	}
	if !protected(addr) || protected(second) {
		t.Fatal("first batch did not end at the file window boundary")
	}
	if _, err := mm.CopyOut(ctx, addr, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := mm.mf.ProtectWritesThrough(id, s.Size); err != nil {
		t.Fatal(err)
	}
	if protected(addr) || !protected(second) {
		t.Fatal("second batch rearmed the first window or missed the next window")
	}
	got, err := mm.mf.CollectWrites(id)
	if err != nil || len(got.Written) != 1 || got.Written[0] != (memmap.FileRange{Start: end - pgalloc.WriteWindow, End: end}) {
		t.Fatalf("collection after both batches: got %v, %v, want only the first window", got.Written, err)
	}
}

func TestWriteTrackingFault(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	as := mm.as.(*trackingAS)
	addr := testTrackingMapping(t, ctx, mm)
	addr += pgalloc.WriteWindow
	fault := func(at hostarch.AccessType) {
		t.Helper()
		if err := mm.HandleUserFault(ctx, addr, at, 0); err != nil {
			t.Fatal(err)
		}
	}
	fault(hostarch.Write)
	collect := trackWrites(t, mm.mf)
	if as.writable || as.unmaps == 0 {
		t.Fatal("tracking left a writable mapping")
	}
	fault(hostarch.Read)
	if as.writable {
		t.Fatal("read fault granted write access")
	}
	if got := collect(); len(got) != 0 {
		t.Fatalf("read marked %v", got)
	}
	for i := 0; i < 2; i++ {
		fault(hostarch.Write)
		if !as.writable {
			t.Fatal("write fault failed to grant write access")
		}
		mm.activeMu.RLock()
		ar := hostarch.AddrRange{Start: addr, End: addr + 1}
		seg := mm.existingPMAsLocked(ar, hostarch.Write, false, false)
		if !seg.Ok() {
			mm.activeMu.RUnlock()
			t.Fatal("second write would fault")
		}
		fr := seg.fileRange()
		mm.activeMu.RUnlock()
		if fr.Length() != pgalloc.WriteWindow {
			t.Fatalf("granted %v, want one window", fr)
		}
		if got := collect(); !slices.Equal(got, []memmap.FileRange{fr}) {
			t.Errorf("fault recorded %v, want %v", got, fr)
		}
		if as.writable {
			t.Fatal("collection did not revoke write access")
		}
	}
}

func TestWriteTrackingCopyOutAndFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	if err := mm.MProtect(addr, pageSize, hostarch.Read, false); err != nil {
		t.Fatal(err)
	}
	collect := trackWrites(t, mm.mf)
	if _, err := mm.CopyOut(ctx, addr, []byte{2}, usermem.IOOpts{IgnorePermissions: true}); err != nil {
		t.Fatal(err)
	}
	if got := collect(); len(got) != 1 {
		t.Errorf("permission-ignoring copy recorded %v", got)
	}
	if err := mm.MProtect(addr, pageSize, hostarch.ReadWrite, false); err != nil {
		t.Fatal(err)
	}
	if _, err := mm.CopyOut(ctx, addr, []byte{3}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := collect(); len(got) != 1 {
		t.Errorf("copy after mprotect recorded %v", got)
	}
	child, err := mm.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer child.DecUsers(ctx)
	if _, err := child.CopyOut(ctx, addr, []byte{4}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := collect(); len(got) == 0 {
		t.Error("copy-on-write was not recorded")
	}
	b := make([]byte, 1)
	if _, err := mm.CopyIn(ctx, addr, b, usermem.IOOpts{}); err != nil || b[0] != 3 {
		t.Errorf("parent has %v, %v, want [3], nil", b, err)
	}
	for _, m := range []*MemoryManager{child, mm} {
		if _, err := m.CopyOut(ctx, addr, []byte{5}, usermem.IOOpts{}); err != nil {
			t.Fatal(err)
		}
		if got := collect(); len(got) == 0 {
			t.Error("write to sole owner's page went unrecorded")
		}
	}
}

func TestWriteTrackingLivePins(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	prs, err := mm.Pin(ctx, hostarch.AddrRange{Start: addr, End: addr + pageSizeAddr}, hostarch.Read, false)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = mm.mf.StartWriteTracking(time.Minute)
	Unpin(prs)
	if !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Fatalf("start with pin: got %v, want EBUSY", err)
	}
	trackWrites(t, mm.mf)
}

func TestWriteTrackingVectorCopyOut(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	if _, err := mm.CopyOut(ctx, addr, make([]byte, 4*pgalloc.WriteWindow), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	// A vectored read can visit the same PMA more than once, in any
	// order. The first write splits it and invalidates PMA iterators.
	last := addr + 3*pgalloc.WriteWindow
	ars := hostarch.AddrRangeSeqFromSlice([]hostarch.AddrRange{
		{Start: last, End: last + 1},
		{Start: addr, End: addr + 1},
		{Start: last + 1, End: last + 2},
	})
	collect := trackWrites(t, mm.mf)
	for i := 0; i < 2; i++ {
		src := safemem.FromIOReader{Reader: bytes.NewReader([]byte{1, 2, 3})}
		if n, err := mm.CopyOutFrom(ctx, ars, src, usermem.IOOpts{}); err != nil || n != 3 {
			t.Fatalf("CopyOutFrom returned %d, %v, want 3, nil", n, err)
		}
		got := collect()
		if len(got) != 2 || got[0].Length() != pgalloc.WriteWindow || got[1].Length() != pgalloc.WriteWindow {
			t.Errorf("vectored copy recorded %v, want two disjoint windows", got)
		}
	}
}

func TestWriteTrackingAtomics(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	collect := trackWrites(t, mm.mf)
	if _, err := mm.SwapUint32(ctx, addr, 2, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	first := collect()
	if len(first) != 1 {
		t.Fatalf("swap marked %v, want one window", first)
	}
	if old, err := mm.CompareAndSwapUint32(ctx, addr, 2, 3, usermem.IOOpts{}); err != nil || old != 2 {
		t.Fatalf("compare and swap returned %d, %v, want 2, nil", old, err)
	}
	if got := collect(); !slices.Equal(got, first) {
		t.Errorf("compare and swap marked %v, want %v", got, first)
	}
}

// readFirstMappable supplies read-only translations until a writer requests
// a writable translation.
type readFirstMappable struct{ *SpecialMappable }

func (m *readFirstMappable) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	ts, err := m.SpecialMappable.Translate(ctx, required, optional, at)
	for i := range ts {
		ts[i].Perms.Write = at.Write
	}
	return ts, err
}

func TestWriteTrackingTranslations(t *testing.T) {
	for _, tc := range []struct {
		name               string
		readFirst, partial bool
	}{
		{name: "new"},
		{name: "retranslate", readFirst: true},
		{name: "partial", partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := trackingMemoryManager(ctx, t)
			defer mm.DecUsers(ctx)
			fr, err := mm.mf.Allocate(pageSize, pgalloc.AllocOpts{})
			if err != nil {
				t.Fatal(err)
			}
			m := &readFirstMappable{NewSpecialMappable("tracked", mm.mf, fr)}
			defer m.DecRef(ctx)
			addr, err := mm.MMap(ctx, memmap.MMapOpts{
				Length: 2 * pageSize, Mappable: m, MappingIdentity: m,
				Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
			})
			if err != nil {
				t.Fatal(err)
			}
			collect := trackWrites(t, mm.mf)
			if tc.readFirst {
				if _, err := mm.CopyIn(ctx, addr, make([]byte, 1), usermem.IOOpts{}); err != nil {
					t.Fatal(err)
				}
			}
			size := pageSizeInt
			if tc.partial {
				size++
			}
			n, err := mm.CopyOut(ctx, addr, make([]byte, size), usermem.IOOpts{})
			if n != pageSizeInt || (err != nil) != tc.partial {
				t.Fatalf("CopyOut returned %d, %v for size %d", n, err, size)
			}
			if got := collect(); len(got) != 1 || !got[0].IsSupersetOf(fr) {
				t.Errorf("copy through translation recorded %v, want coverage of %v", got, fr)
			}
		})
	}
}

func TestWriteTrackedPMAMerge(t *testing.T) {
	a := hostarch.AddrRange{End: pageSizeAddr}
	b := hostarch.AddrRange{Start: pageSizeAddr, End: 2 * pageSizeAddr}
	if _, ok := (pmaSetFunctions{}).Merge(a, pma{}, b, pma{off: pageSize, writeTracked: true}); ok {
		t.Error("merged differently protected pmas")
	}
}

func TestWriteTrackingStop(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	as := mm.as.(*trackingAS)
	addr := testTrackingMapping(t, ctx, mm)
	id, _, err := mm.mf.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	mm.mf.StopWriteTracking(id)
	if err := mm.HandleUserFault(ctx, addr, hostarch.Write, 0); err != nil {
		t.Fatal(err)
	}
	if !as.writable {
		t.Error("write remained protected after stop")
	}
	collect := trackWrites(t, mm.mf)
	if as.writable {
		t.Error("new session failed to protect a mapping from an earlier session")
	}
	if got := collect(); len(got) != 0 {
		t.Errorf("new session inherited writes %v", got)
	}
}

func TestWriteTrackingForkPermissions(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	if _, err := mm.CopyOut(ctx, addr, make([]byte, 2*pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	ro := addr + pageSizeAddr
	if err := mm.MProtect(ro, pageSize, hostarch.Read, false); err != nil {
		t.Fatal(err)
	}
	collect := trackWrites(t, mm.mf)
	child, err := mm.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Both pmas now have Write masked by copy-on-write. Rearming must
	// preserve the boundary between the two vmas.
	collect()
	child.DecUsers(ctx)
	if err := mm.HandleUserFault(ctx, addr, hostarch.Write, 0); err != nil {
		t.Fatal(err)
	}
	if n, err := mm.CopyOut(ctx, ro, []byte{2}, usermem.IOOpts{}); n != 0 || !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Fatalf("write to adjacent read-only page returned %d, %v, want 0, EFAULT", n, err)
	}
}

func TestWriteTrackingCoalesceAfterStop(t *testing.T) {
	for _, name := range []string{"private", "shared"} {
		t.Run(name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := trackingMemoryManager(ctx, t)
			defer mm.DecUsers(ctx)
			const length = 4 * pgalloc.WriteWindow
			opts := memmap.MMapOpts{
				Length: length, Private: name == "private",
				Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
			}
			if !opts.Private {
				fr, err := mm.mf.Allocate(length, pgalloc.AllocOpts{})
				if err != nil {
					t.Fatal(err)
				}
				m := NewSpecialMappable("shared", mm.mf, fr)
				defer m.DecRef(ctx)
				opts.Mappable, opts.MappingIdentity = m, m
			}
			addr, err := mm.MMap(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mm.CopyOut(ctx, addr, make([]byte, length), usermem.IOOpts{}); err != nil {
				t.Fatal(err)
			}
			id, _, err := mm.mf.StartWriteTracking(time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			defer mm.mf.StopWriteTracking(id)
			split := func() {
				t.Helper()
				if err := mm.HandleUserFault(ctx, addr+pgalloc.WriteWindow, hostarch.Write, 0); err != nil {
					t.Fatal(err)
				}
				mm.activeMu.RLock()
				defer mm.activeMu.RUnlock()
				if mm.pmas.FindSegment(addr).End() >= addr+length {
					t.Fatal("interior write did not split the mapping")
				}
			}
			check := func(tracked bool) {
				t.Helper()
				mm.activeMu.RLock()
				defer mm.activeMu.RUnlock()
				seg := mm.pmas.FindSegment(addr)
				if seg.End() < addr+length || seg.ValuePtr().writeTracked != tracked {
					t.Fatalf("got %v, writeTracked=%t, want one pma with writeTracked=%t", seg.Range(), seg.ValuePtr().writeTracked, tracked)
				}
			}
			split()
			if _, err := mm.mf.CollectWrites(id); err != nil {
				t.Fatal(err)
			}
			check(true)
			split()
			mm.mf.StopWriteTracking(id)
			if err := mm.HandleUserFault(ctx, addr, hostarch.Write, 0); err != nil {
				t.Fatal(err)
			}
			check(false)

			id, _, err = mm.mf.StartWriteTracking(time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			defer mm.mf.StopWriteTracking(id)
			split()
			// Keep identical PMA permissions on the two sides of a VMA
			// boundary. Rearming must preserve the boundary.
			mm.activeMu.RLock()
			boundary := mm.pmas.FindSegment(addr).End()
			mm.activeMu.RUnlock()
			if err := mm.SetDontFork(boundary, uint64(addr+length-boundary), true); err != nil {
				t.Fatal(err)
			}
			if _, err := mm.mf.CollectWrites(id); err != nil {
				t.Fatal(err)
			}
			mm.activeMu.RLock()
			defer mm.activeMu.RUnlock()
			if end := mm.pmas.FindSegment(addr).End(); end != boundary {
				t.Errorf("PMA ends at %v, want VMA boundary %v", end, boundary)
			}
		})
	}
}

func TestWriteTrackingPartialPin(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := trackingMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr := testTrackingMapping(t, ctx, mm)
	if err := mm.MProtect(addr, pageSize, hostarch.Read, false); err != nil {
		t.Fatal(err)
	}
	if err := mm.MUnmap(ctx, addr+2*pageSizeAddr, pageSize); err != nil {
		t.Fatal(err)
	}
	prs, err := mm.Pin(ctx, hostarch.AddrRange{Start: addr, End: addr + 3*pageSizeAddr}, hostarch.Read, false)
	if err == nil || len(prs) != 2 {
		Unpin(prs)
		t.Fatalf("partial pin returned %d ranges, %v, want 2 ranges and an error", len(prs), err)
	}
	Unpin(prs[1:])
	_, _, err = mm.mf.StartWriteTracking(time.Minute)
	Unpin(prs[:1])
	if !linuxerr.Equals(linuxerr.EBUSY, err) {
		t.Fatalf("start after partial unpin returned %v, want EBUSY", err)
	}
	trackWrites(t, mm.mf)
}
