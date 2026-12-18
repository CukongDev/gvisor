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

package sandbox

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/sentry/fscheckpoint"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
)

type fakePrecopySource struct {
	rounds             []sentryapi.PrecopySnapshot
	collected, renewed int
	protect            func(uint64) error
}

func (f *fakePrecopySource) collect(args sentryapi.PrecopyCollectArgs) (sentryapi.PrecopySnapshot, error) {
	if args.ProtectThrough != 0 {
		if f.protect != nil {
			return sentryapi.PrecopySnapshot{}, f.protect(args.ProtectThrough)
		}
		return sentryapi.PrecopySnapshot{}, nil
	}
	if args.RenewOnly {
		f.renewed++
		return sentryapi.PrecopySnapshot{}, nil
	}
	f.collected++
	if f.collected > len(f.rounds) {
		return sentryapi.PrecopySnapshot{}, errors.New("unexpected collection")
	}
	return f.rounds[f.collected-1], nil
}

func precopyFile(t *testing.T, size int64) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "file")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestPrecopyRejectedFiles(t *testing.T) {
	conn := startFakeURPCServer(t, nil)
	conn.CheckFiles = checkNotDirectories
	p := newLivePrecopy(conn)
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, files := range [][]*os.File{{dir}, make([]*os.File, 129)} {
		// A successful call on the same connection must not affect the
		// classification of the following local failure.
		if err := p.call(sentryapi.ContMgrSetNetworkArgs, &sentryapi.CreateLinksAndRoutesArgs{}, nil); err != nil {
			t.Fatal(err)
		}
		var save controlapi.SaveOpts
		save.Files = files
		if err := p.call(sentryapi.ContMgrCheckpoint, &save, nil); err == nil {
			t.Fatal("invalid file payload accepted")
		}
		if p.conn == nil {
			t.Fatal("connection lost before tracking could be stopped")
		}
	}
	if err := p.call(sentryapi.ContMgrSetNetworkArgs, &sentryapi.CreateLinksAndRoutesArgs{}, nil); err != nil {
		t.Fatalf("connection unusable after file rejection: %v", err)
	}
}

func TestPrecopyRounds(t *testing.T) {
	page := uint64(os.Getpagesize())
	first := sentryapi.PrecopySnapshot{Size: 2 * page, Written: []sentryapi.PrecopyRange{{Start: 0, End: 2 * page}}}
	grown := sentryapi.PrecopySnapshot{Size: 4 * page, Written: []sentryapi.PrecopyRange{{Start: 2 * page, End: 4 * page}}}
	small := sentryapi.PrecopySnapshot{Size: 4 * page, Written: []sentryapi.PrecopyRange{{Start: 0, End: page}}}
	for _, tc := range []struct {
		name      string
		rounds    []sentryapi.PrecopySnapshot
		maxRounds int
		timeout   time.Duration
		want      int
		err       string
	}{
		{"converge", []sentryapi.PrecopySnapshot{grown, small}, 3, time.Minute, 2, ""},
		{"round limit", []sentryapi.PrecopySnapshot{grown, small}, 1, time.Minute, 1, "did not converge"},
		{"timeout", nil, 2, -time.Minute, 0, "timed out"},
		{"collection error", nil, 1, time.Minute, 1, "unexpected collection"},
		{"shrink", []sentryapi.PrecopySnapshot{{Size: page}}, 1, time.Minute, 1, "invalid memory size"},
		{"past end", []sentryapi.PrecopySnapshot{{Size: 2 * page, Written: grown.Written}}, 1, time.Minute, 1, "invalid pre-copy range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &fakePrecopySource{rounds: tc.rounds}
			memory, stage := precopyFile(t, int64(4*page)), precopyFile(t, 0)
			data := bytes.Repeat([]byte{41}, int(4*page))
			if _, err := memory.WriteAt(data, 0); err != nil {
				t.Fatal(err)
			}
			opts := &PrecopyOpts{FinalBytes: page, MaxRounds: tc.maxRounds, Timeout: tc.timeout, Lease: time.Minute}
			d := precopyDriver{opts: opts, source: src, memory: memory, stage: stage, buf: make([]byte, page), deadline: time.Now().Add(tc.timeout)}
			err := d.rounds(first)
			if src.collected != tc.want {
				t.Errorf("collected %d times, want %d", src.collected, tc.want)
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("got %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(stage.Name()); err != nil || !bytes.Equal(got, data) {
				t.Errorf("wrong staged data, length %d, err %v", len(got), err)
			}
			d.renewAt = time.Now().Add(-time.Second)
			if err := d.checkProgress(); err != nil || src.renewed != 1 {
				t.Errorf("lease renewed %d times, err %v", src.renewed, err)
			}
		})
	}
}

