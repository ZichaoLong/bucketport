package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Ephemeral, display-only information. Never spend the checkpoint quota on
// heartbeats or use them to decide whether to resume, discard or unlock a job.
type progressJob struct{ journal, token string }
type liveProgress map[progressJob]string

// A directory operation may hold a parent journal and several in-flight
// per-file journals. Never label one file with progress from its neighbours.
// Called with p.mu held. Filesystem access happens after releasing it.
func (p *progress) snapshots(now time.Time) map[progressJob]string {
	var lines map[progressJob]string
	add := func(job progressJob, f progressFrame) {
		if lines == nil {
			lines = map[progressJob]string{}
		}
		lines[job] = f.render(146, false)
	}
	for job := range p.jobs {
		if p.paused {
			add(job, progressFrame{progressStep: progressStep{label: "等待终端确认"}, elapsed: now.Sub(p.since)})
		} else {
			add(job, p.frame(now))
		}
	}
	for a := range p.activities {
		if a.job.journal != "" {
			f := progressFrame{elapsed: now.Sub(p.since)}
			a.describe(&f)
			f.setRate(now)
			add(a.job, f)
		}
	}
	return lines
}

func livePath(journal, token string, create bool) string {
	if journal == "" || token == "" {
		return ""
	}
	var dir string
	if linuxService {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("bucketport-progress-%d", os.Getuid()))
		if create {
			_ = os.Mkdir(dir, 0700)
		}
		if checkAccountDir(dir, os.Getuid()) != nil {
			return ""
		}
	} else {
		root, err := os.UserCacheDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(root, "bucketport", "progress")
	}
	return filepath.Join(dir, digestID(journal, token))
}

func (l liveProgress) update(lines map[progressJob]string) {
	for job, path := range l {
		if _, ok := lines[job]; !ok {
			_ = os.Remove(path)
			delete(l, job)
		}
	}
	for job, line := range lines {
		path := livePath(job.journal, job.token, true)
		if path == "" {
			continue
		}
		// The renderer excludes all user input, including names, links and arguments.
		// A full runtime directory must not prevent a transfer or a checkpoint.
		if writeAtomic(path, []byte(line), 0600) == nil {
			l[job] = path
		}
	}
}
func (l liveProgress) close() { l.update(nil) }

func (r pendingItem) live() string {
	if !r.Busy {
		return ""
	}
	path := livePath(r.file, r.token, false)
	if path == "" {
		return ""
	}
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() || st.Size() > 1024 || time.Since(st.ModTime()) > 8*time.Second {
		return ""
	}
	b, e := os.ReadFile(path)
	if e != nil || len(b) > 1024 {
		return ""
	}
	return safeLabel(string(b))
}
