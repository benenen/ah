package forward

import (
	"os"
	"time"

	"github.com/gofrs/flock"
)

// Cleanup is best effort. Never wait for lifecycle commands or hide a record
// on failure. The worker replaces the JSON on status changes, so its mtime
// tracks termination even for old records that only store a start time.
func pruneRecord(r Record, stale bool, now time.Time) bool {
	p, err := recordPath(r.ID)
	if err != nil {
		return false
	}
	marker := p + ".stale"
	switch {
	case stale:
		// Track loss of contact separately: rewriting the worker's record
		// could overwrite a concurrent shutdown.
	case r.Status == "stopped" || r.Status == "failed":
		info, err := os.Stat(p)
		if err != nil || now.Sub(info.ModTime()) < 7*24*time.Hour {
			return false
		}
	case r.Status == "running" || (r.Status == "starting" && r.Socket != ""):
		// A successful ping resets the grace period.
		_ = os.Remove(marker)
		return false
	default:
		return false
	}

	lock := flock.New(p+".lock", flock.SetPermissions(0600))
	if ok, err := lock.TryLock(); err != nil || !ok {
		return false
	}
	defer lock.Unlock()
	current, err := Read(r.ID)
	if err != nil || current != r {
		return false
	}
	info, err := os.Stat(p)
	if err != nil {
		return false
	}
	if stale {
		first, err := os.Lstat(marker)
		if err == nil && !first.Mode().IsRegular() {
			return false
		}
		if os.IsNotExist(err) || (err == nil && first.ModTime().Before(info.ModTime())) {
			if err == nil {
				_ = os.Remove(marker)
			}
			if f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
				_ = f.Close()
			}
			return false
		}
		if err != nil || now.Sub(first.ModTime()) < 24*time.Hour {
			return false
		}
	} else if now.Sub(info.ModTime()) < 7*24*time.Hour {
		return false
	}
	return removeFiles(p) == nil
}
