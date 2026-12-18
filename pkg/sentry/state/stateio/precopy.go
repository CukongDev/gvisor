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

package stateio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
)

// PrecopyWriter records application pages in a temporary plan and writes
// private pages at their normal offsets in the pages file. Bind must be called
// before starting async page saving. AddWrite and AddWritev must receive
// disjoint application ranges in ascending application file offset order.
type PrecopyWriter struct {
	*FDWriter
	stage, plan *fd.FD
	header      checkpointfiles.PrecopyPlan
	ranges      []checkpointfiles.PrecopyRange
	completed   []Completion
	limit       uint64
	deadline    time.Time

	// Immutable after Bind.
	app      *fd.ReadWriter
	identity unix.Stat_t
	collect  func() ([]memmap.FileRange, error)
}

// NewPrecopyWriter takes ownership of pages, stage and plan. The staging
// file uses application MemoryFile offsets. The other files must be empty.
func NewPrecopyWriter(pages *FDWriter, stage, plan *fd.FD, sessionID, limit uint64, deadline time.Time) *PrecopyWriter {
	// Do not allocate disk blocks for the application part of the image.
	pages.allocate = false
	return &PrecopyWriter{
		FDWriter: pages,
		stage:    stage,
		plan:     plan,
		header:   checkpointfiles.PrecopyPlan{SessionID: sessionID},
		limit:    limit,
		deadline: deadline,
	}
}

// SessionID identifies the write tracking session for this cut.
func (w *PrecopyWriter) SessionID() uint64 {
	return w.header.SessionID
}

// Bind identifies application memory and supplies the final collection.
// appFD must remain open until Close. Its ownership does not change.
// collect must return disjoint ranges in ascending application file offset order.
func (w *PrecopyWriter) Bind(appFD int, collect func() ([]memmap.FileRange, error)) error {
	if err := unix.Fstat(appFD, &w.identity); err != nil {
		return err
	}
	w.app = fd.NewReadWriter(appFD)
	w.collect = collect
	return nil
}

// NeedRegisterSourceFD implements AsyncWriter.NeedRegisterSourceFD.
func (*PrecopyWriter) NeedRegisterSourceFD() bool { return true }

// RegisterSourceFD implements AsyncWriter.RegisterSourceFD.
func (w *PrecopyWriter) RegisterSourceFD(src int32, _ uint64, _ []ClientFileRangeSetting) (SourceFile, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(src), &st); err != nil {
		return nil, err
	}
	return st.Dev == w.identity.Dev && st.Ino == w.identity.Ino, nil
}

func (w *PrecopyWriter) record(fr memmap.FileRange) {
	off := uint64(w.off)
	w.off += int64(fr.Length())
	if n := len(w.ranges); n > 0 {
		last := &w.ranges[n-1]
		if last.ImageOffset+last.Length == off && last.FileOffset+last.Length == fr.Start {
			last.Length += fr.Length()
			return
		}
	}
	w.ranges = append(w.ranges, checkpointfiles.PrecopyRange{
		ImageOffset: off, FileOffset: fr.Start, Length: fr.Length(),
	})
}

// AddWrite implements AsyncWriter.AddWrite.
func (w *PrecopyWriter) AddWrite(id int, src SourceFile, fr memmap.FileRange, data []byte) {
	if !src.(bool) {
		w.header.PrivateBytes += fr.Length()
		w.FDWriter.AddWrite(id, src, fr, data)
		return
	}
	w.record(fr)
	w.completed = append(w.completed, Completion{ID: id, N: fr.Length()})
}

// AddWritev implements AsyncWriter.AddWritev.
func (w *PrecopyWriter) AddWritev(id int, total uint64, src SourceFile, frs []memmap.FileRange, data []unix.Iovec) {
	if !src.(bool) {
		w.header.PrivateBytes += total
		w.FDWriter.AddWritev(id, total, src, frs, data)
		return
	}
	for _, fr := range frs {
		w.record(fr)
	}
	w.completed = append(w.completed, Completion{ID: id, N: total})
}

// Wait implements AsyncWriter.Wait.
func (w *PrecopyWriter) Wait(cs []Completion, minCompletions int) ([]Completion, error) {
	cs = append(cs, w.completed...)
	minCompletions = max(0, minCompletions-len(w.completed))
	w.completed = w.completed[:0]
	return w.FDWriter.Wait(cs, minCompletions)
}

// Finalize implements AsyncWriter.Finalize. All tasks and the timekeeper
// remain paused until the last staged writes and the plan are complete.
func (w *PrecopyWriter) Finalize() error {
	frs, err := w.collect()
	if err != nil {
		return err
	}
	var dirty uint64
	for _, fr := range frs {
		dirty += fr.Length()
	}
	if dirty > w.limit {
		return fmt.Errorf("pre-copy final collection of %d bytes exceeds cut limit of %d", dirty, w.limit)
	}
	buf := make([]byte, min(dirty, 1<<20))
	// Count freed windows against the limit. In each dirty run, only
	// stage bytes from its first planned page through its last. Keep
	// interior holes in the same batch to bound the number of syscalls.
	spans := w.ranges
	for _, fr := range frs {
		for len(spans) != 0 && spans[0].FileOffset+spans[0].Length <= fr.Start {
			spans = spans[1:]
		}
		if len(spans) == 0 || spans[0].FileOffset >= fr.End {
			continue
		}
		fr.Start = max(fr.Start, spans[0].FileOffset)
		for len(spans) > 1 && spans[1].FileOffset < fr.End {
			spans = spans[1:]
		}
		fr.End = min(fr.End, spans[0].FileOffset+spans[0].Length)
		w.header.FinalBytes += fr.Length()
		for off := fr.Start; off < fr.End; {
			if time.Now().After(w.deadline) {
				return fmt.Errorf("pre-copy timed out during final collection")
			}
			b := buf[:min(fr.End-off, uint64(len(buf)))]
			if _, err := w.app.ReadAt(b, int64(off)); err != nil {
				return fmt.Errorf("reading final application pages: %w", err)
			}
			if _, err := w.stage.WriteAt(b, int64(off)); err != nil {
				return fmt.Errorf("staging final application pages: %w", err)
			}
			off += uint64(len(b))
		}
	}
	if time.Now().After(w.deadline) {
		return fmt.Errorf("pre-copy timed out during final collection")
	}
	if err := unix.Ftruncate(int(w.fd.Load()), w.off); err != nil {
		return err
	}
	w.header.Count = uint64(len(w.ranges))
	w.header.ImageBytes = uint64(w.off)
	if err := binary.Write(w.plan, binary.LittleEndian, w.header); err != nil {
		return err
	}
	for len(w.ranges) != 0 {
		n := min(len(w.ranges), 1024)
		if err := binary.Write(w.plan, binary.LittleEndian, w.ranges[:n]); err != nil {
			return err
		}
		w.ranges = w.ranges[n:]
	}
	return nil
}

// Close implements AsyncWriter.Close.
func (w *PrecopyWriter) Close() error {
	return errors.Join(w.FDWriter.Close(), w.stage.Close(), w.plan.Close())
}
