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
	"runtime"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// WriteProtect implements pgalloc.WriteProtector. Flag the affected pmas
// before dropping activeMu so a concurrent move cannot escape protection.
// Moving a pma unmaps the old address and preserves the flag. A fault that
// clears the flag during the unmaps records the write in the new log.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) WriteProtect(fr memmap.FileRange) {
	mm.mappingMu.RLock()
	mm.activeMu.Lock()
	var writable []hostarch.AddrRange
	var vmaRange hostarch.AddrRange
	var contiguous hostarch.Addr
	for seg := mm.pmas.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		p := seg.ValuePtr()
		if p.file != mm.mf {
			continue
		}
		if fr.Length() != 0 {
			if p.writeTracked {
				continue
			}
			mapped := seg.fileRange()
			if !fr.Overlaps(mapped) {
				continue
			}
			if !fr.IsSupersetOf(mapped) {
				part := fr.Intersect(mapped)
				seg = mm.pmas.Isolate(seg, hostarch.AddrRange{
					Start: seg.Start() + hostarch.Addr(part.Start-mapped.Start),
					End:   seg.Start() + hostarch.Addr(part.End-mapped.Start),
				})
				p = seg.ValuePtr()
			}
		}
		wasProtected := p.writeTracked
		p.writeTracked = true
		if !p.effectivePerms.Write || p.needCOW {
			continue
		}
		// Discard short, read-only gaps between writable windows in
		// one Unmap. Each Unmap is a round trip to the systrap stub.
		if !wasProtected {
			n := len(writable)
			if n != 0 && contiguous == seg.Start() && seg.Start()-writable[n-1].End <= 2<<20 {
				writable[n-1].End = seg.End()
			} else {
				writable = append(writable, seg.Range())
			}
		}
		contiguous = seg.End()
		if fr.Length() == 0 {
			if seg.Start() >= vmaRange.End {
				vmaRange = mm.vmas.FindSegment(seg.Start()).Range()
			}
			seg = mm.mergeWriteWindowLocked(seg, vmaRange)
		}
	}
	mm.activeMu.Unlock()
	mm.mappingMu.RUnlock()

	// Invalidate at most 64 MiB at a time. Between batches faults and
	// Sentry copies can proceed. Copying fr waits for all its batches.
	const batch = 64 << 20
	for _, ar := range writable {
		for ar.Length() != 0 {
			end := ar.Start + min(ar.Length(), batch)
			mm.activeMu.Lock()
			mm.unmapASLocked(hostarch.AddrRange{Start: ar.Start, End: end})
			mm.activeMu.Unlock()
			ar.Start = end
			if ar.Length() != 0 {
				runtime.Gosched()
			}
		}
	}
}

// mergeWriteWindowLocked undoes window splits within one vma. Masked
// permissions on neighboring pmas can conceal a vma boundary.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) mergeWriteWindowLocked(seg pmaIterator, vmaRange hostarch.AddrRange) pmaIterator {
	if seg.Start() > vmaRange.Start && seg.End() <= vmaRange.End {
		if prev := seg.PrevSegment(); prev.Ok() && prev.Start() >= vmaRange.Start {
			if merged := mm.pmas.MergeUnchecked(prev, seg); merged.Ok() {
				return merged
			}
		}
	}
	return seg
}

// grantWriteLocked records and isolates the file windows that overlap ar.
// ar must intersect seg. The caller must discard other pma iterators.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) grantWriteLocked(seg pmaIterator, ar, vmaRange hostarch.AddrRange) pmaIterator {
	if !mm.mf.TrackingWrites() {
		// Clear stale flags on the first write to this vma. Coalesce
		// compatible windows in one pass so sequential faults don't
		// repeatedly remap a growing prefix in the address space.
		addr := seg.Start()
		for s := mm.pmas.LowerBoundSegment(vmaRange.Start); s.Ok() && s.Start() < vmaRange.End; s = s.NextSegment() {
			p := s.ValuePtr()
			p.writeTracked = false
			if p.file == mm.mf && !p.needCOW {
				s = mm.mergeWriteWindowLocked(s, vmaRange)
			}
		}
		return mm.pmas.FindSegment(addr)
	}
	fr := seg.fileRangeOf(seg.Range().Intersect(ar))
	const mask = pgalloc.WriteWindow - 1
	window := seg.fileRange()
	start := max(window.Start, fr.Start&^mask)
	end := min(window.End, (fr.End+mask)&^mask)
	seg = mm.pmas.Isolate(seg, hostarch.AddrRange{
		Start: seg.Start() + hostarch.Addr(start-window.Start),
		End:   seg.Start() + hostarch.Addr(end-window.Start),
	})
	mm.mf.MarkWritten(seg.fileRange())
	seg.ValuePtr().writeTracked = false
	return seg
}

// markPartialTranslations covers a prefix returned with a translation
// error. A Sentry copy can write the prefix without another permission check.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) markPartialTranslations(ts []memmap.Translation) {
	for _, t := range ts {
		if t.File == mm.mf {
			mm.mf.MarkWritten(t.FileRange())
		}
	}
}
