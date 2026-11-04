package overdrive

import (
	"encoding/json"
	"net/url"
	"testing"
)

// A real page carries numbers next to facet objects ("appliedCount"); the crawler must ignore them.
func TestPageFacetsMixed(t *testing.T) {
	var p page
	body := `{"items":[],"totalItems":30000,"facets":{"appliedCount":2,"subjects":{"items":[{"id":"26","totalItems":9}]},"languages":{"items":[{"id":"en","totalItems":7}]}}}`
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	if got := p.facet("subjects"); len(got) != 1 || IDString(got[0].ID) != "26" || got[0].TotalItems != 9 {
		t.Fatalf("subjects facet: %+v", got)
	}
	if p.facet("appliedCount") != nil || p.facet("missing") != nil {
		t.Fatal("non-facet keys should read as empty")
	}
}

func TestToRecordKeepsEmptyVersusMissing(t *testing.T) {
	var it Item
	json.Unmarshal([]byte(`{"id":"1","reserveId":"R","title":"T","series":"","formats":[{"id":"ebook-kindle","identifiers":[{"type":"ISBN","value":"9780441013593"}]}]}`), &it)
	r, ok := it.ToRecord()
	if !ok || !r.HasSeries || r.HasPublisher || r.Languages[0] != "en" || len(r.ISBNs) != 1 || r.Formats[0] != "ebook-kindle" {
		t.Fatalf("%+v", r)
	}
}

func TestSplitCostPrefersFewLargeSlices(t *testing.T) {
	// 24k titles: 120 subjects (overlapping) vs 1,500 tiny BISAC codes
	var subjects, bisac []facetValue
	for i := 0; i < 120; i++ {
		subjects = append(subjects, facetValue{TotalItems: 500})
	}
	for i := 0; i < 1500; i++ {
		bisac = append(bisac, facetValue{TotalItems: 35})
	}
	if s, b := splitCost(subjects), splitCost(bisac); s >= b {
		t.Fatalf("subjects %d should be cheaper than BISAC %d", s, b)
	}
	if splitCost([]facetValue{{TotalItems: 30000}}) != 600 {
		t.Fatal("an over-cap slice costs double")
	}
}

func TestEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://thunder.api.overdrive.com/v2/libraries/tacoma/media/availability?titleIds=1,2": "/libraries/*/media/availability",
		"https://thunder.api.overdrive.com/v2/media/bulk?titleIds=1":                            "/media/bulk",
		"https://img1.od-cdn.com/ImageType-400/4951-1/{C8EE0AA0-60B0}IMG400.JPG":                "/ImageType-400/*/*",
		"https://covers.openlibrary.org/b/isbn/9780441013593-L.jpg?default=false":               "/b/isbn/*",
	} {
		u, _ := url.Parse(in)
		if got := Endpoint(u); got != want {
			t.Errorf("Endpoint(%s) = %s, want %s", in, got, want)
		}
	}
}
