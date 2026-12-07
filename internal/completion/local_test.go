package completion

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

func TestLocalPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "local 中文.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "local-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	got, err := LocalPaths(filepath.Join(dir, "loc"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "local 中文.txt"), filepath.Join(dir, "local-dir") + "/"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("local completion %q want %q", got, want)
	}
	if _, err := LocalPaths("~root"); err == nil {
		t.Fatal("~user must be rejected")
	}
	if _, err := LocalPaths("a\nb"); err == nil {
		t.Fatal("control character in path must be rejected")
	}
}

func TestLocalPathsRejectsAllUnicodeControls(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "candidate")
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.IsControl(r) {
			continue
		}
		got, err := LocalPaths(prefix + string(r))
		if err == nil || !strings.Contains(err.Error(), "control characters") || len(got) != 0 {
			t.Fatalf("%U produced %q, %v", r, got, err)
		}
	}
}
