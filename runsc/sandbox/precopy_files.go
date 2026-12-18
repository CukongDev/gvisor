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
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/sentry/fscheckpoint"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
)

// precopyFiles holds a private transaction next to the image directory.
// O_TMPFILE keeps staging data out of the image and cleans it up on driver
// death. The directory exchange is the only publication step.
type precopyFiles struct {
	parent, work, original *os.File
	stage, plan            *os.File
	name, pending          string
	originalEntries        int
	// Relative path to whether the entry must be a directory.
	layout map[string]bool
}

func precopyLayout(bundles []fscheckpoint.Bundle) map[string]bool {
	layout := map[string]bool{
		checkpointfiles.StateFileName:         false,
		checkpointfiles.PagesMetadataFileName: false,
		checkpointfiles.PagesFileName:         false,
	}
	for _, b := range bundles {
		for _, name := range []string{checkpointfiles.FSCheckpointManifestFileName, checkpointfiles.FSCheckpointMultiTarFileName, checkpointfiles.PagesMetadataFileName, checkpointfiles.PagesFileName} {
			path := checkpointfiles.PrefixFileName(b.Prefix, name)
			layout[path] = false
			for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
				layout[dir] = true
			}
		}
	}
	return layout
}

func openPrecopyDir(path string) (*os.File, error) {
	return os.OpenFile(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
}

func precopyTempFile(dir *os.File, name string) (*os.File, error) {
	// O_EXCL prevents linking the temporary inode into the filesystem.
	fd, err := unix.Openat(int(dir.Fd()), ".", unix.O_TMPFILE|unix.O_RDWR|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening anonymous %s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func reopenWriteOnly(f *os.File) (*os.File, error) {
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), os.O_WRONLY, 0)
}

func newPrecopyFiles(imagePath, stageDir string, bundles []fscheckpoint.Bundle) (*precopyFiles, error) {
	image, err := filepath.Abs(imagePath)
	if err != nil {
		return nil, err
	}
	if image == "/" {
		return nil, fmt.Errorf("cannot replace the filesystem root")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(image))
	if err != nil {
		return nil, err
	}
	tx := &precopyFiles{name: filepath.Base(image), layout: precopyLayout(bundles), originalEntries: -1}
	image = filepath.Join(parent, tx.name)
	ok := false
	defer func() {
		if !ok {
			tx.close()
		}
	}()
	tx.parent, err = openPrecopyDir(parent)
	if err != nil {
		return nil, err
	}
	// Check the caller's path against the actual exchange target. Cleaning
	// a path containing a symlink followed by ".." can change its meaning.
	tx.original, err = openPrecopyDir(imagePath)
	if err != nil {
		return nil, err
	}
	if err := tx.checkImage(); err != nil {
		return nil, err
	}

	workPath := image + ".precopy"
	if err := unix.Mkdirat(int(tx.parent.Fd()), tx.name+".precopy", 0700); err != nil && err != unix.EEXIST {
		return nil, err
	}
	tx.work, err = openPrecopyDir(fmt.Sprintf("/proc/self/fd/%d/%s.precopy", tx.parent.Fd(), tx.name))
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(tx.work.Fd()), &stat); err != nil {
		return nil, err
	}
	if stat.Uid != uint32(os.Geteuid()) || stat.Mode&0077 != 0 {
		return nil, fmt.Errorf("pre-copy workspace %q must be private and owned by the caller", workPath)
	}
	if err := unix.Flock(int(tx.work.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("locking pre-copy workspace: %w", err)
	}
	if _, err := os.Lstat(tx.publishingPath()); !os.IsNotExist(err) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("interrupted publication, check both %q and %q before retrying", image, workPath+"/publishing")
	}
	tx.pending = fmt.Sprintf("/proc/self/fd/%d/pending", tx.work.Fd())
	if err := tx.removePending(); err != nil {
		return nil, err
	}
	if err := os.Mkdir(tx.pending, 0700); err != nil {
		return nil, err
	}
	stage := tx.work
	if stageDir != "" {
		stage, err = openPrecopyStage(stageDir, image, workPath)
		if err != nil {
			return nil, err
		}
		defer stage.Close()
	}
	tx.stage, err = precopyTempFile(stage, "staging file")
	if err != nil {
		return nil, err
	}
	tx.plan, err = precopyTempFile(tx.work, "page plan")
	if err != nil {
		return nil, err
	}
	ok = true
	return tx, nil
}

