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
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
)

// PrecopyOpts configures a local, uncompressed pre-copy checkpoint.
type PrecopyOpts struct {
	StagingDir string
	FinalBytes uint64
	CutLimit   uint64
	MaxRounds  int
	Timeout    time.Duration
	Lease      time.Duration
}

func (o *PrecopyOpts) validate(conf *config.Config, compression statefile.CompressionLevel, imagePath string) error {
	if o.MaxRounds <= 0 || o.Timeout <= 0 || o.Lease <= 0 {
		return fmt.Errorf("pre-copy rounds, timeout and lease must be positive")
	}
	if compression != statefile.CompressionLevelNone {
		return fmt.Errorf("pre-copy requires -compression=none")
	}
	if conf != nil && conf.Platform != "systrap" && conf.Platform != config.PlatformAuto {
		return fmt.Errorf("pre-copy requires systrap: %w", unix.EBUSY)
	}
	if _, err := os.Lstat(filepath.Join(imagePath, checkpointGCSOptsFileName)); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("pre-copy does not support the checkpoint gofer")
	}
	return nil
}

// precopySource is the live application's controller. A renewal extends a
// long round only when the driver has made progress copying pages.
type precopySource interface {
	collect(sentryapi.PrecopyCollectArgs) (sentryapi.PrecopySnapshot, error)
}

type livePrecopy struct {
	conn *urpc.Client
	id   uint64

	// Calls on this connection are sequential. A request that fails the
	// local file count or descriptor checks leaves the stream usable.
	checked bool
}

// newLivePrecopy takes exclusive ownership of conn.
//
// Preconditions: conn.CheckFiles is non-nil.
func newLivePrecopy(conn *urpc.Client) *livePrecopy {
	p := &livePrecopy{conn: conn}
	check := conn.CheckFiles
	conn.CheckFiles = func(files []*os.File) error {
		if err := check(files); err != nil {
			return err
		}
		p.checked = true
		return nil
	}
	return p
}

// call keeps all operations on the connection that supplied the memory
// file. A replacement sandbox can reuse both the socket path and the ID.
func (p *livePrecopy) call(method string, arg, result any) error {
	p.checked = false
	err := p.conn.Call(method, arg, result)
	if !p.checked {
		return err
	}
	// Do not send a stop request over a broken stream. The lease will
	// expire. After a successful cut, disconnect before waiting for the
	// sandbox to exit so its control server can shut down.
	if _, remote := err.(urpc.RemoteError); !remote && (err != nil || method == sentryapi.ContMgrCheckpoint) {
		_ = p.conn.Close()
		p.conn = nil
	}
	return err
}

func (p *livePrecopy) close() {
	if p.conn == nil {
		return
	}
	if p.id != 0 {
		if err := p.conn.Call(sentryapi.ContMgrStopPrecopy, &p.id, nil); err != nil {
			log.Warningf("Stopping pre-copy tracking: %v", err)
		}
	}
	_ = p.conn.Close()
}

func (p *livePrecopy) collect(args sentryapi.PrecopyCollectArgs) (sentryapi.PrecopySnapshot, error) {
	var snap sentryapi.PrecopySnapshot
	args.SessionID = p.id
	err := p.call(sentryapi.ContMgrCollectPrecopy, &args, &snap)
	defer snap.FilePayload.Close()
	if err != nil {
		return sentryapi.PrecopySnapshot{}, err
	}
	if len(snap.Files) != 0 || (!args.RenewOnly && args.ProtectThrough == 0 && snap.SessionID != p.id) {
		return sentryapi.PrecopySnapshot{}, fmt.Errorf("invalid pre-copy collection response")
	}
	return snap, nil
}

