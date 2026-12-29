package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"
)

type restoreMember struct {
	Name, SHA  string
	ModTime    time.Time
	Size, Mode int64
}

func (c *Client) readObject(p string, obj Info, w io.Writer) error {
	return c.readInterval(p, obj, 0, obj.Size, w)
}
func (c *Client) readInterval(p string, obj Info, from, until int64, w io.Writer) error {
	return c.readIntervalIdentity(p, obj, from, until, w, nil)
}
func (c *Client) readIntervalIdentity(p string, obj Info, from, until int64, w io.Writer, actual *checksumReceipt) error {
	if from >= until {
		return nil
	}
	buf := make([]byte, min(block, until-from))
	for off := from; off < until; off += block {
		chunk := buf[:min(block, until-off)]
		if e := c.readBlockInto(p, obj, off, chunk, actual); e != nil {
			return e
		}
		if _, e := w.Write(chunk); e != nil {
			return e
		}
	}
	return nil
}
func restoreExisting(dir *os.Root, dst string, v restoreMember, ow bool) (bool, error) {
	st, e := dir.Lstat(dst)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if !st.Mode().IsRegular() {
		return false, fail("restore destination is not a regular file")
	}
	if ow {
		return false, nil
	}
	f, e := openRegularAt(dir, dst, os.O_RDONLY)
	if e != nil {
		return false, e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, f)
	if e != nil {
		return false, e
	}
	if n == v.Size && hex.EncodeToString(h.Sum(nil)) == v.SHA {
		return true, nil
	}
	return false, fault("exists", "different restore target exists")
}
func writeMember(root, rel string, v restoreMember, r io.Reader, ow bool, checkpoints string) error {
	dir, e := openUnder(root, path.Dir(rel))
	if e != nil {
		return e
	}
	defer dir.Close()
	return writeVerifiedMember(dir, path.Base(rel), v, r, ow, checkpoints)
}
func writeVerifiedMember(dir *os.Root, dst string, v restoreMember, r io.Reader, ow bool, checkpoints string) error {
	if !localComponent(dst) {
		return fail("unsupported local name %q", dst)
	}
	skip, e := restoreExisting(dir, dst, v, ow)
	if e != nil {
		return e
	}
	if skip {
		sum := sha256.New()
		n, e := io.Copy(sum, r)
		if e != nil {
			return e
		}
		if n != v.Size || hex.EncodeToString(sum.Sum(nil)) != v.SHA {
			return fail("file checksum differs")
		}
		return nil
	}
	c := &Client{checkpoints: checkpoints}
	return c.publishMember(dir, dst, v, r, ow)
}

// The caller has already checked the target. Publish by descriptor, with
// a no-replace operation unless the caller explicitly requested overwrite.
func (c *Client) publishMember(dir *os.Root, dst string, v restoreMember, r io.Reader, ow bool) error {
	return c.publishStreamMember(dir, dst, v, r, ow, true)
}

// A tar stream has no per-member SHA. Only this path may accept a member
// without an expected digest. The caller verifies the enclosing stream.
func (c *Client) publishStreamMember(dir *os.Root, dst string, v restoreMember, r io.Reader, ow, checkHash bool) (result error) {
	defer func() {
		if result != nil {
			result = spaceError(destinationSpace, dir.Name(), result)
		}
	}()
	if !localComponent(dst) {
		return fail("unsupported local name %q", dst)
	}
	var e error
	// An anonymous inode needs no recovery journal. A crash before link
	// releases it automatically. Never replace a concurrent creator.
	if !ow && v.Size <= 1<<20 {
		if tmp, publish, release := anonymousMember(dir, dst); tmp != nil {
			defer release()
			defer tmp.Close()
			if e = fillStreamMember(dir, tmp, v, r, checkHash); e != nil {
				return e
			}
			if e = publish(); e == nil {
				return syncDownloadDir(dir)
			}
			if errors.Is(e, os.ErrExist) {
				return fault("exists", "destination exists")
			}
			// Some filesystems allow O_TMPFILE but not linking. Fall back
			// to the regular publication path without fetching a second time.
			if _, e = tmp.Seek(0, 0); e != nil {
				return e
			}
			r = tmp
		}
	}
	// Each restore owns its own temporary file. The caller may already hold
	// the destination lock. Use the journal lock to exclude a concurrent sweep.
	base, e := filepath.Abs(dir.Name())
	if e != nil {
		return e
	}
	source := "restore:" + hexID()
	target := filepath.Join(base, dst)
	journal := c.state("downloads", source, target, "", "", "")
	unlock, e := checkpointLock(journal)
	if e != nil {
		return e
	}
	defer unlock()
	tmpName := ".bucketport-" + filepath.Base(journal) + ".part"
	tmp, e := dir.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	var held os.FileInfo
	var recorded bool
	defer func() {
		// Never unlink a replacement. Keep the receipt on cleanup failure.
		current, err := dir.Lstat(tmpName)
		if err == nil {
			if held == nil || !os.SameFile(held, current) {
				err = fail("恢复临时文件身份已改变，保留断点")
			} else {
				err = dir.Remove(tmpName)
			}
		}
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil && recorded {
			err = safeRemove(journal)
		}
		if err != nil {
			result = errors.Join(result, err)
		}
	}()
	defer tmp.Close()
	st, e := tmp.Stat()
	if e != nil {
		return e
	}
	held = st
	identity, e := fileIdentity(tmp, st)
	if e != nil {
		return e
	}
	cp := downloadState{Pending: locator{Source: source}, Group: c.taskGroup, Target: target, ObjectID: digestID(source, target), Partial: filepath.Join(base, tmpName), Birth: downloadBirth(tmp, st), Device: identity.Device, Inode: identity.Inode}
	if e = writeCheckpoint(journal, cp); e != nil {
		return e
	}
	recorded = true
	if e = fillStreamMember(dir, tmp, v, r, checkHash); e != nil {
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	// A restored mode may forbid reopening the file for reading.
	named, err := dir.Lstat(tmpName)
	if err != nil {
		return err
	}
	if !named.Mode().IsRegular() || !os.SameFile(st, named) {
		return fail("restore temporary file was replaced")
	}
	if e = publishFile(dir, tmpName, dst, ow); e != nil {
		return e
	}
	return syncDownloadDir(dir)
}

func fillStreamMember(dir *os.Root, tmp *os.File, v restoreMember, r io.Reader, checkHash bool) error {
	var e error
	var dest io.Writer = tmp
	sum := sha256.New()
	if checkHash {
		dest = io.MultiWriter(tmp, sum)
	}
	n, e := io.Copy(dest, r)
	if e != nil {
		return e
	}
	if n != v.Size || checkHash && hex.EncodeToString(sum.Sum(nil)) != v.SHA {
		return fail("file checksum differs")
	}
	if e = tmp.Chmod(os.FileMode(v.Mode) & 0777); e != nil {
		return e
	}
	// Set the timestamp before link/rename, including O_TMPFILE downloads.
	if !v.ModTime.IsZero() {
		if e = memberTime(dir, tmp, v.ModTime); e != nil {
			return e
		}
	}
	if e = tmp.Sync(); e != nil {
		return e
	}
	return nil
}
