package match

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// golden.json.gz holds the answers of the web app's util.js (see testdata/gen.mjs) for real catalogue titles and authors.
type golden struct {
	Recs []struct {
		Title     string   `json:"title"`
		Subtitle  string   `json:"subtitle"`
		SeriesPos *float64 `json:"series_pos"`
		Author    string   `json:"author"`
	} `json:"recs"`
	TitleKey []string   `json:"titleKey"`
	TW       [][]string `json:"tw"`
	IsBundle []bool     `json:"isBundle"`
	IsCombo  []bool     `json:"isCombo"`
	Pairs    [][]any    `json:"pairs"`
	Authors  [][]any    `json:"authors"`
}

func loadGolden(t *testing.T) golden {
	f, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.NewDecoder(z).Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGolden(t *testing.T) {
	g := loadGolden(t)
	bad, split := 0, 0
	fail := func(f string, a ...any) {
		bad++
		if bad <= 40 {
			t.Errorf(f, a...)
		}
	}
	recs := make([]Rec, len(g.Recs))
	for i, r := range g.Recs {
		recs[i] = Rec{r.Title, r.Subtitle, r.SeriesPos}
		if got := TitleKey(r.Title); got != g.TitleKey[i] {
			fail("TitleKey(%q) = %q, want %q", r.Title, got, g.TitleKey[i])
		}
		got := TW(r.Title)
		if len(got) == 0 {
			got = []string{}
		}
		if !reflect.DeepEqual(got, g.TW[i]) {
			fail("TW(%q) = %q, want %q", r.Title, got, g.TW[i])
		}
		if IsBundle(r.Title) != g.IsBundle[i] || IsCombo(r.Title) != g.IsCombo[i] {
			fail("IsBundle/IsCombo(%q) = %v/%v, want %v/%v", r.Title, IsBundle(r.Title), IsCombo(r.Title), g.IsBundle[i], g.IsCombo[i])
		}
	}
	for _, p := range g.Pairs {
		i, j := int(p[0].(float64)), int(p[1].(float64))
		a, b := recs[i], recs[j]
		if got := SameWork(a, b); got != p[2].(bool) {
			// the deliberate differences from util.js (contract section 12): identical titles with real, disjoint subtitles
			// or with different volume / grade numbers in their subtitles are two works, and so are titles with different CJK
			// or bracketed Roman volume markers
			if p[2].(bool) && !got && deliberateSplit(a, b) {
				split++
			} else {
				fail("SameWork(%+v, %+v) = %v", a, b, got)
			}
		}
		if got := SameTitleLoose(a, b); got != p[3].(bool) && !(p[3].(bool) && !got && markersDiffer(a.Title, b.Title)) {
			fail("SameTitleLoose(%q, %q) = %v", a.Title, b.Title, got)
		}
		if got := SameAuthorish(g.Recs[i].Author, g.Recs[j].Author); got != p[4].(bool) && !nicknames(g.Recs[i].Author, g.Recs[j].Author) {
			fail("SameAuthorish(%q, %q) = %v", g.Recs[i].Author, g.Recs[j].Author, got)
		}
		if got := NearTwin(TW(a.Title), TW(b.Title)); got != p[5].(bool) {
			fail("NearTwin(%q, %q) = %v", a.Title, b.Title, got)
		}
	}
	for _, p := range g.Authors {
		a, b := p[0].(string), p[1].(string)
		if got := SameAuthorish(a, b); got != p[2].(bool) && !nicknames(a, b) {
			fail("SameAuthorish(%q, %q) = %v", a, b, got)
		}
	}
	if bad > 0 {
		t.Errorf("%d mismatches against util.js", bad)
	}
	t.Logf("%d records, %d pairs, %d author pairs; %d pairs deliberately split (subtitles, volume markers)", len(g.Recs), len(g.Pairs), len(g.Authors), split)
}

func TestCluster(t *testing.T) {
	// an unnumbered base title cannot glue issues together: every member must match
	items := []Rec{{Title: "Garfield"}, {Title: "Garfield, Volume 1"}, {Title: "Garfield, Volume 2"}, {Title: "Garfield"}}
	got := Cluster(items, func(r Rec) string { return TitleKey(r.Title) }, SameWork)
	if len(got) != 3 || len(got[0]) != 2 {
		t.Fatalf("clusters %v", got)
	}
}

// Identical titles: one work unless both subtitles name something different (and neither is an edition blurb).
func TestDistinctSubtitles(t *testing.T) {
	for _, c := range []struct {
		title, a, b string
		same        bool
	}{
		{"Libby Loves Science", "Mix and Measure", "States of Matter", false},
		{"The Hallowed Isle", "The Book of the Sword", "The Book of the Spear", false}, // "book" is noise: sword / spear
		{"The Rational Bible", "Genesis", "Exodus", false},
		{"Moby Dick", "Or, The Whale", "A Penguin Enriched eBook Classic", true},
		{"Alice's Adventures in Wonderland", "Illustrated by Arthur Rackham", "HTML Edition", true},
		{"Frankenstein", "", "Annotated for Scientists", true},
		{"Walden", "A Library of America Paperback Classic", "150th Anniversary Edition", true},
	} {
		got := SameWork(Rec{Title: c.title, Subtitle: c.a}, Rec{Title: c.title, Subtitle: c.b})
		if got != c.same {
			t.Errorf("%s: %q / %q same=%v, want %v", c.title, c.a, c.b, got, c.same)
		}
	}
}

func markersDiffer(x, y string) bool {
	mx, my := volMarkers(x), volMarkers(y)
	return len(mx) > 0 && len(my) > 0 && !sameSet(mx, my)
}

func deliberateSplit(a, b Rec) bool {
	if markersDiffer(a.Title, b.Title) {
		return true
	}
	if flat(a.Title) != flat(b.Title) {
		return false
	}
	va, vb := subVols(a.Subtitle), subVols(b.Subtitle)
	return distinctSubtitles(a.Subtitle, b.Subtitle) || (len(va) > 0 && len(vb) > 0 && !sameSet(va, vb) && !blurbish(a.Subtitle) && !blurbish(b.Subtitle))
}

func TestVolumeSplits(t *testing.T) {
	r := func(title, sub string) Rec { return Rec{Title: title, Subtitle: sub} }
	for _, c := range []struct {
		a, b Rec
		same bool
	}{
		{r("Math Plus Reading Workbook", "Summer Before Grade 2"), r("Math Plus Reading Workbook", "Summer Before Grade K"), false},
		{r("Math Plus Reading Workbook", "Summer Before Grade 2"), r("Math Plus Reading Workbook", "Summer Before Grade 3"), false},
		{r("Century", "Book 1"), r("Century", "Book 2"), false},
		{r("Phonics", "Pre-K"), r("Phonics", "Kindergarten"), false},
		{r("三体（上）", ""), r("三体（下）", ""), false},
		{r("三体 上", ""), r("三体 中", ""), false},
		{r("Rome (II)", ""), r("Rome (III)", ""), false},
		{r("天下", ""), r("天下", ""), true},                                     // 下 inside a word is not a marker
		{r("Moby Dick", "2nd Edition"), r("Moby Dick", "3rd Edition"), true}, // editions, not volumes
		{r("Dune", ""), r("Dune", "Book 1 of the Dune Chronicles"), true},    // one-sided: same work
		{r("Century", "Book 1"), r("Century", "Book 1"), true},
		{r("The China Study Cookbook", "Revised and Expanded Edition with Over 175 Whole Food Recipes"), r("The China Study Cookbook", "Over 120 Whole Food, Plant-Based Recipes"), true},
	} {
		if got := SameWork(c.a, c.b); got != c.same {
			t.Errorf("SameWork(%q: %q, %q: %q) = %v, want %v", c.a.Title, c.a.Subtitle, c.b.Title, c.b.Subtitle, got, c.same)
		}
	}
	if roman("iv") != 4 || roman("xii") != 12 || roman("iiii") != 0 || roman("civic") != 0 {
		t.Errorf("roman")
	}
}

// nicknames: the pair matches only through the crawler's nickname table (util.js has none)
func nicknames(a, b string) bool {
	pa, pb := nameParts(jsLower(a)), nameParts(jsLower(b))
	if len(pa) < 2 || len(pb) < 2 || pa[0] == pb[0] {
		return false
	}
	return or(nickname[pa[0]], pa[0]) == or(nickname[pb[0]], pb[0])
}

func TestNicknames(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"Frances Burney", "Fanny Burney", true}, {"William Shakespeare", "Bill Shakespeare", true},
		{"Tom Clancy", "Thomas Clancy", true}, {"Margaret Atwood", "Peggy Atwood", true},
		{"Tom Clancy", "Jim Clancy", false}, {"Frances Burney", "Fanny Smith", false}, {"Kate Atkinson", "Catherine Atkinson", true},
	} {
		if got := SameAuthorish(c.a, c.b); got != c.same {
			t.Errorf("SameAuthorish(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}
