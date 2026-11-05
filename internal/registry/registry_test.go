package registry

import (
	"compress/gzip"
	"io"
	"os"
	"testing"
)

func TestTestSitesDropped(t *testing.T) {
	f, err := os.Open("../../registry/us-ebook-libraries.json.gz")
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(z)
	all, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range all {
		names[e.Name] = true
		if e.Key == "qa" {
			t.Errorf("QA Integration Site kept")
		}
	}
	for _, gone := range []string{"OverDrive Corporate Demo", "Christian Library Demo", "OCLC TESTING ACCOUNT", "Vega Testing Library"} {
		if names[gone] {
			t.Errorf("%s kept", gone)
		}
	}
	for _, kept := range []string{"National Foreign Affairs Training Center (NFATC)", "Global Medical & Technical Training Institute", "Tacoma Public Library"} {
		if !names[kept] {
			t.Errorf("%s dropped", kept)
		}
	}
	if len(all) != 4697-9 {
		t.Errorf("%d entries, want %d (4697 minus 9 test sites)", len(all), 4697-9)
	}
}
