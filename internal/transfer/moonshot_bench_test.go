package transfer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkDiffFlatSFTP(b *testing.B) {
	const files = 4096
	for _, latency := range []time.Duration{0, 5 * time.Millisecond} {
		b.Run("RTT="+latency.String(), func(b *testing.B) {
			client, _ := benchClients(b, "remote-local", latency)
			root := b.TempDir()
			source, target := filepath.Join(root, "source"), filepath.Join(root, "target")
			stamp := time.Unix(1700000000, 0)
			for _, dir := range []string{source, target} {
				if err := os.Mkdir(dir, 0700); err != nil {
					b.Fatal(err)
				}
				for i := range files {
					name := filepath.Join(dir, fmt.Sprintf("item-%04d", i))
					data := "same"
					if dir == target && i%256 == 0 {
						data = "different"
					}
					if err := os.WriteFile(name, []byte(data), 0600); err != nil {
						b.Fatal(err)
					}
					if err := os.Chtimes(name, stamp, stamp); err != nil {
						b.Fatal(err)
					}
				}
			}
			opts := SyncOptions{TreeOptions: TreeOptions{Options: Options{Fast: true}}}
			for b.Loop() {
				n := 0
				err := DiffDirectories(context.Background(), client, nil, source, target, opts, func(e PlanEntry) error {
					want := fmt.Sprintf("item-%04d", n*256)
					if e.Action != "modify" || filepath.Base(e.Source) != want || filepath.Base(e.Target) != want {
						return fmt.Errorf("entry %d: %+v, want modify %s", n, e, want)
					}
					n++
					return nil
				})
				if err != nil || n != files/256 {
					b.Fatalf("got %d changes: %v", n, err)
				}
			}
			b.ReportMetric(files, "entries/scan")
		})
	}
}
