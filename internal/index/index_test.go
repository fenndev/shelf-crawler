package index

import (
	"fmt"
	"path/filepath"
	"testing"
)

// The working index used to give each library a bit of a 52-bit mask; it now takes any number.
func TestNoLibraryLimit(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "books.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seen := map[int]bool{}
	for i := 0; i < 60; i++ {
		id, err := EnsureLibrary(db, fmt.Sprintf("lib-%d", i), fmt.Sprintf("key%d", i), "Library", "", "", false)
		if err != nil {
			t.Fatalf("library %d: %v", i, err)
		}
		if seen[id] {
			t.Fatalf("id %d reused", id)
		}
		seen[id] = true
	}
	if id, _ := EnsureLibrary(db, "lib-7", "key7", "Library", "", "", false); id != 7 {
		t.Fatalf("an existing slug should keep its id, got %d", id)
	}
}
