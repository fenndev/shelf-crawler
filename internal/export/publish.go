package export

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Grace is how long an older generation stays on disk after a newer one is published, so readers can finish with it.
var Grace = time.Hour

// publish points the symlink `out` at `file` atomically (a temporary symlink renamed over it), then removes generations older
// than Grace that are no longer current. SQLite resolves the symlink, so each generation keeps its own -wal and -shm files.
func publish(out, file string) error {
	tmp := out + ".tmp-link"
	os.Remove(tmp)
	if err := os.Symlink(filepath.Base(file), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		os.Remove(tmp)
		return err
	}
	dir := filepath.Dir(out)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "books-") || !strings.HasSuffix(name, ".db") || name == filepath.Base(file) {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < Grace {
			continue
		}
		p := filepath.Join(dir, name)
		for _, x := range []string{"", "-wal", "-shm"} {
			os.Remove(p + x)
		}
	}
	return nil
}
