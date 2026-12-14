// Package forward tracks local forwarding processes and their private control sockets.
package forward

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// Forward types. Records written before types existed are local forwards.
const (
	Local   = "local"   // local listener, target dialed by the SSH server (-L)
	Remote  = "remote"  // SSH server listener, target dialed locally (-R)
	Dynamic = "dynamic" // local SOCKS5 proxy, targets dialed by the SSH server (-D)
)

type Record struct {
	Reconnect       bool `json:",omitempty"`
	ContinueOnError bool `json:",omitempty"`
	ID              string
	Alias           string `json:",omitempty"`
	Group           string `json:",omitempty"`
	Type            string `json:",omitempty"`
	Name            string
	Listen          string
	Target          string
	PID             int
	Status          string
	Started         time.Time
	Error           string        `json:",omitempty"`
	Socket          string        `json:",omitempty"`
	ConfigPath      string        `json:",omitempty"`
	KeyPath         string        `json:",omitempty"`
	KnownHosts      string        `json:",omitempty"`
	WorkDir         string        `json:",omitempty"`
	KeepAlive       time.Duration `json:",omitempty"`
	Timeout         time.Duration `json:",omitempty"`
}

// Kind returns the forward type, treating an untyped record as Local.
func (r Record) Kind() string {
	if r.Type == "" {
		return Local
	}
	return r.Type
}

// Lock serializes lifecycle commands for an ID. Lock files must remain in place
// after deletion so that concurrent callers continue to lock the same inode.
func Lock(ctx context.Context, id string) (*flock.Flock, error) {
	p, err := recordPath(id)
	if err != nil {
		return nil, err
	}
	lock := flock.New(p+".lock", flock.SetPermissions(0600))
	locked, err := lock.TryLockContext(ctx, 20*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("forward %s is busy", id)
	}
	return lock, nil
}

// Remove requires the caller to hold Lock and to have stopped the worker.
func Remove(id string) error {
	r, err := Read(id)
	if err != nil {
		return err
	}
	if r.Status != "stopped" && r.Status != "failed" {
		return fmt.Errorf("forward %s is %s; stop it or use --force", id, r.Status)
	}
	p, _ := recordPath(id)
	return removeFiles(p)
}

// RemoveCorrupt deletes a record file that cannot be decoded, together with its
// log, and leaves the lock file in place like Remove does. The record's control
// socket is unreadable, so a worker started from it can be neither verified nor
// stopped: callers must warn that its listener may survive. Readable records are
// rejected so this cannot bypass the status check in Remove.
func RemoveCorrupt(id string) error {
	p, err := recordPath(id)
	if err != nil {
		return err
	}
	if _, err := Read(id); err == nil {
		return fmt.Errorf("forward %s is readable", id)
	}
	return removeFiles(p)
}

// IsStale reports whether a running or starting record has an unreachable
// control socket while ctx remains active.
func IsStale(ctx context.Context, r Record) (bool, error) {
	if r.Status != "running" && !(r.Status == "starting" && r.Socket != "") {
		return false, nil
	}
	if err := control(ctx, r, "ping"); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return true, nil
	}
	return false, nil
}

// RemoveStale deletes a stale record and its log without signaling its PID.
// The caller must hold Lock.
func RemoveStale(ctx context.Context, id string) error {
	r, err := Read(id)
	if err != nil {
		return err
	}
	stale, err := IsStale(ctx, r)
	if err != nil {
		return err
	}
	if !stale {
		return fmt.Errorf("forward %s is %s, not stale", id, r.Status)
	}
	p, _ := recordPath(id)
	return removeFiles(p)
}

func removeFiles(p string) error {
	if err := os.Remove(strings.TrimSuffix(p, ".json") + ".log"); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(p); err != nil {
		return err
	}
	_ = os.Remove(p + ".stale")
	return nil
}

func directory() (string, error) {
	root, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "ah", "forwards"), nil
}

func recordPath(id string) (string, error) {
	b, err := hex.DecodeString(id)
	if err != nil || len(b) != 8 {
		return "", fmt.Errorf("invalid forward ID %q", id)
	}
	dir, err := directory()
	return filepath.Join(dir, id+".json"), err
}

// LogPath returns the log file path for a forward ID.
func LogPath(id string) (string, error) {
	p, err := recordPath(id)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(p, ".json") + ".log", nil
}

// ResolveID resolves either a 16-hex forward ID or a saved record alias to an ID.
func ResolveID(ctx context.Context, idOrAlias string) (string, error) {
	if _, err := recordPath(idOrAlias); err == nil {
		return idOrAlias, nil
	}
	records, err := List(ctx)
	if err != nil {
		return "", err
	}
	var active, inactive []Record
	for _, r := range records {
		if r.Status == "corrupt" || r.Alias != idOrAlias {
			continue
		}
		if r.Status == "running" || r.Status == "starting" {
			active = append(active, r)
		} else {
			inactive = append(inactive, r)
		}
	}
	switch {
	case len(active) == 1:
		return active[0].ID, nil
	case len(active) > 1:
		return "", fmt.Errorf("forward alias %q matches multiple active forwards; specify an ID", idOrAlias)
	case len(inactive) == 1:
		return inactive[0].ID, nil
	case len(inactive) > 1:
		return "", fmt.Errorf("forward alias %q matches multiple records; specify an ID", idOrAlias)
	default:
		return "", fmt.Errorf("forward %q not found", idOrAlias)
	}
}

