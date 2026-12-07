package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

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