func TestPrecopyProtectionOrder(t *testing.T) {
	const batch = precopyProtectBatch
	const size = 2*batch + 64<<10
	page := int64(os.Getpagesize())
	mem, stage := precopyFile(t, size), precopyFile(t, 0)
	var ends []uint64
	src := &fakePrecopySource{protect: func(end uint64) error {
		ends = append(ends, end)
		// Each byte becomes visible only when its batch is protected.
		// The preceding batch must already be in staging.
		switch end {
		case batch:
			_, err := mem.WriteAt([]byte{1}, batch-page)
			return err
		case 2 * batch:
			b := make([]byte, 1)
			if _, err := stage.ReadAt(b, batch-page); err != nil || b[0] != 1 {
				t.Fatalf("first batch not copied: got %d, %v", b[0], err)
			}
			_, err := mem.WriteAt([]byte{2}, batch)
			return err
		default:
			return nil
		}
	}}
	expires := time.Now().Add(time.Minute)
	d := precopyDriver{opts: &PrecopyOpts{Lease: time.Minute}, source: src, memory: mem, stage: stage, buf: make([]byte, page), deadline: expires, renewAt: expires}
	snap := sentryapi.PrecopySnapshot{Size: size, Written: []sentryapi.PrecopyRange{{Start: batch - uint64(page), End: batch + uint64(page)}}}
	if _, err := d.copySnapshot(snap, true); err != nil {
		t.Fatal(err)
	}
	if want := []uint64{batch, 2 * batch, size}; !slices.Equal(ends, want) {
		t.Errorf("protected through %v, want %v including the trailing hole", ends, want)
	}
	b := make([]byte, 1)
	if _, err := stage.ReadAt(b, batch); err != nil || b[0] != 2 {
		t.Errorf("second batch: got %d, %v, want 2", b[0], err)
	}
	src.protect = func(uint64) error { return unix.EIO }
	if _, err := d.copySnapshot(snap, true); !errors.Is(err, unix.EIO) {
		t.Errorf("protection failure: got %v, want EIO", err)
	}
}

func TestPrecopyDecommitAndReuse(t *testing.T) {
	const size = 64 << 10
	mem, stage := precopyFile(t, size), precopyFile(t, 0)
	if _, err := mem.WriteAt(bytes.Repeat([]byte{1}, size), 0); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Minute)
	d := precopyDriver{opts: &PrecopyOpts{Lease: time.Minute}, source: &fakePrecopySource{}, memory: mem, stage: stage, buf: make([]byte, size), deadline: expires, renewAt: expires}
	snap := sentryapi.PrecopySnapshot{Size: size, Written: []sentryapi.PrecopyRange{{Start: 0, End: size}}}
	if _, err := d.copySnapshot(snap, true); err != nil {
		t.Fatal(err)
	}
	if err := punchStaging(mem, 0, size); err != nil {
		t.Fatal(err)
	}
	snap.Freed = snap.Written
	if _, err := mem.WriteAt([]byte{2}, 123); err != nil {
		t.Fatal(err)
	}
	if _, err := d.copySnapshot(snap, false); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, size)
	want[123] = 2
	if got, err := os.ReadFile(stage.Name()); err != nil || !bytes.Equal(got, want) {
		t.Errorf("decommitted or reused pages differ: %v", err)
	}
}

