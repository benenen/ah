package transfer

import (
	"path"
	"testing"

	"github.com/pkg/sftp"
)

func FuzzRemoteDirectoryEntryStaysUnderRoot(f *testing.F) {
	for _, name := range []string{"文件", "a b", "", ".", "..", "dir/file", "foo\\bar"} {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		remote := filesystem{client: &sftp.Client{}}
		if validateEntryName(name, remote) != nil {
			return
		}
		const root = "/root"
		joined := remote.below(root, name)
		if path.Dir(joined) != root || path.Base(joined) != name {
			t.Fatalf("accepted %q resolves to %q instead of an immediate child of %q", name, joined, root)
		}
	})
}
