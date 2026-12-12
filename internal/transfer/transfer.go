// Package transfer copies regular files and directory trees between local and SFTP endpoints.
package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pkg/sftp"
)

type Endpoint struct{ Name, Path string }

var aliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func ParseEndpoint(value string) (Endpoint, error) {
	if value == "" || strings.ContainsFunc(value, unicode.IsControl) {
		return Endpoint{}, fmt.Errorf("invalid endpoint %q: path is empty or contains control characters", value)
	}
	if strings.HasPrefix(value, "./") || strings.HasPrefix(value, "../") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~/") || !strings.Contains(value, ":") {
		return Endpoint{Path: value}, nil
	}
	name, p, _ := strings.Cut(value, ":")
	if !aliasPattern.MatchString(name) || p == "" {
		return Endpoint{}, fmt.Errorf("invalid endpoint %q: expected NAME:PATH or a local path", value)
	}
	return Endpoint{Name: name, Path: p}, nil
}

// ResolvePath treats ~ as the SFTP login directory, never as a local home path.
func ResolvePath(client *sftp.Client, p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := client.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve remote home: %w", err)
		}
		return path.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/")), nil
	}
	if strings.HasPrefix(p, "~") {
		return "", fmt.Errorf("~user paths are not supported; use ~/ or an absolute path")
	}
	return p, nil
}

// Copy accepts a nil src or dst for the local filesystem. Non-nil clients use
// SFTP; Copy owns their I/O while running and closes them on cancellation.
// The destination is staged in the same directory; a hard link atomically publishes
// without clobbering, while --force atomically renames. SFTP destinations require
// the corresponding OpenSSH extension.
// Copy streams one regular file between the given filesystems.
func Copy(ctx context.Context, src, dst *sftp.Client, source, target string, opts Options) (n int64, err error) {
	if err = ctx.Err(); err != nil {
		return 0, err
	}
	defer closeOnCancel(ctx, src, dst)(&err)
	sourceFS, targetFS := filesystem{src}, filesystem{dst}
	source, err = sourceFS.resolve(source)
	if err != nil {
		return 0, err
	}
	target, err = targetFS.resolve(target)
	if err != nil {
		return 0, err
	}
	beforeOpen, statErr := sourceFS.Stat(source)
	if statErr != nil {
		return 0, fmt.Errorf("stat source: %w", statErr)
	}
	if beforeOpen.IsDir() {
		return 0, fmt.Errorf("source is a directory (use -r/--recursive to copy directories): %s", source)
	}
	if !beforeOpen.Mode().IsRegular() {
		return 0, fmt.Errorf("source must be a regular file: %s", source)
	}
	if targetInfo, statErr := targetFS.Stat(target); statErr == nil && targetInfo.IsDir() {
		target = targetFS.join(target, sourceFS.base(source))
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return 0, fmt.Errorf("stat destination: %w", statErr)
	}
	if err = targetFS.requirePublish(opts); err != nil {
		return 0, err
	}
	n, unchanged, err := copyFile(ctx, sourceFS, targetFS, source, target, opts, opts.Progress)
	if unchanged && opts.Unchanged != nil {
		opts.Unchanged(target)
	}
	return n, err
}

// Options control how Copy and CopyTree publish destination files.
type Options struct {
	Resume        bool
	PreserveTimes bool
	Fast          bool
	// BandwidthLimit caps transfer throughput in bytes per second (0 disables).
	BandwidthLimit int64
	// Force replaces existing destination files; for CopyTree it also merges
	// into an existing destination directory.
	Force bool
	// BackupKeep > 0 hard-links an existing destination file to
	// bak.NAME.bak-TIMESTAMP before replacing it, first deleting the oldest
	// backups of that file so at most BackupKeep remain. It implies Force.
	BackupKeep int
	// Progress, when non-nil, receives running and total byte counts. It must
	// be cheap and non-blocking.
	Progress func(copied, total int64)
	// Unchanged, when non-nil, receives each destination that was left alone
	// because replacing it would not change it: same content and permissions.
	Unchanged func(target string)

	// protect names a backup that pruning must keep: the one being restored.
	protect string
	// savedAs, when non-nil, receives the name of the backup this copy made.
	savedAs *string
}

