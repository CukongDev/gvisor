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
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
)

func precopyTestFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "pages")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func copyFD(t *testing.T, f *os.File) *fd.FD {
	t.Helper()
	d, err := fd.NewFromFile(f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestPrecopyWriter(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
			app, private := precopyTestFile(t), precopyTestFile(t)
			pages, stage, plan := precopyTestFile(t), precopyTestFile(t), precopyTestFile(t)
			flags := unix.O_WRONLY | unix.O_CLOEXEC
			if direct {
				flags |= unix.O_DIRECT
			}
			pfd, err := unix.Open(pages.Name(), flags, 0)
			if direct && errors.Is(err, unix.EINVAL) {
				t.Skip("O_DIRECT unsupported")
			}
			if err != nil {
				t.Fatal(err)
			}
			const id = 7
			const size = 4096
			w := NewPrecopyWriter(NewPagesFileFDWriterDefault(int32(pfd)), copyFD(t, stage), copyFD(t, plan), id, 2*size, time.Now().Add(time.Minute))
			defer w.Close()
			// Supply a different FD for the same file and register private
			// memory first. Only the file's identity distinguishes the two.
			if err := w.Bind(int(app.Fd()), func() ([]memmap.FileRange, error) {
				// The second dirty range was decommitted before the cut.
				return []memmap.FileRange{{Start: size, End: 2 * size}, {Start: 4 * size, End: 5 * size}}, nil
			}); err != nil {
				t.Fatal(err)
			}
			priv, err := w.RegisterSourceFD(int32(private.Fd()), size, nil)
			if err != nil {
				t.Fatal(err)
			}
			dup := copyFD(t, app)
			src, err := w.RegisterSourceFD(int32(dup.FD()), 5*size, nil)
			if err != nil {
				t.Fatal(err)
			}
			dup.Close()
			data, err := unix.Mmap(-1, 0, 4*size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Munmap(data)
			for i := range data {
				data[i] = byte(i/size + 1)
			}
			if _, err := app.Write(data); err != nil {
				t.Fatal(err)
			}
			if err := app.Truncate(5 * size); err != nil {
				t.Fatal(err)
			}
			w.Reserve(4 * size)
			w.AddWrite(0, priv, memmap.FileRange{Start: 0, End: size}, data[:size])
			w.AddWrite(1, src, memmap.FileRange{Start: 0, End: size}, data[:size])
			w.AddWritev(2, 2*size, src, []memmap.FileRange{{Start: size, End: 2 * size}, {Start: 3 * size, End: 4 * size}}, []unix.Iovec{{Base: &data[size], Len: size}, {Base: &data[3*size], Len: size}})
			cs, err := w.Wait(nil, 3)
			if err != nil || len(cs) != 3 {
				t.Fatalf("Wait: %+v, %v", cs, err)
			}
			want := map[int]uint64{0: size, 1: size, 2: 2 * size}
			for _, c := range cs {
				if c.Err != nil || c.N != want[c.ID] {
					t.Fatalf("unexpected completion: %+v", c)
				}
				delete(want, c.ID)
			}
			if err := w.Finalize(); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			image, err := os.ReadFile(pages.Name())
			if err != nil || len(image) != 4*size || !bytes.Equal(image[:size], data[:size]) || !bytes.Equal(image[size:], make([]byte, 3*size)) {
				t.Fatalf("expected only private pages in image, length %d, error %v", len(image), err)
			}
			staged, err := os.ReadFile(stage.Name())
			if err != nil || len(staged) != 2*size || !bytes.Equal(staged[:size], make([]byte, size)) || !bytes.Equal(staged[size:], data[size:2*size]) {
				t.Fatalf("expected only the final range staged, length %d, error %v", len(staged), err)
			}
			if _, err := plan.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			var header checkpointfiles.PrecopyPlan
			if err := binary.Read(plan, binary.LittleEndian, &header); err != nil {
				t.Fatal(err)
			}
			if header != (checkpointfiles.PrecopyPlan{SessionID: id, ImageBytes: 4 * size, PrivateBytes: size, FinalBytes: size, Count: 2}) {
				t.Errorf("incorrect header: %+v", header)
			}
			var spans [2]checkpointfiles.PrecopyRange
			if err := binary.Read(plan, binary.LittleEndian, &spans); err != nil {
				t.Fatal(err)
			}
			if spans != ([2]checkpointfiles.PrecopyRange{{ImageOffset: size, FileOffset: 0, Length: 2 * size}, {ImageOffset: 3 * size, FileOffset: 3 * size, Length: size}}) {
				t.Errorf("incorrect plan: %+v", spans)
			}
		})
	}
}

func TestPrecopyDirtySpans(t *testing.T) {
	const size = 4096
	app, pages, stage, plan := precopyTestFile(t), precopyTestFile(t), precopyTestFile(t), precopyTestFile(t)
	data := bytes.Repeat([]byte{0x72}, 14*size)
	if _, err := app.Write(data); err != nil {
		t.Fatal(err)
	}
	w := NewPrecopyWriter(NewPagesFileFDWriterDefault(int32(copyFD(t, pages).Release())), copyFD(t, stage), copyFD(t, plan), 1, uint64(len(data)), time.Now().Add(time.Minute))
	defer w.Close()
	if err := w.Bind(int(app.Fd()), func() ([]memmap.FileRange, error) {
		// The second dirty run is between planned spans and the fourth
		// follows the last span. Neither contributes to the image.
		return []memmap.FileRange{
			{Start: 0, End: 3 * size},
			{Start: 4 * size, End: 5 * size},
			{Start: 6 * size, End: 11 * size},
			{Start: 12 * size, End: 14 * size},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	w.record(memmap.FileRange{Start: size, End: 2 * size})
	w.record(memmap.FileRange{Start: 7 * size, End: 8 * size})
	w.record(memmap.FileRange{Start: 9 * size, End: 10 * size})
	if err := w.Finalize(); err != nil {
		t.Fatal(err)
	}
	// The two spans in the third run share a single write.
	want := make([]byte, 10*size)
	copy(want[size:2*size], data)
	copy(want[7*size:], data)
	got, err := os.ReadFile(stage.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) || w.header.FinalBytes != 4*size {
		t.Errorf("staging length %d, final bytes %d, want only pages 1 and 7 through 9", len(got), w.header.FinalBytes)
	}
}

func TestPrecopyCutAbort(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   uint64
		timeout time.Duration
	}{
		{"cut limit", 4096, time.Minute},
		{"deadline", 8192, -time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, pages, stage, plan := precopyTestFile(t), precopyTestFile(t), precopyTestFile(t), precopyTestFile(t)
			if err := app.Truncate(16384); err != nil {
				t.Fatal(err)
			}
			w := NewPrecopyWriter(NewPagesFileFDWriterDefault(int32(copyFD(t, pages).Release())), copyFD(t, stage), copyFD(t, plan), 1, tc.limit, time.Now().Add(tc.timeout))
			defer w.Close()
			if err := w.Bind(int(app.Fd()), func() ([]memmap.FileRange, error) {
				return []memmap.FileRange{{Start: 0, End: 4096}, {Start: 8192, End: 12288}}, nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := w.Finalize(); err == nil {
				t.Fatal("Finalize succeeded unexpectedly")
			}
			for _, f := range []*os.File{stage, plan} {
				st, err := f.Stat()
				if err != nil || st.Size() != 0 {
					t.Fatalf("expected unmodified file, got %v, %v", st, err)
				}
			}
		})
	}
}