func TestPrecopyReadOnlyFD(t *testing.T) {
	fd, err := unix.MemfdCreate("precopy", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	rw := os.NewFile(uintptr(fd), "precopy")
	snap := sentryapi.PrecopySnapshot{SessionID: 3}
	reject := func(f *os.File) {
		t.Helper()
		snap.Files = []*os.File{f}
		if opened, err := openPrecopyMemory(&snap); err == nil {
			opened.Close()
			t.Errorf("accepted unexpected memory descriptor %s", f.Name())
		}
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("rejected FD still open: %v", err)
		}
	}
	reject(precopyFile(t, 4096))
	for _, mode := range []int{unix.O_PATH, unix.O_WRONLY, unix.O_RDONLY} {
		f, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), mode, 0)
		if err != nil {
			t.Fatal(err)
		}
		reject(f)
	}
	snap.Files = []*os.File{rw}
	ro, err := openPrecopyMemory(&snap)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := rw.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("original FD still open: %v", err)
	}
	if _, err := ro.WriteAt([]byte{1}, 0); !errors.Is(err, unix.EBADF) {
		t.Errorf("write error %v, want EBADF", err)
	}
}

func TestPrecopyPack(t *testing.T) {
	const size = 65536
	for _, tc := range []struct {
		name string
		edit func(*checkpointfiles.PrecopyPlan, *checkpointfiles.PrecopyRange)
	}{
		{"ok", nil},
		{"wrong session", func(h *checkpointfiles.PrecopyPlan, _ *checkpointfiles.PrecopyRange) { h.SessionID++ }},
		{"short plan", func(h *checkpointfiles.PrecopyPlan, _ *checkpointfiles.PrecopyRange) { h.Count++ }},
		{"too much private memory", func(h *checkpointfiles.PrecopyPlan, _ *checkpointfiles.PrecopyRange) { h.PrivateBytes = 3 * size }},
		{"past image", func(_ *checkpointfiles.PrecopyPlan, r *checkpointfiles.PrecopyRange) { r.ImageOffset = 2 * size }},
		{"past staging", func(_ *checkpointfiles.PrecopyPlan, r *checkpointfiles.PrecopyRange) { r.FileOffset = 2 * size }},
		{"unaligned", func(_ *checkpointfiles.PrecopyPlan, r *checkpointfiles.PrecopyRange) { r.FileOffset = 1 }},
		{"overflow", func(_ *checkpointfiles.PrecopyPlan, r *checkpointfiles.PrecopyRange) { r.Length = ^uint64(size - 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := precopyFiles{plan: precopyFile(t, 0), stage: precopyFile(t, 2*size)}
			pages := precopyFile(t, 2*size)
			data := bytes.Repeat([]byte{17}, size)
			private := bytes.Repeat([]byte{35}, size)
			if _, err := tx.stage.WriteAt(data, size); err != nil {
				t.Fatal(err)
			}
			if _, err := pages.WriteAt(private, 0); err != nil {
				t.Fatal(err)
			}
			h := checkpointfiles.PrecopyPlan{SessionID: 3, ImageBytes: 2 * size, PrivateBytes: size, Count: 1}
			r := checkpointfiles.PrecopyRange{ImageOffset: size, FileOffset: size, Length: size}
			if tc.edit != nil {
				tc.edit(&h, &r)
			}
			if err := binary.Write(tx.plan, binary.LittleEndian, h); err != nil {
				t.Fatal(err)
			}
			if err := binary.Write(tx.plan, binary.LittleEndian, r); err != nil {
				t.Fatal(err)
			}
			err := tx.pack(pages, make([]byte, size), &controlapi.PrecopyOpts{SessionID: 3, Deadline: time.Now().Add(time.Minute)})
			if tc.edit != nil {
				if err == nil {
					t.Error("accepted invalid plan")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(pages.Name()); err != nil || !bytes.Equal(got, append(private, data...)) {
				t.Errorf("packed contents differ: %v", err)
			}
			if got, err := os.ReadFile(tx.stage.Name()); err != nil || !bytes.Equal(got, make([]byte, 2*size)) {
				t.Errorf("staged pages were not punched: %v", err)
			}
		})
	}
}

func TestPrecopyPublication(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	if err := os.Mkdir(image, 0700); err != nil {
		t.Fatal(err)
	}
	bundles := []fscheckpoint.Bundle{{Prefix: "rootfs/"}}
	state := filepath.Join(image, checkpointfiles.StateFileName)
	save := func(label string, timeout time.Duration, failParentSync bool) error {
		t.Helper()
		tx, err := newPrecopyFiles(image, "", bundles)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.close()
		if other, err := newPrecopyFiles(image, "", bundles); err == nil {
			other.close()
			t.Fatal("second save acquired workspace")
		}
		var opts controlapi.SaveOpts
		defer opts.FilePayload.Close()
		if err := setCheckpointOptsFilesForLocalCheckpoint(nil, tx.pending, CheckpointOpts{Compression: statefile.CompressionLevelNone}, bundles, &opts); err != nil {
			t.Fatal(err)
		}
		for _, f := range opts.Files {
			if _, err := f.WriteString(label); err != nil {
				t.Fatal(err)
			}
		}
		if failParentSync {
			// O_PATH allows both directory exchanges, but fsync fails
			// after the new image has replaced the previous one.
			parent, err := os.OpenFile(tx.parent.Name(), unix.O_PATH|unix.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			tx.parent.Close()
			tx.parent = parent
		}
		return tx.publish(opts.Files, time.Now().Add(timeout))
	}
	if err := save("old", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if err := save("failed", -time.Minute, false); err == nil {
		t.Fatal("unexpected success")
	}
	if err := save("unsynced", time.Minute, true); !errors.Is(err, unix.EBADF) {
		t.Fatalf("parent sync got %v, want EBADF", err)
	}
	if got, err := os.ReadFile(state); err != nil || string(got) != "old" {
		t.Fatalf("previous image lost, got %q, %v", got, err)
	}
	// The rollback sync failed too. Retain both versions and require
	// explicit recovery before permitting another save.
	uncertain := filepath.Join(image+".precopy", "publishing")
	if tx, err := newPrecopyFiles(image, "", bundles); err == nil {
		tx.close()
		t.Fatal("retried while publication still needs recovery")
	}
	if got, err := os.ReadFile(filepath.Join(uncertain, checkpointfiles.StateFileName)); err != nil || string(got) != "unsynced" {
		t.Fatalf("second image lost, got %q, %v", got, err)
	}
	if err := os.Rename(uncertain, filepath.Join(dir, "recovered")); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(image+".precopy", "pending")
	if err := os.Mkdir(pending, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pending, checkpointfiles.PagesFileName), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := save("new", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	for name, isDir := range precopyLayout(bundles) {
		if !isDir {
			if got, err := os.ReadFile(filepath.Join(image, name)); err != nil || string(got) != "new" {
				t.Errorf("image file %s: got %q, %v", name, got, err)
			}
		}
	}
	if entries, err := os.ReadDir(image + ".precopy"); err != nil || len(entries) != 0 {
		t.Errorf("stale entries %v, err %v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(image, "unrelated"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if tx, err := newPrecopyFiles(image, "", bundles); err == nil {
		tx.close()
		t.Error("would replace an unrelated file")
	}
}

func TestPrecopyDestinationChanged(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	if err := os.Mkdir(image, 0700); err != nil {
		t.Fatal(err)
	}
	tx, err := newPrecopyFiles(image, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.close()
	for _, f := range []*os.File{tx.stage, tx.plan} {
		w, err := reopenWriteOnly(f)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if _, err := w.ReadAt(make([]byte, 1), 0); !errors.Is(err, unix.EBADF) {
			t.Errorf("%s read returned %v, want EBADF", f.Name(), err)
		}
		if _, err := w.WriteAt([]byte{1}, 0); err != nil {
			t.Fatal(err)
		}
	}
	// An ordinary checkpoint can populate the original directory while
	// the pre-copy command is still packing a different image.
	for name := range tx.layout {
		if err := os.WriteFile(filepath.Join(image, name), []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.publish(nil, time.Now().Add(time.Minute)); err == nil {
		t.Fatal("replaced a concurrently published checkpoint")
	}
	if got, err := os.ReadFile(filepath.Join(image, checkpointfiles.StateFileName)); err != nil || string(got) != "other" {
		t.Fatalf("concurrent image changed, got %q, %v", got, err)
	}
}

func TestPrecopyImagePathResolution(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"image", "target/image"} {
		image := filepath.Join(dir, name)
		if err := os.MkdirAll(image, 0700); err != nil {
			t.Fatal(err)
		}
		for file := range precopyLayout(nil) {
			if err := os.WriteFile(filepath.Join(image, file), []byte(name), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "target", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target/child", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if tx, err := newPrecopyFiles(dir+"/link/../image", "", nil); err == nil {
		tx.close()
		t.Fatal("accepted a path that resolves to a different image after cleaning")
	}
	if _, err := os.Stat(filepath.Join(dir, "image.precopy")); !os.IsNotExist(err) {
		t.Errorf("created a workspace beside the wrong image: %v", err)
	}
	tx, err := newPrecopyFiles(filepath.Join(dir, "image"), dir+"/link/../stage", nil)
	if err != nil {
		t.Fatal(err)
	}
	tx.close()
	if _, err := os.Stat(filepath.Join(dir, "target", "stage")); err != nil {
		t.Errorf("missing staging directory at the resolved path: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "stage")); !os.IsNotExist(err) {
		t.Errorf("created a staging directory at the cleaned path: %v", err)
	}
}

func TestPrecopyReservedStage(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	if err := os.Mkdir(image, 0700); err != nil {
		t.Fatal(err)
	}
	work := image + ".precopy"
	link := filepath.Join(dir, "link")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{work, link} {
		for _, name := range []string{"pending", "pending/child", "publishing", "publishing/child"} {
			stage := filepath.Join(root, name)
			if tx, err := newPrecopyFiles(image, stage, nil); err == nil {
				tx.close()
				t.Fatalf("accepted reserved staging directory %q", stage)
			}
			if _, err := os.Lstat(filepath.Join(work, "publishing")); !os.IsNotExist(err) {
				t.Fatalf("publication marker after rejected staging directory %q: %v", stage, err)
			}
		}
	}
	tx, err := newPrecopyFiles(image, "", nil)
	if err != nil {
		t.Fatalf("retry after invalid staging path: %v", err)
	}
	tx.close()
}

func TestPrecopyStagingReadError(t *testing.T) {
	const size = 65536
	stage := precopyFile(t, size)
	writeOnly, err := os.OpenFile(stage.Name(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writeOnly.Close()
	tx := precopyFiles{plan: precopyFile(t, 0), stage: writeOnly}
	h := checkpointfiles.PrecopyPlan{SessionID: 1, ImageBytes: size, Count: 1}
	if err := binary.Write(tx.plan, binary.LittleEndian, h); err != nil {
		t.Fatal(err)
	}
	r := checkpointfiles.PrecopyRange{Length: size}
	if err := binary.Write(tx.plan, binary.LittleEndian, r); err != nil {
		t.Fatal(err)
	}
	opts := &controlapi.PrecopyOpts{SessionID: 1, Deadline: time.Now().Add(time.Minute)}
	if err := tx.pack(precopyFile(t, size), make([]byte, size), opts); !errors.Is(err, unix.EBADF) {
		t.Errorf("packing from write-only staging file: got %v, want EBADF", err)
	}
}

func TestPrecopyOptions(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	if err := os.Mkdir(image, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(image, link); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{image, filepath.Join(image, "child"), filepath.Join(link, "alias")} {
		if tx, err := newPrecopyFiles(image, stage, nil); err == nil {
			tx.close()
			t.Errorf("accepted stage path %q", stage)
		}
	}
	opts := PrecopyOpts{MaxRounds: 1, Lease: time.Second, Timeout: time.Minute}
	if err := opts.validate(&config.Config{Platform: "kvm"}, statefile.CompressionLevelNone, image); !errors.Is(err, unix.EBUSY) {
		t.Errorf("KVM error %v, want EBUSY", err)
	}
	if err := opts.validate(nil, statefile.CompressionLevelFlateBestSpeed, image); err == nil {
		t.Error("accepted compression")
	}
	if err := os.WriteFile(filepath.Join(image, checkpointGCSOptsFileName), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := opts.validate(nil, statefile.CompressionLevelNone, image); err == nil {
		t.Error("accepted checkpoint gofer")
	}
}