func openPrecopyStage(stageDir, image, workPath string) (*os.File, error) {
	// Keep the caller's ".." components until symlinks are resolved.
	if !filepath.IsAbs(stageDir) {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		stageDir = wd + "/" + stageDir
	}
	// Check the entire prospective path before creating any directories.
	// In particular, publishing does not exist until the cut succeeds.
	ancestor := stageDir
	for {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if os.IsNotExist(err) {
			parent, base := filepath.Split(strings.TrimRight(ancestor, "/"))
			if base == "" || base == ".." {
				return nil, err
			}
			ancestor = parent
			continue
		}
		if err != nil {
			return nil, err
		}
		target := filepath.Join(resolved, strings.TrimPrefix(stageDir, ancestor))
		for _, forbidden := range []string{image, workPath + "/pending", workPath + "/publishing"} {
			if target == forbidden || strings.HasPrefix(target, forbidden+"/") {
				return nil, fmt.Errorf("pre-copy staging must be outside %q", forbidden)
			}
		}
		break
	}
	if err := os.MkdirAll(stageDir, 0700); err != nil {
		return nil, err
	}
	return openPrecopyDir(stageDir)
}

func (tx *precopyFiles) publishingPath() string {
	return fmt.Sprintf("/proc/self/fd/%d/publishing", tx.work.Fd())
}

// checkImage refuses to replace a directory containing unrelated files.
func (tx *precopyFiles) checkImage() error {
	path := tx.original.Name()
	st, err := os.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", tx.parent.Fd(), tx.name))
	if err != nil {
		return err
	}
	original, err := tx.original.Stat()
	if err != nil {
		return err
	}
	current, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(st, original) || !os.SameFile(current, original) {
		return fmt.Errorf("checkpoint directory %q changed", path)
	}
	paths, err := tx.entries(tx.original)
	if err != nil {
		return err
	}
	if len(paths) != 0 && len(paths) != len(tx.layout) {
		return fmt.Errorf("existing checkpoint at %q has an incomplete or different layout", path)
	}
	if tx.originalEntries >= 0 && tx.originalEntries != len(paths) {
		return fmt.Errorf("checkpoint directory %q changed during pre-copy", path)
	}
	tx.originalEntries = len(paths)
	return nil
}

func (tx *precopyFiles) entries(dir *os.File) ([]string, error) {
	var paths []string
	err := fs.WalkDir(os.DirFS(fmt.Sprintf("/proc/self/fd/%d", dir.Fd())), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		isDir, ok := tx.layout[path]
		if !ok || isDir != d.IsDir() || (!isDir && !d.Type().IsRegular()) {
			return fmt.Errorf("unexpected entry %q in %s", path, dir.Name())
		}
		paths = append(paths, path)
		return nil
	})
	return paths, err
}

// removePending deletes only known checkpoint files under the locked
// workspace, including files left by an interrupted save.
func (tx *precopyFiles) removePending() error {
	p, err := openPrecopyDir(tx.pending)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer p.Close()
	paths, err := tx.entries(p)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", p.Fd()))
	if err != nil {
		return err
	}
	defer root.Close()
	for i := len(paths) - 1; i >= 0; i-- {
		if err := root.Remove(paths[i]); err != nil {
			return err
		}
	}
	return os.Remove(tx.pending)
}

func (tx *precopyFiles) close() {
	for _, f := range []*os.File{tx.stage, tx.plan, tx.original, tx.parent} {
		if f != nil {
			_ = f.Close()
		}
	}
	if tx.work != nil {
		if tx.pending != "" {
			if err := tx.removePending(); err != nil {
				log.Warningf("Cleaning up pre-copy files: %v", err)
			}
		}
		_ = tx.work.Close()
	}
}