// openPrecopyMemory discards the writable descriptor before copying any data.
func openPrecopyMemory(snap *sentryapi.PrecopySnapshot) (*os.File, error) {
	defer snap.FilePayload.Close()
	if len(snap.Files) != 1 || snap.SessionID == 0 {
		return nil, fmt.Errorf("invalid pre-copy start response")
	}
	f := snap.Files[0]
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	if err != nil {
		return nil, err
	}
	if flags&(unix.O_PATH|unix.O_ACCMODE) != unix.O_RDWR {
		return nil, fmt.Errorf("expected a read-write memory FD")
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 0 {
		return nil, fmt.Errorf("expected an anonymous regular memory file")
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_GET_SEALS, 0); err != nil {
		return nil, fmt.Errorf("checking application memfd: %w", err)
	}
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}

// precopyDriver stages the first copy and each successive write log.
type precopyDriver struct {
	opts              *PrecopyOpts
	source            precopySource
	memory, stage     *os.File
	buf, zeroPage     []byte
	deadline, renewAt time.Time
	size, copied      uint64
	maxProtect        time.Duration
}

func (d *precopyDriver) checkProgress() error {
	now := time.Now()
	if !now.Before(d.deadline) {
		return fmt.Errorf("pre-copy timed out after %s", d.opts.Timeout)
	}
	if !now.Before(d.renewAt) {
		if _, err := d.source.collect(sentryapi.PrecopyCollectArgs{RenewOnly: true}); err != nil {
			return fmt.Errorf("renewing pre-copy lease: %w", err)
		}
		d.renewAt = now.Add(d.opts.Lease / 3)
	}
	return nil
}

func (d *precopyDriver) rounds(first sentryapi.PrecopySnapshot) error {
	start := time.Now()
	d.renewAt = start.Add(d.opts.Lease / 3)
	if _, err := d.copySnapshot(first, true); err != nil {
		return fmt.Errorf("pre-copy first pass: %w", err)
	}
	log.Infof("Pre-copy first pass took %s, copied %d bytes, longest protection %s", time.Since(start), d.copied, d.maxProtect)
	for i := 1; i <= d.opts.MaxRounds; i++ {
		if err := d.checkProgress(); err != nil {
			return err
		}
		start = time.Now()
		snap, err := d.source.collect(sentryapi.PrecopyCollectArgs{})
		if err != nil {
			return fmt.Errorf("pre-copy collection %d: %w", i, err)
		}
		d.renewAt = start.Add(d.opts.Lease / 3)
		collected := time.Since(start)
		before := d.copied
		n, err := d.copySnapshot(snap, false)
		if err != nil {
			return fmt.Errorf("pre-copy round %d: %w", i, err)
		}
		log.Infof("Pre-copy round %d took %s, collection %s, dirty %d bytes, copied %d bytes", i, time.Since(start), collected, n, d.copied-before)
		if n <= d.opts.FinalBytes {
			return d.checkProgress()
		}
	}
	return fmt.Errorf("pre-copy did not converge to %d bytes in %d rounds", d.opts.FinalBytes, d.opts.MaxRounds)
}

// Protect the first pass in file order. Stores to the rest of the file
// can use existing writable mappings until just before the copy reaches
// them. A hole can be protected along with the next allocated range.
const precopyProtectBatch = 128 << 20

func (d *precopyDriver) protectThrough(end uint64) error {
	if err := d.checkProgress(); err != nil {
		return err
	}
	start := time.Now()
	if _, err := d.source.collect(sentryapi.PrecopyCollectArgs{ProtectThrough: end}); err != nil {
		return fmt.Errorf("protecting memory through %d: %w", end, err)
	}
	d.maxProtect = max(d.maxProtect, time.Since(start))
	d.renewAt = time.Now().Add(d.opts.Lease / 3)
	return nil
}

func (d *precopyDriver) copySnapshot(snap sentryapi.PrecopySnapshot, first bool) (uint64, error) {
	if err := d.checkProgress(); err != nil {
		return 0, err
	}
	st, err := d.memory.Stat()
	if err != nil {
		return 0, err
	}
	if snap.Size < d.size || snap.Size > math.MaxInt64 || int64(snap.Size) > st.Size() {
		return 0, fmt.Errorf("invalid memory size %d (previous %d, file %d)", snap.Size, d.size, st.Size())
	}
	if snap.Size != d.size {
		if err := d.stage.Truncate(int64(snap.Size)); err != nil {
			return 0, err
		}
		d.size = snap.Size
	}
	// The ranges are sorted. Cache the end of the data extent across
	// gaps to avoid repeatedly scanning the rest of a large memfd.
	var dataEnd int64
	var last, total, protected uint64
	page := uint64(os.Getpagesize())
	for _, fr := range snap.Written {
		if fr.Start < last || fr.End <= fr.Start || fr.End > snap.Size || fr.Start%page != 0 || fr.End%page != 0 {
			return 0, fmt.Errorf("invalid pre-copy range %+v after offset %d, size %d", fr, last, snap.Size)
		}
		total += fr.End - fr.Start
		last = fr.End
		if !first {
			if err := d.copyData(int64(fr.Start), int64(fr.End), true); err != nil {
				return 0, err
			}
			continue
		}
		for off := fr.Start; off < fr.End; {
			if protected <= off {
				protected = min((off+precopyProtectBatch)&^(precopyProtectBatch-1), snap.Size)
				if err := d.protectThrough(protected); err != nil {
					return 0, err
				}
			}
			end := min(fr.End, protected)
			if err := d.copyAllocated(int64(off), int64(end), &dataEnd); err != nil {
				return 0, err
			}
			off = end
		}
	}
	if first && protected < snap.Size {
		return total, d.protectThrough(snap.Size)
	}
	return total, nil
}

// copyAllocated skips holes on the first pass.
func (d *precopyDriver) copyAllocated(start, end int64, dataEnd *int64) error {
	for off := start; off < end; {
		if err := d.checkProgress(); err != nil {
			return err
		}
		if off >= *dataEnd {
			data, err := unix.Seek(int(d.memory.Fd()), off, unix.SEEK_DATA)
			if err == unix.ENXIO {
				data = end
			} else if err != nil {
				return fmt.Errorf("seeking application data: %w", err)
			}
			data = min(data, end)
			if data == end {
				break
			}
			hole, err := unix.Seek(int(d.memory.Fd()), data, unix.SEEK_HOLE)
			if err != nil {
				return fmt.Errorf("seeking application hole: %w", err)
			}
			// A concurrent decommit can put a hole at data between seeks.
			// Reading a page in that case makes progress and stages its zeros.
			*dataEnd = max(hole, data+int64(os.Getpagesize()))
			off = data
		}
		hole := min(end, *dataEnd)
		if err := d.copyData(off, hole, false); err != nil {
			return err
		}
		off = hole
	}
	return nil
}

// copyData reads written windows, including freed ones. A decommit can
// race an allocation at the same offset. In subsequent rounds, identify
// holes by their contents: SEEK_HOLE on one small window can scan to the
// end of the entire memory file. A committed zero page can also be sparse
// in staging. Its presence in pages.img depends only on the final plan.
func (d *precopyDriver) copyData(start, end int64, sparse bool) error {
	for off := start; off < end; {
		if err := d.checkProgress(); err != nil {
			return err
		}
		b := d.buf[:min(int64(len(d.buf)), end-off)]
		if _, err := d.memory.ReadAt(b, off); err != nil {
			return fmt.Errorf("reading memory at %d: %w", off, err)
		}
		for len(b) != 0 {
			n := len(b)
			zero := false
			if sparse {
				page := os.Getpagesize()
				if d.zeroPage == nil {
					d.zeroPage = make([]byte, page)
				}
				zero = bytes.Equal(b[:page], d.zeroPage)
				for n = page; n < len(b) && bytes.Equal(b[n:n+page], d.zeroPage) == zero; n += page {
				}
			}
			if zero {
				if err := punchStaging(d.stage, off, int64(n)); err != nil {
					return err
				}
			} else {
				if _, err := d.stage.WriteAt(b[:n], off); err != nil {
					return fmt.Errorf("staging memory at %d: %w", off, err)
				}
				d.copied += uint64(n)
			}
			b = b[n:]
			off += int64(n)
		}
	}
	return nil
}

func punchStaging(f *os.File, off, n int64) error {
	if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n); err != nil {
		return fmt.Errorf("releasing staged range at %d: %w", off, err)
	}
	return nil
}