// ParseBandwidthLimit parses a byte-per-second rate such as "500K", "10M",
// "1G" or a plain integer. "0" or empty disables rate limiting.
func ParseBandwidthLimit(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	upper := strings.ToUpper(s)
	var mult int64 = 1
	for _, unit := range []struct {
		suffix string
		factor int64
	}{
		{"GB", 1024 * 1024 * 1024},
		{"MB", 1024 * 1024},
		{"KB", 1024},
		{"G", 1024 * 1024 * 1024},
		{"M", 1024 * 1024},
		{"K", 1024},
		{"B", 1},
	} {
		if strings.HasSuffix(upper, unit.suffix) {
			mult = unit.factor
			s = strings.TrimSpace(s[:len(s)-len(unit.suffix)])
			break
		}
	}
	if s == "" || strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("invalid bandwidth limit %q", raw)
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("invalid bandwidth limit %q", raw)
	}
	if val > 0 && val > (1<<63-1)/mult {
		return 0, fmt.Errorf("bandwidth limit %q overflows int64", raw)
	}
	return val * mult, nil
}

func (o Options) replace() bool { return o.Force || o.BackupKeep > 0 }

// closeOnCancel closes the SFTP clients when ctx ends so blocked I/O returns.
// The returned function stops watching and adds ctx's error to *err.
func closeOnCancel(ctx context.Context, src, dst *sftp.Client) func(*error) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			if src != nil {
				_ = src.Close()
			}
			if dst != nil {
				_ = dst.Close()
			}
		case <-done:
		}
	}()
	return func(err *error) {
		close(done)
		<-stopped
		if ctx.Err() != nil {
			*err = errors.Join(*err, ctx.Err())
		}
	}
}

// requirePublish checks for the SFTP extensions that publish a staged file.
func (f filesystem) requirePublish(opts Options) error {
	if f.client == nil {
		return nil
	}
	if !opts.replace() || opts.BackupKeep > 0 {
		if _, ok := f.client.HasExtension("hardlink@openssh.com"); !ok {
			return fmt.Errorf("destination server must support hardlink@openssh.com for atomic no-clobber copy and backups")
		}
	}
	if opts.replace() {
		if _, ok := f.client.HasExtension("posix-rename@openssh.com"); !ok {
			return fmt.Errorf("destination server must support posix-rename@openssh.com to replace files")
		}
	}
	return nil
}

// copyFile stages source next to the exact target path and publishes it. It
// refuses an existing target unless force, and never replaces a directory. A
// target that already matches source in content and permissions is left
// untouched (no replacement, no backup) and reported as unchanged.
func copyFile(ctx context.Context, sourceFS, targetFS filesystem, source, target string, opts Options, progress func(copied, total int64)) (n int64, unchanged bool, err error) {
	n, err = copyOrSkip(ctx, sourceFS, targetFS, source, target, opts, progress, &unchanged)
	return n, unchanged, err
}

