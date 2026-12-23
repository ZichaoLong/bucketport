package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	bolt "go.etcd.io/bbolt"
)

// Classify the failing write at its owner. A download can write to three
// different filesystems, and a scratch file may already have been unlinked.
const (
	checkpointSpace  = "checkpoint_space"
	indexSpace       = "index_space"
	destinationSpace = "destination_space"
	recordSpace      = "record_space"
)

type spaceDetail struct {
	Reason    string  `json:"reason"`
	State     string  `json:"state,omitempty"`
	Required  *uint64 `json:"required_bytes,omitempty"`
	Available *uint64 `json:"available_bytes,omitempty"`
	Inodes    *uint64 `json:"required_inodes,omitempty"`
	Free      *uint64 `json:"available_inodes,omitempty"`
	cause     error
}

func isSpaceError(err error) bool {
	if err == nil {
		return false
	}
	var f *Fault
	return errors.As(err, &f) && f.Space != nil
}

// Only a display hint from the local Linux client configuration. No shell
// expansion or execution, and no new configuration reads on successful I/O.
var quotaCommandPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*( [a-zA-Z0-9_-]+)*$`)

func quotaHint() string {
	if linuxService {
		cfg, err := clientSettingsFrom(checkpointConfig)
		if err == nil && len(cfg.QuotaCommand) <= 80 && quotaCommandPattern.MatchString(cfg.QuotaCommand) {
			return "运行 " + cfg.QuotaCommand + " 查看本站个人配额。"
		}
	}
	return ""
}

func (s spaceDetail) fault(code string) error {
	var area, action string
	switch code {
	case checkpointSpace:
		area = "Bucketport 断点空间"
		action = "用 bucketport pending 核对进度，用 bucketport cleanup --dry-run 预览可清理的任务。"
	case indexSpace:
		area = "Bucketport 临时索引空间"
		action = "请等待其他索引任务结束后重试。单次任务过大时请分批处理。"
	case recordSpace:
		area = "同步记录所在磁盘空间"
		action = "记录未完成，请核对目标并为 --record 指定新文件。" + quotaHint()
	case destinationSpace:
		area = "本地目标空间"
		action = "请释放目标空间或换用其他目录。" + quotaHint()
	}
	reason := "不足"
	switch s.Reason {
	case "quota":
		reason = "的可用配额不足"
	case "inodes":
		reason = "的文件数量额度（inode）不足"
	case "no_space":
		reason = "或文件数量额度（inode）不足"
	}
	msg := area + reason + "。"
	if s.Required != nil && s.Available != nil && *s.Required > *s.Available {
		msg += fmt.Sprintf("预计需要 %s，可用 %s。", readableSize(int64(*s.Required)), readableSize(int64(*s.Available)))
	} else if s.Required == nil && s.Available != nil {
		msg += fmt.Sprintf("可用 %s。", readableSize(int64(*s.Available)))
	}
	if s.Inodes != nil && s.Free != nil && *s.Inodes > *s.Free {
		msg += fmt.Sprintf("预计需要 %d 个 inode，可用 %d 个。", *s.Inodes, *s.Free)
	}
	return &Fault{Code: code, Message: msg + action, Space: &s}
}

func checkSpace(code string, need, free uint64, inodes uint64, availableInodes *uint64) error {
	s := spaceDetail{Reason: "bytes", Required: &need, Available: &free}
	if availableInodes != nil && inodes > *availableInodes {
		s.Reason = "inodes"
		s.Inodes, s.Free = &inodes, availableInodes
	} else if need <= free {
		return nil
	}
	return s.fault(code)
}

// EDQUOT alone cannot tell a byte quota from a file-count quota. statfs
// can also report the entire volume when a project has a smaller limit.
// Never present that value as the user's remaining quota.
func spaceError(code, dir string, err error) error {
	if err == nil {
		return nil
	}
	reason := diskFailure(err)
	if reason == "" || isSpaceError(err) {
		return err
	}
	s := spaceDetail{Reason: reason, cause: err}
	if dir != "" {
		if _, free := allocationInfo(dir); free != nil && *free == 0 {
			s.Reason = "inodes"
			s.Free = free
		} else if n, _, e := availableBytes(dir); e == nil && n == 0 {
			s.Available = &n
			if reason == "no_space" {
				s.Reason = "bytes"
			}
		}
	}
	return s.fault(code)
}

func fileSpaceError(code, file string, err error) error {
	if err == nil {
		return nil
	}
	return spaceError(code, filepath.Dir(file), err)
}

func writeCheckpoint(file string, v any) error {
	return fileSpaceError(checkpointSpace, file, writeJSON(file, v))
}

func lockCheckpoint(file string, acquire func(*os.File) error) (func(), error) {
	release, err := fileLockWith(lockPath(file), acquire)
	return release, fileSpaceError(checkpointSpace, file, err)
}

// On Unix the private directory is removed as soon as the index opens.
func scratchDBError(db *bolt.DB, err error) error {
	if err == nil {
		return nil
	}
	return fileSpaceError(indexSpace, filepath.Dir(db.Path()), err)
}

// Copy instead of mutating an error that may be shared by parallel workers.
// Only the caller at a known publication boundary can state the outcome.
func spaceState(err error, state, advice string) error {
	if !isSpaceError(err) {
		return err
	}
	f := *asFault(err)
	s := *f.Space
	if s.State != "" {
		return err
	}
	s.State = state
	f.Space = &s
	f.Message += advice
	return &f
}
