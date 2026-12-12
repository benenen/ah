package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/benenen/ah/internal/config"
)

func TestJumpGraphsExhaustively(t *testing.T) {
	const nodes = 4
	const missing = nodes
	const noJump = nodes + 1
	name := func(i int) string { return fmt.Sprintf("host%d", i) }
	for graph := range 6 * 6 * 6 * 6 {
		var reachable [nodes][nodes + 1]bool
		entries := make(map[string]config.Connection, nodes)
		digits := graph
		for i := range nodes {
			next := digits % 6
			digits /= 6
			var c config.Connection
			if next != noJump {
				c.Jump = name(next)
				reachable[i][next] = true
			}
			entries[name(i)] = c
		}
		for k := range nodes {
			for i := range nodes {
				for j := range nodes + 1 {
					reachable[i][j] = reachable[i][j] || (reachable[i][k] && reachable[k][j])
				}
			}
		}
		for i := range nodes {
			valid := !reachable[i][missing]
			for j := range nodes {
				valid = valid && !(reachable[i][j] && reachable[j][j])
			}
			if err := validateJumpChainFor(entries, name(i)); (err == nil) != valid {
				t.Fatalf("graph %d from %s: valid=%v: %v", graph, name(i), valid, err)
			}
		}
	}

	entries := map[string]config.Connection{name(0): {}}
	for length := 1; length <= 40; length++ {
		entries[name(length-1)] = config.Connection{}
		if length > 1 {
			entries[name(length-2)] = config.Connection{Jump: name(length - 1)}
		}
		if err := validateJumpChainFor(entries, name(0)); (err == nil) != (length <= 32) {
			t.Fatalf("chain of length %d: %v", length, err)
		}
	}
}

func TestBackupKeepFlagBounds(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"cp", "sync"} {
		for _, keep := range []int{-100, -1, 0, 1, 2, 999, 1000, 1001} {
			for _, backup := range []bool{false, true} {
				args := []string{command, "--dry-run", "--backup-keep", strconv.Itoa(keep)}
				if command == "cp" {
					args = append(args, "-r")
				}
				if backup {
					args = append(args, "--backup")
				}
				got, err := execute(t, append(args, src, dst)...)
				valid := backup && keep >= 1 && keep <= 1000
				if (err == nil) != valid {
					t.Fatalf("%v: valid=%v: %s %v", args, valid, got, err)
				}
				if !backup && !strings.Contains(err.Error(), "--backup-keep requires --backup") {
					t.Fatalf("%v: %v", args, err)
				}
			}
		}
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("preview changed destination: %v", err)
	}
}

func BenchmarkNormalizeTags(b *testing.B) {
	for _, n := range []int{4, 4096} {
		tags := make([]string, n)
		for i := range tags {
			tags[i] = fmt.Sprintf("server-%04d", i)
		}
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			for b.Loop() {
				if len(normalizeTags(tags)) != n {
					b.Fatal("lost tags")
				}
			}
		})
	}
}

func FuzzTagEdits(f *testing.F) {
	f.Add(" prod,Prod, QA ,ς,Σ,σ,ſ,S,İ,i,K,K", "σ,qa")
	f.Add("a,b", "a,missing")
	f.Fuzz(func(t *testing.T, raw, drop string) {
		if len(raw)+len(drop) > 2048 {
			t.Skip()
		}
		var want []string
		for _, v := range strings.Split(raw, ",") {
			v = strings.TrimSpace(v)
			if v != "" && !(config.Connection{Tags: want}).HasTag(v) {
				want = append(want, v)
			}
		}
		got := normalizeTags(strings.Split(raw, ","))
		if !slices.Equal(got, want) {
			t.Fatalf("normalized %q want %q", got, want)
		}
		remove := strings.Split(drop, ",")
		valid := true
		for i, v := range remove {
			remove[i] = strings.TrimSpace(v)
			if remove[i] != "" && !(config.Connection{Tags: want}).HasTag(remove[i]) {
				valid = false
			}
		}
		left, err := removeTags(got, remove)
		if (err == nil) != valid || !slices.Equal(got, want) {
			t.Fatalf("input %q, valid %v, error %v", got, valid, err)
		}
		if valid && !slices.Equal(left, slices.DeleteFunc(want, (config.Connection{Tags: remove}).HasTag)) {
			t.Fatalf("remaining %q", left)
		}
	})
}

func TestFlagScope(t *testing.T) {
	for group, flags := range map[string][]string{
		"history": {"json", "status", "connection", "after", "before", "limit"},
		"forward": {"reconnect", "continue-on-error"},
	} {
		cmd, _, err := New().Find([]string{group})
		if err != nil {
			t.Fatal(err)
		}
		for _, sub := range append(cmd.Commands(), cmd) {
			want := sub == cmd || sub.Name() == "search" || sub.Name() == "start" || sub.Name() == "restart"
			for _, flag := range flags {
				if (sub.Flag(flag) != nil) != want {
					t.Errorf("%s --%s want accepted=%v", sub.CommandPath(), flag, want)
				}
			}
		}
	}
}

// Constancy on each edge of SimpleFold gives constancy on the entire cycle.
// The representative must belong to that cycle, ruling out collisions.
func TestTagFoldAllRunes(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		key := foldTag(string(r))
		if key != foldTag(string(unicode.SimpleFold(r))) || !strings.EqualFold(key, string(r)) {
			t.Fatalf("folded %U to %q", r, key)
		}
	}
}

func FuzzForwardTableCell(f *testing.F) {
	f.Add("first line\nsecond\tline\r")
	f.Fuzz(func(t *testing.T, message string) {
		got := sanitizeSingleLine(message)
		want := []byte(message)
		for i, b := range want {
			switch b {
			case '\r', '\n', '\t':
				want[i] = ' '
			}
		}
		if got != strings.TrimSpace(string(want)) || sanitizeSingleLine(got) != got {
			t.Fatalf("%q -> %q", message, got)
		}
	})
}
