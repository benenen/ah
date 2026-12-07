package sshclient

import (
	"fmt"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// Without IUTF8 the remote tty erases one byte at a time, which breaks backspace
// on multi-byte input, so the local value has to reach the server.
func TestTerminalModesForwardUTF8AndRemappedErase(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skip("pty unavailable:", err)
	}
	defer ptmx.Close()
	defer tty.Close()
	fd := int(tty.Fd())
	state, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []uint32{0, 1} {
		for _, erase := range []uint8{0x08, 0x15, 0x1f, 0x7f} {
			state.Iflag = state.Iflag&^unix.IUTF8 | enabled*unix.IUTF8
			state.Cc[unix.VERASE] = erase
			if err := unix.IoctlSetTermios(fd, unix.TCSETS, state); err != nil {
				t.Fatal(err)
			}
			modes := terminalModes(fd)
			if modes[ssh.IUTF8] != enabled || modes[ssh.VERASE] != uint32(erase) {
				t.Fatalf("got IUTF8=%d VERASE=%d, want %d/%d", modes[ssh.IUTF8], modes[ssh.VERASE], enabled, erase)
			}
		}
	}
}

// setTermiosSpeed requests a baud rate on an open pty. Linux keeps speed_t
// encodings in the CBAUD bits rather than real rates.
func setTermiosSpeed(fd int, state *unix.Termios, baud uint32) error {
	flag, ok := linuxBaudFlags[baud]
	if !ok {
		return fmt.Errorf("unsupported test baud rate %d", baud)
	}
	state.Cflag = state.Cflag&^unix.CBAUD | flag
	return unix.IoctlSetTermios(fd, unix.TCSETS, state)
}

var linuxBaudFlags = map[uint32]uint32{9600: unix.B9600, 38400: unix.B38400, 115200: unix.B115200}

// Mocking the termios flags keeps this off the kernel: setting an unlisted speed
// on a real pty is not portable, but the fallback still has to be covered.
func TestTermiosSpeedsTranslateEncodingAndFallBack(t *testing.T) {
	const unknownEncoding = 0x1004 // B460800, absent from termiosBauds
	for _, tc := range []struct {
		name        string
		cflag, want uint32
	}{
		{"known", unix.B115200, 115200},
		{"unlisted", unknownEncoding, defaultTermiosSpeed},
		{"unset", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ispeed, ospeed := termiosSpeeds(&unix.Termios{Cflag: tc.cflag})
			if ispeed != tc.want || ospeed != tc.want {
				t.Fatalf("speeds %d/%d, want %d", ispeed, ospeed, tc.want)
			}
		})
	}
}
