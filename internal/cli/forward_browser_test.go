package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/benenen/ah/internal/config"
	"github.com/benenen/ah/internal/testutil"
	"golang.org/x/crypto/ssh"
)

func TestForwardBrowserArguments(t *testing.T) {
	for _, page := range []string{"file:///etc/hosts", "javascript:alert(1)", "http:///missing", "https://user:secret@example.com", "--version", "https://bad\\host/"} {
		out, err := execute(t, "f", "browser", "dev", page, "--browser", "missing-test-browser")
		if err == nil || strings.Contains(out+err.Error(), "secret") {
			t.Fatalf("invalid URL accepted or leaked: %v", err)
		}
	}
	if _, err := execute(t, "f", "browser", "dev", "https://example.com", "--browser", "missing-test-browser"); !errors.Is(err, os.ErrNotExist) && (err == nil || !strings.Contains(err.Error(), "missing-test-browser")) {
		t.Fatalf("missing browser: %v", err)
	}
}

func TestForwardBrowserCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("TMPDIR", dir)
	server := testutil.StartForwardSSH(t, func(ch ssh.NewChannel) { _ = ch.Reject(ssh.Prohibited, "unused") })
	p := filepath.Join(dir, "config")
	if err := (config.Store{Path: p}).Update(context.Background(), func(m map[string]config.Connection) error { m["dev"] = server.Connection; return nil }); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "started")
	t.Setenv("AH_TEST_STARTED", marker)
	browser := filepath.Join(dir, "browser")
	if err := os.WriteFile(browser, []byte("#!/bin/sh\n: > \"$AH_TEST_STARTED\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := New()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", p, "--known-hosts", server.KnownHosts, "f", "browser", "dev", "https://example.com", "--browser", browser})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("browser did not start: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("browser did not exit")
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "ah-browser-*")); err != nil || len(matches) > 0 {
		t.Fatalf("temporary profiles: %v %v", matches, err)
	}
}