func (s *Sandbox) precopyCheckpoint(conf *config.Config, cid, imagePath string, opts CheckpointOpts, save *controlapi.SaveOpts) error {
	start := time.Now()
	pc := opts.Precopy
	if err := pc.validate(conf, opts.Compression, imagePath); err != nil {
		return err
	}
	deadline := start.Add(pc.Timeout)

	// Keep concurrent drivers out through packing, when the Sentry has
	// already dropped its log. This lock disappears if the process dies.
	lock, err := os.Open(fmt.Sprintf("/proc/%d", s.Pid.Load()))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("locking sandbox for pre-copy: %w", err)
	}

	tx, err := newPrecopyFiles(imagePath, pc.StagingDir, save.SplitFSCheckpointPaths)
	if err != nil {
		return fmt.Errorf("preparing pre-copy files: %w", err)
	}
	defer tx.close()
	if err := setCheckpointOptsFilesForLocalCheckpoint(conf, tx.pending, opts, save.SplitFSCheckpointPaths, save); err != nil {
		return err
	}
	images := save.Files
	buf, err := unix.Mmap(-1, 0, 1<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANONYMOUS|unix.MAP_PRIVATE)
	if err != nil {
		return err
	}
	defer unix.Munmap(buf)

	trackingStart := time.Now()
	conn, err := s.sandboxConnect()
	if err != nil {
		return err
	}
	session := newLivePrecopy(conn)
	defer session.close()
	checkRunning := func() error {
		if running, err := s.IsRunning(); err != nil {
			return err
		} else if !running {
			return fmt.Errorf("sandbox %q exited during pre-copy", s.ID)
		}
		return nil
	}
	if err := checkRunning(); err != nil {
		return err
	}
	var first sentryapi.PrecopySnapshot
	if err := session.call(sentryapi.ContMgrStartPrecopy, &pc.Lease, &first); err != nil {
		first.FilePayload.Close()
		return fmt.Errorf("starting pre-copy: %w", err)
	}
	session.id = first.SessionID
	memory, err := openPrecopyMemory(&first)
	if err != nil {
		return err
	}
	defer memory.Close()
	log.Infof("Pre-copy tracking started in %s, memory file %d bytes", time.Since(trackingStart), first.Size)
	d := precopyDriver{opts: pc, source: session, memory: memory, stage: tx.stage, buf: buf, deadline: deadline}
	if err := d.rounds(first); err != nil {
		return err
	}

	// The live rounds can outlast the original sandbox. Recheck PID
	// liveness and, when available, identity before changing CPU limits.
	if s.CPULimits != nil {
		if err := checkRunning(); err != nil {
			return err
		}
	}
	save.Precopy = &controlapi.PrecopyOpts{SessionID: first.SessionID, CutLimit: pc.CutLimit, Deadline: deadline}
	stage, err := reopenWriteOnly(tx.stage)
	if err != nil {
		return err
	}
	plan, err := reopenWriteOnly(tx.plan)
	if err != nil {
		_ = stage.Close()
		return err
	}
	cutStart := time.Now()
	log.Infof("Pre-copy cut starting after %d bytes staged", d.copied)
	save.Files = append(images, stage, plan)
	err = s.checkpointRPC(cid, imagePath, opts, save, session.call)
	save.Files = images
	if err := errors.Join(err, stage.Close(), plan.Close()); err != nil {
		return err
	}
	log.Infof("Pre-copy cut RPC took %s, packing application pages", time.Since(cutStart))
	if err := tx.pack(images[2], buf, save.Precopy); err != nil {
		return fmt.Errorf("packing pre-copy image: %w", err)
	}
	if err := tx.publish(images, deadline); err != nil {
		return fmt.Errorf("publishing pre-copy image: %w", err)
	}
	s.Checkpointed = true
	log.Infof("Pre-copy checkpoint completed in %s", time.Since(start))
	return nil
}