func copyOrSkip(ctx context.Context, sourceFS, targetFS filesystem, source, target string, opts Options, progress func(copied, total int64), unchanged *bool) (n int64, err error) {
	force := opts.replace()
	in, err := sourceFS.Open(source)
	if err != nil {
		return 0, fmt.Errorf("open source: %w", err)
	}
	inputClosed := false
	defer func() {
		if !inputClosed {
			err = errors.Join(err, in.Close())
		}
	}()
	info, err := in.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat source: %w", err)
	}
	if info.IsDir() {
		return 0, fmt.Errorf("source is a directory (use -r/--recursive to copy directories): %s", source)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("source must be a regular file: %s", source)
	}
	if existing, statErr := targetFS.Lstat(target); statErr == nil {
		if !force {
			return 0, fmt.Errorf("destination exists (use --force to replace): %s", target)
		}
		if existing.IsDir() {
			return 0, fmt.Errorf("destination is a directory: %s", target)
		}
		if existing.Mode().IsRegular() && existing.Size() == info.Size() && existing.Mode().Perm() == info.Mode().Perm() {
			var same bool
			if opts.Fast {
				same = existing.ModTime().Truncate(time.Second).Equal(info.ModTime().Truncate(time.Second))
			} else {
				same, err = sameContent(ctx, in, targetFS, target)
				if err != nil {
					return 0, err
				}
				if !same {
					if _, err := in.Seek(0, io.SeekStart); err != nil {
						return 0, fmt.Errorf("rewind source: %w", err)
					}
				}
			}
			if same {
				*unchanged = true
				if progress != nil {
					progress(info.Size(), info.Size())
				}
				return 0, nil
			}
		}
	} else if !os.IsNotExist(statErr) {
		return 0, fmt.Errorf("stat destination: %w", statErr)
	}
	if opts.Resume {
		return resumeFile(ctx, targetFS, source, target, in, info, opts, progress, &inputClosed)
	}
	tmp := targetFS.join(targetFS.dir(target), ".ah-copy-"+rand.Text())
	out, err := targetFS.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return 0, fmt.Errorf("create destination temporary file: %w", err)
	}
	outputClosed := false
	published := false
	defer func() {
		if !outputClosed {
			err = errors.Join(err, out.Close())
		}
		if !published {
			if cleanupErr := targetFS.Remove(tmp); cleanupErr != nil && !os.IsNotExist(cleanupErr) {
				err = errors.Join(err, fmt.Errorf("remove temporary file %s (may need manual cleanup): %w", tmp, cleanupErr))
			}
		}
	}()
	if err = out.Chmod(0600); err != nil {
		return 0, fmt.Errorf("restrict temporary file permissions: %w", err)
	}
	// Wrappers prevent io.Copy from invoking optimized methods that bypass the bounded buffer.
	var reader io.Reader = contextReader{ctx, in}
	if opts.BandwidthLimit > 0 {
		reader = &rateLimitedReader{ctx: ctx, in: reader, limit: opts.BandwidthLimit}
	}
	if progress != nil {
		reader = &progressReader{in: reader, total: info.Size(), cb: progress}
	}
	n, err = io.CopyBuffer(contextWriter{ctx, out}, reader, make([]byte, 128*1024))
	if err != nil {
		return n, fmt.Errorf("transfer data: %w", err)
	}
	if err = in.Close(); err != nil {
		inputClosed = true
		return n, fmt.Errorf("close source: %w", err)
	}
	inputClosed = true
	if err = out.Chmod(info.Mode().Perm()); err != nil {
		return n, fmt.Errorf("set destination permissions: %w", err)
	}
	if err = out.Close(); err != nil {
		outputClosed = true
		return n, fmt.Errorf("close destination: %w", err)
	}
	outputClosed = true
	if err := targetFS.publish(ctx, tmp, target, info, opts); err != nil {
		return n, err
	}
	if !force {
		if err = targetFS.Remove(tmp); err != nil {
			return n, fmt.Errorf("destination published but failed to remove temporary file %s: %w", tmp, err)
		}
	}
	published = true
	return n, nil
}

// publish makes a closed staging file visible. After a hard link, the caller
// still owns the temporary name and handles cleanup according to the copy mode.
func (targetFS filesystem) publish(ctx context.Context, tmp, target string, info os.FileInfo, opts Options) error {
	if opts.PreserveTimes {
		if err := targetFS.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
			return fmt.Errorf("set destination timestamps: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.BackupKeep > 0 {
		saved, err := targetFS.backup(target, opts.BackupKeep, opts.protect)
		if err != nil {
			return err
		}
		if opts.savedAs != nil {
			*opts.savedAs = saved
		}
	}
	var err error
	if opts.replace() {
		err = targetFS.PosixRename(tmp, target)
	} else {
		err = targetFS.Link(tmp, target)
	}
	if err != nil {
		return fmt.Errorf("publish destination: %w", err)
	}
	return nil
}

// sameContent reports whether in (read from its current offset) and the file at
// target hold identical bytes. It stops at the first difference.
func sameContent(ctx context.Context, in io.Reader, targetFS filesystem, target string) (same bool, err error) {
	existing, err := targetFS.Open(target)
	if err != nil {
		return false, fmt.Errorf("open destination for comparison: %w", err)
	}
	defer func() { err = errors.Join(err, existing.Close()) }()
	a, b := make([]byte, 128*1024), make([]byte, 128*1024)
	src, dst := contextReader{ctx, in}, contextReader{ctx, existing}
	for {
		na, errA := io.ReadFull(src, a)
		nb, errB := io.ReadFull(dst, b)
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return false, fmt.Errorf("read source: %w", errA)
		}
		if errB != nil && errB != io.EOF && errB != io.ErrUnexpectedEOF {
			return false, fmt.Errorf("read destination: %w", errB)
		}
		if na != nb || !bytes.Equal(a[:na], b[:nb]) {
			return false, nil
		}
		if errA != nil || errB != nil {
			return errA != nil && errB != nil, nil
		}
	}
}

// Backups of NAME are named bak.NAME.bak-TIMESTAMP in NAME's directory.
const backupPrefix, backupMarker = "bak.", ".bak-"

// backupLayout is a fixed-width UTC timestamp, so names sort chronologically.
const backupLayout = "20060102T150405.000000000Z"

