package diagnostics

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateRotation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	original := Log.Writer()
	t.Cleanup(func() { Log.SetOutput(original) })
	if err := UseDirectory(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "host.log")
	for _, marker := range []byte{'a', 'b'} {
		if _, err := Log.Writer().Write(bytes.Repeat([]byte{marker}, 1<<20)); err != nil {
			t.Fatal(err)
		}
	}
	Log.Print("relay connected")
	for _, name := range []string{path, path + ".1"} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
			t.Fatal("diagnostics must remain private and bounded")
		}
	}
	current, err := os.ReadFile(path)
	if err != nil || !bytes.HasSuffix(current, []byte("relay connected\n")) {
		t.Fatal("latest diagnostic lost")
	}
	previous, err := os.ReadFile(path + ".1")
	if err != nil || !bytes.Equal(previous, bytes.Repeat([]byte{'b'}, 1<<20)) {
		t.Fatal("wrong diagnostic window retained")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatal("unexpected extra diagnostics")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := UseDirectory(dir); err == nil {
		t.Fatal("accepted publicly readable diagnostics")
	}
}
