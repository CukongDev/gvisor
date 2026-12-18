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

package kernel

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

func TestTrackedKernelWrites(t *testing.T) {
	mf := pgalloc.MemoryFileFromContext(contexttest.Context(t))
	fr, err := mf.Allocate(uint64(hostarch.PageSize), pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.DecRef(fr)
	id, _, err := mf.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer mf.StopWriteTracking(id)
	check := func(name string) {
		t.Helper()
		s, err := mf.CollectWrites(id)
		if err != nil || len(s.Written) != 1 || !s.Written[0].IsSupersetOf(fr) {
			t.Errorf("%s recorded %v, %v, want coverage of %v", name, s, err, fr)
		}
	}
	v := NewVDSOParamPage(mf, fr)
	if err := v.Write(func() vdsoParams { return vdsoParams{monotonicReady: 1} }); err != nil {
		t.Fatal(err)
	}
	check("VDSO")
	rw := kcovReadWriter{mf: mf, fr: fr}
	if _, err := rw.WriteFromBlocks(safemem.BlockSeqOf(safemem.BlockFromSafeSlice([]byte{1}))); err != nil {
		t.Fatal(err)
	}
	check("kcov")
	// The kcov write changed the counter. The next swap still writes
	// the page before reporting the mismatch.
	if err := v.Write(func() vdsoParams { return vdsoParams{} }); err == nil {
		t.Error("VDSO update succeeded with a mismatched counter")
	}
	check("VDSO sequence mismatch")
}

func TestFinalWritesIncludesIdleVDSO(t *testing.T) {
	mf := pgalloc.MemoryFileFromContext(contexttest.Context(t))
	fr, err := mf.Allocate(uint64(hostarch.PageSize), pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.DecRef(fr)
	k := Kernel{mf: mf, vdsoParams: NewVDSOParamPage(mf, fr)}
	id, _, err := mf.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer mf.StopWriteTracking(id)
	if err := mf.BeginWriteTrackingCut(id); err != nil {
		t.Fatal(err)
	}
	got, err := k.finalWrites(id)
	if err != nil || len(got) != 1 || !got[0].IsSupersetOf(fr) {
		t.Fatalf("final writes = %v, %v, want coverage of %v", got, err, fr)
	}
}