// Allocate reserves a unique ID before a process is started.
func Allocate(kind, name, listen, target string) (Record, error) {
	dir, err := directory()
	if err != nil {
		return Record{}, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return Record{}, err
	}
	var random [8]byte
	if _, err = rand.Read(random[:]); err != nil {
		return Record{}, err
	}
	r := Record{ID: hex.EncodeToString(random[:]), Type: kind, Name: name, Listen: listen, Target: target, Status: "starting", Started: time.Now()}
	p, _ := recordPath(r.ID)

	f, err := os.CreateTemp(dir, ".forward-*")
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(r)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return Record{}, err
	}
	// Publish complete JSON without overwriting an existing ID.
	return r, os.Link(f.Name(), p)
}

func Read(id string) (Record, error) {
	p, err := recordPath(id)
	if err != nil {
		return Record{}, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err = json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if r.ID != id {
		return r, fmt.Errorf("forward record ID mismatch")
	}
	return r, nil
}

func (r Record) Save() error {
	p, err := recordPath(r.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".forward-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

type Registration struct {
	Record    Record
	listener  net.Listener
	socketDir string
	done      chan struct{}
}

// Register publishes a running tunnel only after its SSH and TCP listeners exist.
func Register(r Record, cancel context.CancelFunc) (*Registration, error) {
	return register(r, cancel, "running")
}

// RegisterStarting exposes cancellation while SSH is still connecting.
func RegisterStarting(r Record, cancel context.CancelFunc) (*Registration, error) {
	return register(r, cancel, "starting")
}

func (r *Registration) Running() error {
	r.Record.Status = "running"
	return r.Record.Save()
}

func register(r Record, cancel context.CancelFunc, status string) (*Registration, error) {
	socketDir, err := os.MkdirTemp("", "ah-forward-")
	if err != nil {
		return nil, err
	}
	r.Socket = filepath.Join(socketDir, "control.sock")
	listener, err := net.Listen("unix", r.Socket)
	if err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	r.Status, r.PID = status, os.Getpid()
	if err = r.Save(); err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(socketDir)
		return nil, err
	}
	reg := &Registration{Record: r, listener: listener, socketDir: socketDir, done: make(chan struct{})}
	go func() {
		defer close(reg.done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
				_ = c.Close()
				continue
			}
			var request struct{ ID, Action string }
			err = json.NewDecoder(io.LimitReader(c, 1024)).Decode(&request)
			if err == nil && request.ID == r.ID && (request.Action == "ping" || request.Action == "stop") {
				err = json.NewEncoder(c).Encode(struct{ ID string }{r.ID})
				if err == nil && request.Action == "stop" {
					cancel()
				}
			}
			_ = c.Close()
		}
	}()
	return reg, nil
}

func (r *Registration) Close(runErr error) error {
	_ = r.listener.Close()
	<-r.done
	cleanupErr := os.RemoveAll(r.socketDir)
	r.Record.Socket = ""
	r.Record.Status = "stopped"
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		r.Record.Status, r.Record.Error = "failed", runErr.Error()
	}
	return errors.Join(cleanupErr, r.Record.Save())
}

func control(ctx context.Context, r Record, action string) error {
	if (r.Status != "running" && r.Status != "starting") || r.Socket == "" {
		return fmt.Errorf("forward %s is %s", r.ID, r.Status)
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", r.Socket)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	if err = json.NewEncoder(c).Encode(struct{ ID, Action string }{r.ID, action}); err != nil {
		return err
	}
	var response struct{ ID string }
	if err = json.NewDecoder(io.LimitReader(c, 1024)).Decode(&response); err != nil {
		return err
	}
	if response.ID != r.ID {
		return fmt.Errorf("forward control ID mismatch")
	}
	return nil
}

// List returns every record ordered by start time. A record file that cannot be
// read is reported with status "corrupt" instead of failing the whole listing;
// its control socket is unknown, so its worker can be neither verified nor stopped.
func List(ctx context.Context) ([]Record, error) {
	return list(ctx, time.Time{})
}

// ListAndPrune applies retention only for explicit forward ls invocations.
func ListAndPrune(ctx context.Context, now time.Time) ([]Record, error) {
	return list(ctx, now)
}

func list(ctx context.Context, pruneAt time.Time) ([]Record, error) {
	dir, err := directory()
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []Record
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(f.Name(), ".json")
		r, err := Read(id)
		if err != nil {
			records = append(records, Record{ID: id, Status: "corrupt", Error: err.Error()})
			continue
		}
		stale, err := IsStale(ctx, r)
		if err != nil {
			return nil, err
		}
		if !pruneAt.IsZero() && r.Alias == "" && ctx.Err() == nil && pruneRecord(r, stale, pruneAt) {
			continue
		}
		if stale {
			r.Status = "stale"
		}
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Started.Before(records[j].Started) })
	return records, nil
}

func Stop(ctx context.Context, id string) error {
	r, err := Read(id)
	if err != nil {
		return err
	}
	// Allocation precedes control-socket publication by a short startup window.
	for r.Status == "starting" && r.Socket == "" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		r, err = Read(id)
		if err != nil {
			return err
		}
	}
	if err = control(ctx, r, "stop"); err != nil {
		// The worker may have exited and removed its socket right before
		// persisting the final status; give it a brief window to finish saving.
		for range 10 {
			latest, readErr := Read(id)
			if readErr == nil && latest.Status != "running" && latest.Status != "starting" {
				return nil
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("stop forward %s: %w", id, err)
			case <-time.After(20 * time.Millisecond):
			}
		}
		return fmt.Errorf("stop forward %s: %w", id, err)
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		r, err = Read(id)
		if err != nil {
			return err
		}
		if r.Status != "running" && r.Status != "starting" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