// pack consumes the bounded, sorted plan from the Sentry. Validate each
// offset before using it for I/O. Only application records refer to staging.
func (tx *precopyFiles) pack(pages *os.File, buf []byte, pc *controlapi.PrecopyOpts) error {
	// Buffered writes can fail after returning success. Check both files
	// after resume, before consuming any data or punching out staging.
	for _, f := range []*os.File{tx.stage, tx.plan} {
		if !time.Now().Before(pc.Deadline) {
			return fmt.Errorf("pre-copy timed out syncing temporary files")
		}
		if err := unix.Fdatasync(int(f.Fd())); err != nil {
			return fmt.Errorf("syncing %s: %w", f.Name(), err)
		}
	}
	ps, err := pages.Stat()
	if err != nil {
		return err
	}
	ss, err := tx.stage.Stat()
	if err != nil {
		return err
	}
	info, err := tx.plan.Stat()
	if err != nil {
		return err
	}
	r := bufio.NewReader(io.NewSectionReader(tx.plan, 0, info.Size()))
	var h checkpointfiles.PrecopyPlan
	if err := binary.Read(r, binary.LittleEndian, &h); err != nil {
		return err
	}
	page := uint64(os.Getpagesize())
	remaining := uint64(info.Size()) - uint64(binary.Size(h))
	recordSize := uint64(binary.Size(checkpointfiles.PrecopyRange{}))
	if h.SessionID != pc.SessionID || h.ImageBytes != uint64(ps.Size()) || h.PrivateBytes > h.ImageBytes || h.FinalBytes > pc.CutLimit ||
		remaining%recordSize != 0 || h.Count != remaining/recordSize || h.Count > h.ImageBytes/page {
		return fmt.Errorf("invalid pre-copy plan header %+v", h)
	}
	var imageEnd, fileEnd, packed, unsynced uint64
	for range h.Count {
		var span checkpointfiles.PrecopyRange
		if err := binary.Read(r, binary.LittleEndian, &span); err != nil {
			return err
		}
		if span.Length == 0 || (span.Length|span.FileOffset|span.ImageOffset)%page != 0 ||
			span.ImageOffset < imageEnd || span.ImageOffset > h.ImageBytes || span.Length > h.ImageBytes-span.ImageOffset ||
			span.FileOffset < fileEnd || span.FileOffset > uint64(ss.Size()) || span.Length > uint64(ss.Size())-span.FileOffset {
			return fmt.Errorf("invalid pre-copy page range %+v", span)
		}
		imageEnd = span.ImageOffset + span.Length
		fileEnd = span.FileOffset + span.Length
		for done := uint64(0); done < span.Length; {
			if !time.Now().Before(pc.Deadline) {
				return fmt.Errorf("pre-copy timed out during packing")
			}
			b := buf[:min(uint64(len(buf)), span.Length-done)]
			src := int64(span.FileOffset + done)
			if _, err := tx.stage.ReadAt(b, src); err != nil {
				return fmt.Errorf("reading staging file: %w", err)
			}
			if _, err := pages.WriteAt(b, int64(span.ImageOffset+done)); err != nil {
				return fmt.Errorf("writing pages file: %w", err)
			}
			if err := punchStaging(tx.stage, src, int64(len(b))); err != nil {
				return err
			}
			done += uint64(len(b))
			// Bound the amount of buffered application data left to
			// sync before the next deadline check. Publication syncs
			// the final batch along with the other image files.
			unsynced += uint64(len(b))
			if unsynced >= 256<<20 && packed+done < h.ImageBytes-h.PrivateBytes {
				if err := pages.Sync(); err != nil {
					return fmt.Errorf("syncing pages file: %w", err)
				}
				unsynced = 0
			}
		}
		packed += span.Length
	}
	if packed != h.ImageBytes-h.PrivateBytes {
		return fmt.Errorf("incomplete pre-copy plan, packed %d bytes, want %d", packed, h.ImageBytes-h.PrivateBytes)
	}
	log.Infof("Pre-copy packed %d bytes, private %d bytes, final %d bytes", packed, h.PrivateBytes, h.FinalBytes)
	return nil
}

func (tx *precopyFiles) publish(images []*os.File, deadline time.Time) error {
	for _, f := range images {
		if !time.Now().Before(deadline) {
			return fmt.Errorf("pre-copy timed out while syncing")
		}
		if err := f.Sync(); err != nil {
			return err
		}
	}
	// Sync from the leaves up before exchanging the two directory names.
	var dirs []string
	if err := filepath.WalkDir(tx.pending, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		dir, err := openPrecopyDir(dirs[i])
		if err != nil {
			return err
		}
		err = dir.Sync()
		_ = dir.Close()
		if err != nil {
			return err
		}
	}
	if err := tx.checkImage(); err != nil {
		return err
	}
	if !time.Now().Before(deadline) {
		return fmt.Errorf("pre-copy timed out before publication")
	}
	// Once the exchange is possible, the private directory may contain
	// the only durable copy of the previous checkpoint. A later driver
	// must not mistake it for an interrupted first pass or pack.
	work := int(tx.work.Fd())
	if err := unix.Renameat2(work, "pending", work, "publishing", unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	tx.pending = tx.publishingPath()
	exchange := func() error {
		return unix.Renameat2(work, "publishing", int(tx.parent.Fd()), tx.name, unix.RENAME_EXCHANGE)
	}
	syncDirs := func() error {
		return errors.Join(tx.parent.Sync(), tx.work.Sync())
	}
	if err := exchange(); err != nil {
		return err
	}
	if err := syncDirs(); err != nil {
		undoErr := exchange()
		if undoErr == nil {
			undoErr = syncDirs()
		}
		if undoErr != nil {
			tx.pending = ""
			return fmt.Errorf("syncing checkpoint: %w, reverting exchange: %w, both directories retained for recovery", err, undoErr)
		}
		return err
	}
	return nil
}
