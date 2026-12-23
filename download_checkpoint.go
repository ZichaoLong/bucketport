package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// Keep the lock in the destination directory: separate users, state directories
// and clients sharing this filesystem all coordinate on the same filename.
func downloadLock(dir *os.Root, target string) (func(), error) {
	return acquireDownload(dir, target, lockFile)
}

// Publish a complete ownership marker, so a crash cannot leave a zero-byte
// lock on filesystems supporting anonymous inodes. Never adopt an unknown lock.
func openDownloadLock(dir *os.Root, name, marker string) (*os.File, bool, error) {
	if tmp, publish, release := anonymousMember(dir, name); tmp != nil {
		defer release()
		if _, e := tmp.WriteString(marker); e != nil {
			tmp.Close()
			return nil, false, e
		}
		if _, e := tmp.Seek(0, 0); e != nil {
			tmp.Close()
			return nil, false, e
		}
		e := publish()
		if e == nil {
			return tmp, false, nil
		}
		tmp.Close()
		if errors.Is(e, os.ErrExist) {
			return nil, false, e
		}
	}
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	return f, err == nil, err
}

func acquireDownload(dir *os.Root, target string, acquire func(*os.File) error) (func(), error) {
	id := digestID("download-lock", target)
	name := ".bucketport-" + id + ".lock"
	marker := "Bucketport download lock " + id + "\n"
	for {
		f, created, err := openDownloadLock(dir, name, marker)
		if errors.Is(err, os.ErrExist) {
			f, err = openRegularAt(dir, name, os.O_RDWR)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		if err = acquire(f); err != nil {
			f.Close()
			return nil, err
		}
		held, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		named, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(held, named) {
			f.Close()
			continue // the previous holder retired this inode while we waited
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		owned := created
		if created {
			if _, err = f.WriteString(marker); err != nil {
				f.Close()
				return nil, err
			}
		} else {
			data, err := io.ReadAll(io.LimitReader(f, int64(len(marker)+1)))
			if err != nil {
				f.Close()
				return nil, err
			}
			owned = string(data) == marker
			// A process may have stopped before writing its marker. Borrow an
			// empty lock without deleting a file of unproven ownership.
			if !owned && len(data) != 0 {
				f.Close()
				return nil, fail("unrecognized destination lock: %s", name)
			}
		}
		return func() {
			if owned {
				// Detach the name before waking waiters. An open Windows handle
				// may postpone deletion until the final waiter closes it.
				if st, err := dir.Lstat(name); err == nil && os.SameFile(held, st) {
					if runtime.GOOS != "windows" {
						_ = dir.Remove(name)
					} else {
						discard := ".bp-" + hexID()
						if dir.Rename(name, discard) == nil {
							f.Close()
							_ = dir.Remove(discard)
							return
						}
					}
				}
			}
			f.Close()
		}, nil
	}
}

func readDownloadAt(dir *os.Root, name string) (downloadState, error) {
	var cp downloadState
	f, err := openRegularAt(dir, name, os.O_RDONLY)
	if err != nil {
		return cp, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 32769))
	if err != nil {
		return cp, err
	}
	if len(b) > 32768 {
		return cp, fail("invalid download checkpoint")
	}
	err = json.Unmarshal(b, &cp)
	return cp, err
}

func saveDownloadAt(dir *os.Root, name string, cp downloadState) error {
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	tmp := ".bp-" + hexID()
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = dir.Rename(tmp, name); err != nil {
		return err
	}
	return syncDownloadDir(dir)
}

func partialIdentity(dir *os.Root, name string, cp downloadState) error {
	f, err := openRegularAt(dir, name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	id, err := fileIdentity(f, st)
	if err != nil {
		return err
	}
	if cp.Device != id.Device || cp.Inode != id.Inode || cp.Birth != 0 && cp.Birth != downloadBirth(f, st) {
		return fail("partial download was replaced: %s", name)
	}
	return nil
}

// Publish the identity before giving the new payload its deterministic name.
// A crash during initialization can thus be resumed without adopting an orphan.
func prepareDownload(dir *os.Root, part, side, journal string, expected downloadState) (downloadState, error) {
	cp, err := readDownloadAt(dir, side)
	switch {
	case err == nil:
		if cp.ObjectID != expected.ObjectID || cp.Partial != expected.Partial || cp.Target != expected.Target {
			return cp, fail("download checkpoint belongs to a different object or destination")
		}
	case errors.Is(err, os.ErrNotExist):
		legacy := downloadState{}
		err = readJSON(journal, &legacy)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return cp, err
		}
		_, partErr := dir.Lstat(part)
		switch {
		case partErr == nil:
			if err != nil || legacy.Partial != expected.Partial || legacy.ObjectID != "" {
				return cp, fail("partial download lacks its ownership record; preserve or move aside %s", expected.Partial)
			}
			if err = partialIdentity(dir, part, legacy); err != nil {
				return cp, err
			}
			cp = legacy
			cp.Target, cp.ObjectID = expected.Target, expected.ObjectID
		case errors.Is(partErr, os.ErrNotExist):
			cp = expected
			cp.Staging = ".bp-" + hexID()
			f, err := dir.OpenFile(cp.Staging, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if err != nil {
				return cp, err
			}
			st, err := f.Stat()
			if err == nil {
				var id fileMark
				id, err = fileIdentity(f, st)
				cp.Device, cp.Inode, cp.Birth = id.Device, id.Inode, downloadBirth(f, st)
			}
			f.Close()
			if err != nil {
				dir.Remove(cp.Staging)
				return cp, err
			}
		default:
			return cp, partErr
		}
		if err = saveDownloadAt(dir, side, cp); err != nil {
			if _, statErr := dir.Lstat(side); cp.Staging != "" && errors.Is(statErr, os.ErrNotExist) {
				_ = dir.Remove(cp.Staging)
			}
			return cp, err
		}
	default:
		return cp, err
	}
	if cp.Staging != "" {
		if len(cp.Staging) != 36 || cp.Staging[:4] != ".bp-" || !validDigest(cp.Staging[4:], 16) {
			return cp, fail("invalid partial download staging name")
		}
		if _, err = dir.Lstat(part); errors.Is(err, os.ErrNotExist) {
			if err = partialIdentity(dir, cp.Staging, cp); err != nil {
				return cp, err
			}
			if err = dir.Rename(cp.Staging, part); err != nil {
				return cp, err
			}
		} else if err != nil {
			return cp, err
		}
		cp.Staging = ""
	}
	if err = partialIdentity(dir, part, cp); err != nil {
		return cp, err
	}
	// The volatile record is only a locator for purge. Progress lives with the data.
	err = writeCheckpoint(journal, cp)
	return cp, err
}

func finishDownload(dir *os.Root, side, journal string) error {
	if err := dir.Remove(side); err != nil {
		return err
	}
	if err := syncDownloadDir(dir); err != nil {
		return err
	}
	return safeRemove(journal)
}

func cleanDownloadLocator(journalName string, index downloadState) error {
	part := ".bucketport-" + journalName + ".part"
	parent := filepath.Dir(index.Target)
	if !filepath.IsAbs(index.Target) || filepath.Join(parent, part) != index.Partial || !validDigest(index.ObjectID, 32) {
		return nil
	}
	dir, err := os.OpenRoot(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	unlock, err := downloadLock(dir, filepath.Base(index.Target))
	if err != nil {
		return err
	}
	defer unlock()
	return removeDownloadPartial(dir, part, index)
}
func removeDownloadPartial(dir *os.Root, part string, index downloadState) error {
	cp, err := readDownloadAt(dir, part+".resume")
	missing := errors.Is(err, os.ErrNotExist)
	if missing {
		// A restore has no resume sidecar. Ordinary downloads can lose
		// theirs too. The identity in the journal still pins the file.
		cp = index
	} else if err != nil {
		return err
	}
	if cp.ObjectID != index.ObjectID || cp.Partial != index.Partial || cp.Device != index.Device || cp.Inode != index.Inode || cp.Birth != index.Birth || cp.Target != index.Target {
		return fail("下载临时文件记录不一致，已保留")
	}
	if err = partialIdentity(dir, part, cp); err == nil {
		if err = dir.Remove(part); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if missing {
		return nil
	}
	return dir.Remove(part + ".resume")
}
