package text

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// golden.json.gz was produced by the Python pipeline this package replaces, from real OverDrive data.
func golden(t *testing.T) map[string][]json.RawMessage {
	f, err := os.Open("testdata/golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var g map[string][]json.RawMessage
	if err := json.NewDecoder(z).Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func rows(t *testing.T, g map[string][]json.RawMessage, k string) [][]json.RawMessage {
	out := make([][]json.RawMessage, 0, len(g[k]))
	for _, r := range g[k] {
		var row []json.RawMessage
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

func str(r json.RawMessage) string {
	var s *string
	json.Unmarshal(r, &s)
	if s == nil {
		return ""
	}
	return *s
}

func check(t *testing.T, kind, in, got, want string, fails *int) {
	if got != want {
		*fails++
		if *fails <= 8 {
			t.Errorf("%s(%q) = %q, Python %q", kind, in, got, want)
		}
	}
}

func TestGolden(t *testing.T) {
	g := golden(t)
	fails := 0
	for _, r := range rows(t, g, "title") {
		ti, st := str(r[0]), str(r[1])
		check(t, "NormWorkTitle", ti+" | "+st, NormWorkTitle(ti, st), str(r[2]), &fails)
		check(t, "NormKey", ti, NormKey(ti), str(r[3]), &fails)
		check(t, "SortTitle", ti, SortTitle(ti), str(r[4]), &fails)
		check(t, "Fold", ti, Fold(ti), str(r[5]), &fails)
	}
	for _, r := range rows(t, g, "author") {
		n := str(r[0])
		check(t, "NormAuthor", n, NormAuthor(n), str(r[1]), &fails)
		check(t, "SortAuthor", n, SortAuthor(n), str(r[2]), &fails)
		check(t, "Unescape", n, Unescape(n), str(r[3]), &fails)
	}
	for _, r := range rows(t, g, "isbn") {
		check(t, "ISBN13", str(r[0]), ISBN13(str(r[0])), str(r[1]), &fails)
	}
	for _, r := range rows(t, g, "html") {
		check(t, "CleanHTML", str(r[0]), CleanHTML(str(r[0])), str(r[1]), &fails)
	}
	for _, r := range rows(t, g, "bisac") {
		check(t, "NiceBisac", str(r[0]), NiceBisac(str(r[0])), str(r[1]), &fails)
	}
	for _, r := range rows(t, g, "desc") {
		check(t, "TrimDesc", str(r[0])[:min(40, len(str(r[0])))], TrimDesc(str(r[0])), str(r[1]), &fails)
	}
	for _, r := range rows(t, g, "series") {
		check(t, "SeriesNorm", str(r[0]), SeriesNorm(str(r[0])), str(r[1]), &fails)
	}
	for _, r := range rows(t, g, "toks") {
		var want []string
		json.Unmarshal(r[1], &want)
		set := map[string]bool{}
		for _, w := range Toks(str(r[0])) {
			set[w] = true
		}
		got := make([]string, 0, len(set))
		for w := range set {
			got = append(got, w)
		}
		sort.Strings(got)
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(want)
		check(t, "Toks", str(r[0]), string(gj), string(wj), &fails)
	}
	for _, r := range rows(t, g, "levels") {
		var lv []Level
		json.Unmarshal(r[0], &lv)
		gr, lx, in := ParseLevels(lv)
		got, _ := json.Marshal([]any{gr, lx, in})
		var w []any
		json.Unmarshal(r[1], &w)
		want, _ := json.Marshal(w)
		check(t, "ParseLevels", string(r[0]), string(got), string(want), &fails)
	}
	for _, r := range rows(t, g, "pos") {
		p := ParsePos(str(r[0]), str(r[1]))
		got, _ := json.Marshal(p)
		var w *float64
		json.Unmarshal(r[2], &w)
		want, _ := json.Marshal(w)
		check(t, "ParsePos", str(r[0])+" | "+str(r[1]), string(got), string(want), &fails)
	}
	for _, r := range rows(t, g, "cover") {
		var w []string
		json.Unmarshal(r[1], &w)
		cov, rid, ok := CoverCode(str(r[0]))
		got := []string{}
		if ok {
			got = []string{cov, rid}
		}
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(w)
		check(t, "CoverCode", str(r[0]), string(gj), string(wj), &fails)
	}
	for _, r := range rows(t, g, "deletes") {
		var w []string
		json.Unmarshal(r[1], &w)
		d := Deletes(str(r[0]))
		sort.Strings(d)
		gj, _ := json.Marshal(d)
		wj, _ := json.Marshal(w)
		check(t, "Deletes", str(r[0]), string(gj), string(wj), &fails)
	}
	if fails > 0 {
		t.Fatalf("%d mismatches against the Python pipeline", fails)
	}
}