// isBackupFile reports whether name strictly matches bak.NAME.bak-TIMESTAMP.
func isBackupFile(name string) bool {
	rest, ok := strings.CutPrefix(name, backupPrefix)
	if !ok {
		return false
	}
	idx := strings.LastIndex(rest, backupMarker)
	if idx <= 0 {
		return false
	}
	_, err := time.Parse(backupLayout, rest[idx+len(backupMarker):])
	return err == nil
}

// backup hard-links an existing regular target to a new timestamped name,
// returned as saved, after pruning that file's oldest backups to keep-1. The
// protected backup is never pruned, so keeping it may leave keep+1 backups. A
// missing target needs no backup.
func (f filesystem) backup(target string, keep int, protect string) (saved string, err error) {
	info, err := f.Lstat(target)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat destination for backup: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot back up non-regular destination: %s", target)
	}
	backups, err := f.Backups(target)
	if err != nil {
		return "", err
	}
	count := len(backups)
	for _, old := range backups {
		if count < keep {
			break
		}
		if old == protect {
			continue
		}
		if err := f.Remove(old); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("remove old backup: %w", err)
		}
		count--
	}
	name := f.join(f.dir(target), backupPrefix+f.base(target)+backupMarker+time.Now().UTC().Format(backupLayout))
	if err := f.Link(target, name); err != nil {
		return "", fmt.Errorf("back up destination: %w", err)
	}
	return name, nil
}

// Backups lists target's backups, oldest first.
func (f filesystem) Backups(target string) ([]string, error) {
	backups, err := f.backups(target)
	names := make([]string, len(backups))
	for i, b := range backups {
		names[i] = b.Path
	}
	return names, err
}

// Backup is one saved version of a file.
type Backup struct {
	Path string
	Time time.Time // when the backup was taken, UTC
	Size int64
}

// backups lists target's backups, oldest first.
func (f filesystem) backups(target string) ([]Backup, error) {
	entries, err := f.ReadDir(f.dir(target))
	if err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}
	prefix := backupPrefix + f.base(target) + backupMarker
	var backups []Backup
	for _, e := range entries {
		stamp, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || !e.Mode().IsRegular() {
			continue
		}
		if taken, err := time.Parse(backupLayout, stamp); err == nil {
			backups = append(backups, Backup{Path: f.join(f.dir(target), e.Name()), Time: taken, Size: e.Size()})
		}
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].Path < backups[j].Path })
	return backups, nil
}

// ListBackups resolves target (nil client for local) and returns its backups,
// newest first.
func ListBackups(ctx context.Context, client *sftp.Client, target string) (resolved string, backups []Backup, err error) {
	if err = ctx.Err(); err != nil {
		return "", nil, err
	}
	defer closeOnCancel(ctx, nil, client)(&err)
	fs := filesystem{client}
	if resolved, err = fs.resolve(target); err != nil {
		return "", nil, err
	}
	resolved = fs.clean(resolved)
	backups, err = fs.backups(resolved)
	for i, j := 0, len(backups)-1; i < j; i, j = i+1, j-1 {
		backups[i], backups[j] = backups[j], backups[i]
	}
	return resolved, backups, err
}

// RestoreResult reports what Restore did.
type RestoreResult struct {
	// SavedAs is the backup of the version that was replaced; empty when the
	// target was missing or already identical.
	SavedAs string
	// Unchanged is set when the target already matched the backup.
	Unchanged bool
}

// Restore puts the backup at path back in place of target, atomically. The
// current target is first backed up like cp --backup (keeping at most keep
// backups, never pruning the one restored), so a restore can itself be undone.
// Nothing changes when target already matches the backup. path must be one of
// ListBackups(target).
func Restore(ctx context.Context, client *sftp.Client, target, path string, keep int) (result RestoreResult, err error) {
	if keep < 1 {
		return result, fmt.Errorf("keep must be at least 1")
	}
	resolved, backups, err := ListBackups(ctx, client, target)
	if err != nil {
		return result, err
	}
	found := false
	for _, b := range backups {
		found = found || b.Path == path
	}
	if !found {
		return result, fmt.Errorf("%s is not a backup of %s", path, resolved)
	}
	defer closeOnCancel(ctx, nil, client)(&err)
	fs := filesystem{client}
	opts := Options{BackupKeep: keep, protect: path, savedAs: &result.SavedAs}
	if err = fs.requirePublish(opts); err != nil {
		return result, err
	}
	_, result.Unchanged, err = copyFile(ctx, fs, fs, path, resolved, opts, nil)
	return result, err
}

