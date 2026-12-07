package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func FuzzProgressBarRedraw(f *testing.F) {
	f.Add(uint16(20), uint16(200), uint8(16))
	f.Add(uint16(1), uint16(1000), uint8(64))
	f.Fuzz(func(t *testing.T, first, second uint16, start uint8) {
		checkProgressBarRedraw(t, time.Duration(first)*time.Second, time.Duration(second)*time.Second, int64(start))
	})
}

func checkProgressBarRedraw(t *testing.T, first, second time.Duration, start int64) {
	t.Helper()
	var output bytes.Buffer
	b := &progressBar{w: &output, active: true, width: 24}
	const mib = 1 << 20
	b.start = time.Now().Add(-first - time.Second)
	b.update(start*mib, 256*mib)
	b.start = time.Now().Add(-second - time.Second)
	b.last = time.Time{}
	b.update((start+1)*mib, 256*mib)

	// Model carriage return and erase-to-end-of-line on a single terminal row.
	var row []byte
	cursor := 0
	stream := output.String()
	for i := 0; i < len(stream); {
		switch {
		case stream[i] == '\r':
			cursor = 0
			i++
		case strings.HasPrefix(stream[i:], "\033[K"):
			row = row[:cursor]
			i += len("\033[K")
		default:
			if cursor == len(row) {
				row = append(row, stream[i])
			} else {
				row[cursor] = stream[i]
			}
			cursor++
			i++
		}
	}
	frames := strings.Split(stream, "\r")
	latest := strings.ReplaceAll(frames[len(frames)-1], "\033[K", "")
	if string(row) != latest {
		t.Fatalf("terminal retained stale characters: got %q, want %q", row, latest)
	}
}