// ResolveLocalPath expands the current user's home and returns an absolute path.
func ResolveLocalPath(p string) (string, error) {
	if p == "" || strings.ContainsFunc(p, unicode.IsControl) {
		return "", fmt.Errorf("invalid local path")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve local home: %w", err)
		}
		p = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
	} else if strings.HasPrefix(p, "~") {
		return "", fmt.Errorf("~user paths are not supported; use ~/ or an absolute path")
	}
	return filepath.Abs(p)
}

type transferFile interface {
	io.Reader
	io.Writer
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
	Chmod(os.FileMode) error
}

// filesystem adapts only the operations needed by the shared copy algorithm.
type filesystem struct{ client *sftp.Client }

func (f filesystem) resolve(p string) (string, error) {
	if f.client == nil {
		return ResolveLocalPath(p)
	}
	return ResolvePath(f.client, p)
}
func (f filesystem) Stat(p string) (os.FileInfo, error) {
	if f.client == nil {
		return os.Stat(p)
	}
	return f.client.Stat(p)
}
func (f filesystem) Lstat(p string) (os.FileInfo, error) {
	if f.client == nil {
		return os.Lstat(p)
	}
	return f.client.Lstat(p)
}
func (f filesystem) Open(p string) (transferFile, error) {
	if f.client == nil {
		return os.Open(p)
	}
	return f.client.Open(p)
}
func (f filesystem) OpenFile(p string, flags int) (transferFile, error) {
	if f.client == nil {
		return os.OpenFile(p, flags, 0600)
	}
	return f.client.OpenFile(p, flags)
}
func (f filesystem) Remove(p string) error {
	if f.client == nil {
		return os.Remove(p)
	}
	return f.client.Remove(p)
}
func (f filesystem) PosixRename(a, b string) error {
	if f.client == nil {
		return os.Rename(a, b)
	}
	return f.client.PosixRename(a, b)
}
func (f filesystem) Link(a, b string) error {
	if f.client == nil {
		return os.Link(a, b)
	}
	return f.client.Link(a, b)
}
func (f filesystem) ReadDir(p string) ([]os.FileInfo, error) {
	if f.client != nil {
		return f.client.ReadDir(p)
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	infos := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if os.IsNotExist(err) {
			continue // removed while listing
		}
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return infos, nil
}
func (f filesystem) Mkdir(p string) error {
	if f.client == nil {
		return os.Mkdir(p, 0700)
	}
	if err := f.client.Mkdir(p); err != nil {
		return err
	}
	return f.client.Chmod(p, 0700)
}
func (f filesystem) Chmod(p string, mode os.FileMode) error {
	if f.client == nil {
		return os.Chmod(p, mode)
	}
	return f.client.Chmod(p, mode)
}
func (f filesystem) Chtimes(p string, atime, mtime time.Time) error {
	if f.client == nil {
		return os.Chtimes(p, atime, mtime)
	}
	return f.client.Chtimes(p, atime, mtime)
}
func (f filesystem) join(a, b string) string {
	if f.client == nil {
		return filepath.Join(a, b)
	}
	return path.Join(a, b)
}
func (f filesystem) base(p string) string {
	if f.client == nil {
		return filepath.Base(p)
	}
	return path.Base(p)
}
func (f filesystem) dir(p string) string {
	if f.client == nil {
		return filepath.Dir(p)
	}
	return path.Dir(p)
}

// progressReader reports cumulative bytes read to a callback for progress display.
// It deliberately implements only Read so io.CopyBuffer keeps using the bounded buffer.
type progressReader struct {
	in     io.Reader
	total  int64
	copied int64
	cb     func(copied, total int64)
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.in.Read(p)
	if n > 0 {
		r.copied += int64(n)
		r.cb(r.copied, r.total)
	}
	return n, err
}

type contextReader struct {
	ctx context.Context
	in  io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(p)
}

type contextWriter struct {
	ctx context.Context
	out io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.out.Write(p)
}

type rateLimitedReader struct {
	ctx   context.Context
	in    io.Reader
	limit int64
	start time.Time
	read  int64
}

func (r *rateLimitedReader) Read(p []byte) (int, error) {
	if r.start.IsZero() {
		r.start = time.Now()
	}
	maxChunk := max(4096, int(r.limit/10))
	if len(p) > maxChunk {
		p = p[:maxChunk]
	}
	n, err := r.in.Read(p)
	if n > 0 && r.limit > 0 {
		r.read += int64(n)
		expected := time.Duration((r.read/r.limit)*int64(time.Second) + ((r.read%r.limit)*int64(time.Second))/r.limit)
		if wait := expected - time.Since(r.start); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return n, r.ctx.Err()
			case <-timer.C:
			}
		}
	}
	return n, err
}
