package export

import (
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	shelfcrawler "github.com/fenndev/shelf-crawler"
	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/index"
)

// fixture: a working index with three libraries (a consortium, one of its members, and a plain library) and five books,
// two of which are editions of one work ("Frankenstein" under two author spellings).
func fixture(t *testing.T) (*sql.DB, *archive.Archive, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := index.Open(filepath.Join(dir, "books.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	quiet := log.New(io.Discard, "", 0)
	a, err := archive.Open(filepath.Join(dir, "archive.db"), dir, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO library(id,slug,key,name,site,crawled_at,avail_at) VALUES
		(0,'tacoma','tacoma','Tacoma Public Library','tacoma','2026-11-01T00:00:00Z','2026-11-02T00:00:00Z'),
		(1,'anytime','anytime','Washington Anytime Library','anytime','2026-11-01T00:00:00Z',NULL),
		(2,'anytime-puyallup','anytime-puyallup','Washington Anytime Library','anytime-puyallup','2026-11-01T00:00:00Z',NULL)`)
	exec(`INSERT INTO library_directory(key,name,fulfillment,website_id,consortium,home,norm) VALUES
		('anytime','Washington Anytime Library','nwdlc',290,1,NULL,'washington anytime library'),
		('anytime-puyallup','Washington Anytime Library','nwdlc',290,1,NULL,'washington anytime library'),
		('whatcom','Whatcom County Library System','nwdlc',290,1,NULL,'whatcom county library system'),
		('spl','Seattle Public Library','spl',1,0,NULL,'seattle public library')`)
	a.PutLibraryInfo("anytime", []byte(`{"websiteId":290,"isConsortium":true,"accounts":[-1]}`))
	a.PutLibraryInfo("tacoma", []byte(`{"websiteId":337,"isConsortium":false,"accounts":[-1]}`))
	a.PutBranches("tacoma", []byte(`{"items":[{"branchId":1,"branchName":"Main Library"}]}`)) // buildings, not members
	a.PutLibraryInfo("anytime-puyallup", []byte(`{"websiteId":290,"isConsortium":true,"accounts":[-1,98]}`))
	a.PutRegistry([]byte(`{"libraries":[
		{"name":"Tacoma Public Library","city":"Tacoma","state":"WA","zip":"98402","latitude":47.25,"longitude":-122.44,"type":"public","overdrive_libby":true,"overdrive_key":"tacoma"},
		{"name":"Washington Anytime Library","city":"Bellingham","state":"WA","type":"consortium","overdrive_libby":true,"overdrive_key":"anytime"},
		{"name":"Kelso Public Library (WA)","city":"Kelso","state":"WA","zip":"98626","type":"public","overdrive_libby":true,"overdrive_key":"anytime","overdrive_via_consortium":"Washington Anytime Library","hoopla_library_id":4509},
		{"name":"Bellingham Public Library","city":"Bellingham","state":"WA","type":"public","overdrive_libby":true,"overdrive_key":"anytime","overdrive_via_consortium":"Washington Anytime Library"},
		{"name":"Hoopla Only Library","state":"WA","type":"public","overdrive_libby":false,"overdrive_key":"","hoopla":true}]}`))
	a.PutBranches("anytime", []byte(`{"items":[{"branchId":43377,"branchName":"Bellingham Public Library","branchUrl":"https://www.bellinghampubliclibrary.org"}]}`))
	books := []struct {
		id                 int
		title, author, rid string
		pop                int
	}{
		{10, "Frankenstein", "Mary Shelley", "r-frank-1", 500},
		{11, "Frankenstein", "Mary W. Shelley", "r-frank-2", 300},
		{12, "Dracula", "Bram Stoker", "r-drac", 400},
		{13, "Carmilla", "J. Sheridan Le Fanu", "r-carm", 100},
		{14, "The Vampyre", "John Polidori", "r-vamp", 50},
	}
	for _, b := range books {
		exec(`INSERT INTO book(id,title,author,lang,pop,n_libs,st,sa) VALUES(?,?,?,'en',?,1,?,?)`, b.id, b.title, b.author, b.pop, b.title, b.author)
		exec(`INSERT INTO edition(rid,book_id,tid) VALUES(?,?,?)`, b.rid, b.id, "t"+b.rid)
	}
	avail := func(book, lib int, rid string, avail int) {
		exec(`INSERT INTO avail(book_id,lib_id,rid,tid,fmts,atype,owned,avail,holds) VALUES(?,?,?,?,1,0,2,?,0)`, book, lib, rid, "t"+rid, avail)
	}
	avail(10, 0, "r-frank-1", 0)
	avail(11, 0, "r-frank-2", 1) // the borrowable edition at Tacoma
	avail(12, 1, "r-drac", 0)    // consortium
	avail(12, 2, "r-drac", 0)    // the member sees the shared copy too: dropped
	avail(13, 2, "r-carm", 1)    // the member's own Advantage title: kept
	avail(14, 0, "r-vamp", 0)
	return db, a, filepath.Join(dir, "index", "books.db")
}

func build(t *testing.T, db *sql.DB, a *archive.Archive, out string) *sql.DB {
	t.Helper()
	if _, err := Build(Options{Src: db, Archive: a, Out: out, States: map[string]string{"tacoma": "WA"}, Generator: "test",
		Log: log.New(io.Discard, "", 0)}); err != nil {
		t.Fatal(err)
	}
	v2, err := sql.Open("sqlite", "file:"+out+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v2.Close() })
	return v2
}

func one[T any](t *testing.T, db *sql.DB, q string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

func TestBuild(t *testing.T) {
	db, a, out := fixture(t)
	v2 := build(t, db, a, out)

	if fi, err := os.Lstat(out); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink", out)
	}
	if v := one[string](t, v2, "SELECT v FROM meta WHERE k='schema_version'"); v != shelfcrawler.SchemaVersion {
		t.Fatalf("schema_version %q", v)
	}
	if v := one[int](t, v2, "PRAGMA user_version"); v != 2 {
		t.Fatalf("user_version %d", v)
	}
	// ids: v1 ids are kept; the two Frankenstein editions are one work under the lower id, 11 redirects to it
	if n := one[int](t, v2, "SELECT count(*) FROM work"); n != 4 {
		t.Fatalf("%d works, want 4", n)
	}
	if n := one[int](t, v2, "SELECT n_editions FROM work WHERE id=10"); n != 2 {
		t.Fatalf("Frankenstein has %d editions", n)
	}
	if to := one[int](t, v2, "SELECT work_id FROM work_alias WHERE old_id=11"); to != 10 {
		t.Fatalf("11 -> %d", to)
	}
	// holding at Tacoma describes the borrowable edition and counts both
	if rid := one[string](t, v2, "SELECT e.rid FROM holding h JOIN edition e ON e.id=h.edition_id JOIN library l ON l.id=h.lib_id WHERE h.work_id=10 AND l.slug='tacoma'"); rid != "r-frank-2" {
		t.Fatalf("best edition %s", rid)
	}
	if n := one[int](t, v2, "SELECT editions FROM holding h JOIN library l ON l.id=h.lib_id WHERE h.work_id=10 AND l.slug='tacoma'"); n != 2 {
		t.Fatalf("editions %d", n)
	}
	// consortium: anytime is the parent of anytime-puyallup and of the directory-only whatcom; spl stands alone
	if k := one[string](t, v2, "SELECT kind FROM library WHERE slug='anytime'"); k != "consortium" {
		t.Fatalf("anytime kind %s", k)
	}
	for _, m := range []string{"anytime-puyallup"} {
		if p := one[string](t, v2, "SELECT p.slug FROM library l JOIN library p ON p.id=l.parent_id WHERE l.slug=?", m); p != "anytime" {
			t.Fatalf("%s parent %s", m, p)
		}
	}
	// with a registry the list is the US registry: spl (directory only, not in it) and Hoopla-only libraries are left out
	if n := one[int](t, v2, "SELECT count(*) FROM library WHERE slug='spl' OR name='Hoopla Only Library'"); n != 0 {
		t.Fatal("libraries outside the registry should be left out")
	}
	if c := one[string](t, v2, "SELECT city||' '||zip||' '||lat FROM library WHERE slug='tacoma'"); c != "Tacoma 98402 47.25" {
		t.Fatalf("tacoma location %q", c)
	}
	// a registry member matching a branch row enriches it; one without a branch row gets its own row under the consortium
	if c := one[string](t, v2, "SELECT city FROM library WHERE slug='anytime-bellingham-public-library'"); c != "Bellingham" {
		t.Fatalf("branch not enriched: %q", c)
	}
	if p := one[string](t, v2, "SELECT p.slug||' '||l.key FROM library l JOIN library p ON p.id=l.parent_id WHERE l.name='Kelso Public Library'"); p != "anytime anytime#h4509" {
		t.Fatalf("registry member %q", p)
	}
	// the member keeps only its Advantage title
	if n := one[int](t, v2, "SELECT count(*) FROM holding h JOIN library l ON l.id=h.lib_id WHERE l.slug='anytime-puyallup'"); n != 1 {
		t.Fatalf("member holdings %d, want 1 (Carmilla)", n)
	}
	// the contract's "collections I can borrow from" query: Kelso (not crawled) inherits the consortium's Dracula
	var got int
	if err := v2.QueryRow(`WITH RECURSIVE mine(id) AS (SELECT id FROM library WHERE slug IN (SELECT value FROM json_each(?))
		UNION SELECT l.parent_id FROM library l JOIN mine ON l.id=mine.id WHERE l.parent_id IS NOT NULL)
		SELECT count(*) FROM holding WHERE lib_id IN (SELECT id FROM mine)`, `["anytime-kelso-public-library"]`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("kelso borrowable holdings %d (%v)", got, err)
	}
	// a member known only from the consortium's branch list: a row under the consortium, borrowing its collection
	if p := one[string](t, v2, "SELECT p.slug FROM library l JOIN library p ON p.id=l.parent_id WHERE l.slug='anytime-bellingham-public-library'"); p != "anytime" {
		t.Fatalf("branch parent %s", p)
	}
	if k := one[string](t, v2, "SELECT key FROM library WHERE slug='anytime-bellingham-public-library'"); k != "anytime#43377" {
		t.Fatalf("branch key %s", k)
	}
	if n := one[int](t, v2, "SELECT count(*) FROM library WHERE key LIKE 'tacoma#%'"); n != 0 {
		t.Fatal("an ordinary library's branches must not become member libraries")
	}
	if k := one[string](t, v2, "SELECT kind FROM library WHERE slug='tacoma'"); k == "consortium" {
		t.Fatal("tacoma is not a consortium")
	}
	if s := one[string](t, v2, "SELECT state FROM library WHERE slug='tacoma'"); s != "WA" {
		t.Fatalf("state %s", s)
	}
	if n := one[int](t, v2, "SELECT count(*) FROM fts_book WHERE fts_book MATCH 'shelley'"); n != 1 {
		t.Fatalf("fts: %d", n)
	}

	// a second build from a working index rebuilt with different v1 ids keeps every public id
	db.Exec("UPDATE avail SET book_id = book_id + 100")
	db.Exec("UPDATE edition SET book_id = book_id + 100")
	db.Exec("UPDATE book SET id = id + 100")
	v2b := build(t, db, a, out)
	for _, q := range []string{"SELECT group_concat(id) FROM (SELECT id FROM work ORDER BY id)", "SELECT group_concat(old_id||'>'||work_id) FROM work_alias"} {
		if x, y := one[string](t, v2, q), one[string](t, v2b, q); x != y {
			t.Fatalf("ids changed across rebuilds: %s vs %s", x, y)
		}
	}
}

// A day with only availability changes refreshes the published index in place; a merge makes the next publish a full build.
func TestUpdateAvailabilityInPlace(t *testing.T) {
	db, a, out := fixture(t)
	if _, err := db.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('merged_at','m1')"); err != nil {
		t.Fatal(err)
	}
	v2 := build(t, db, a, out)
	if NeedsBuild(db, out) {
		t.Fatal("nothing changed: no full build needed")
	}
	before := one[string](t, v2, "SELECT v FROM meta WHERE k='version'")
	db.Exec("UPDATE avail SET avail=0, owned=5, holds=9 WHERE rid='r-vamp'")
	n, err := UpdateAvailability(db, out)
	if err != nil || n == 0 {
		t.Fatalf("updated %d (%v)", n, err)
	}
	if h := one[int](t, v2, "SELECT holds FROM holding h JOIN edition e ON e.id=h.edition_id WHERE e.rid='r-vamp'"); h != 9 {
		t.Fatalf("holds %d, want 9", h)
	}
	if after := one[string](t, v2, "SELECT v FROM meta WHERE k='version'"); after == before {
		t.Fatal("meta.version must change so readers drop their caches")
	}
	db.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('merged_at','m2')")
	if !NeedsBuild(db, out) {
		t.Fatal("a merge since the build needs a full build")
	}
}

// The holding row describes the most borrowable edition: always available, then most copies free, then most owned.
func TestHoldingScoreOrder(t *testing.T) {
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	always := availRow{always: 1, owned: n(1), avail: n(0)}
	free3 := availRow{owned: n(3), avail: n(3)}
	free1 := availRow{owned: n(40), avail: n(1)}
	owned9 := availRow{owned: n(9), avail: n(0)}
	owned2 := availRow{owned: n(2), avail: n(0)}
	order := []availRow{always, free3, free1, owned9, owned2}
	for i := 1; i < len(order); i++ {
		if holdingScore(order[i-1]) <= holdingScore(order[i]) {
			t.Fatalf("rank %d should beat rank %d", i-1, i)
		}
	}
}

// In-place updates refuse a published index of another schema major; the next publish is then a full build.
func TestInPlaceRefusesOtherMajor(t *testing.T) {
	db, a, out := fixture(t)
	db.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('merged_at','m1')")
	v2 := build(t, db, a, out)
	target, _ := filepath.EvalSymlinks(out)
	w, err := sql.Open("sqlite", "file:"+target)
	if err != nil {
		t.Fatal(err)
	}
	w.Exec("UPDATE meta SET v='3.0' WHERE k='schema_version'")
	w.Close()
	if _, err := UpdateAvailability(db, out); err == nil {
		t.Fatal("an index of another major must not be updated in place")
	}
	if !NeedsBuild(db, out) {
		t.Fatal("another major needs a full build")
	}
	_ = v2
}

// Ratings come from the archived Open Library answers: per work, the answer with the most ratings among its ISBNs.
func TestRatingsFromOpenLibrary(t *testing.T) {
	db, a, out := fixture(t)
	db.Exec("INSERT INTO isbn(isbn, book_id) VALUES('9780000000010', 10), ('9780000000011', 11)") // two Frankenstein editions
	a.PutOL(map[string]json.RawMessage{
		"9780000000010": json.RawMessage(`{"key":"/works/OL1W","ratings_average":3.987,"ratings_count":12,"want_to_read_count":40}`),
		"9780000000011": json.RawMessage(`{"key":"/works/OL2W","ratings_average":4.5,"ratings_count":2}`),
	}, []string{"9780000000010", "9780000000011"})
	v2 := build(t, db, a, out)
	var key string
	var avg float64
	var n, want int
	if err := v2.QueryRow("SELECT ol_key, rating, rating_n, want_to_read FROM work WHERE id=10").Scan(&key, &avg, &n, &want); err != nil {
		t.Fatal(err)
	}
	if key != "/works/OL1W" || avg != 3.99 || n != 12 || want != 40 {
		t.Fatalf("got %s %.2f %d %d", key, avg, n, want)
	}
	if one[int](t, v2, "SELECT count(*) FROM work WHERE id=12 AND rating IS NULL AND ol_key IS NULL") != 1 {
		t.Fatal("a work Open Library knows nothing about keeps NULL ratings")
	}
}

func TestBuildCoverPresence(t *testing.T) {
	db, a, out := fixture(t)
	dir := t.TempDir()
	for _, name := range []string{"10-s.jpg", "10.none", "12.none", "13.none"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stale := time.Now().Add(-15 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "13.none"), stale, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(Options{Src: db, Archive: a, Out: out, CoverDir: dir, Log: log.New(io.Discard, "", 0)}); err != nil {
		t.Fatal(err)
	}
	v2, err := sql.Open("sqlite", "file:"+out+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer v2.Close()
	for id, want := range map[int]sql.NullInt64{10: {Int64: 1, Valid: true}, 12: {Int64: 0, Valid: true}, 13: {}, 14: {}} {
		got := one[sql.NullInt64](t, v2, "SELECT has_cover FROM work WHERE id=?", id)
		if got != want {
			t.Errorf("work %d has_cover=%v, want %v", id, got, want)
		}
	}
}

func TestLibrarySlugsAreStable(t *testing.T) {
	db, a, out := fixture(t)
	v2 := build(t, db, a, out)
	if s := one[string](t, v2, "SELECT slug FROM library WHERE key='anytime#43377'"); s != "anytime-bellingham-public-library" {
		t.Fatalf("first slug %q", s)
	}
	v2.Close()
	// the member is renamed, and another member now has its old name: the renamed one keeps its slug, the newcomer gets another
	a.PutBranches("anytime", []byte(`{"items":[{"branchId":43377,"branchName":"Bellingham Public Library (Main)"},
		{"branchId":50000,"branchName":"Bellingham Public Library"}]}`))
	out2 := filepath.Join(filepath.Dir(out), "books2.db")
	v2 = build(t, db, a, out2)
	if s := one[string](t, v2, "SELECT slug FROM library WHERE key='anytime#43377'"); s != "anytime-bellingham-public-library" {
		t.Errorf("renamed member's slug moved to %q", s)
	}
	if s := one[string](t, v2, "SELECT slug FROM library WHERE key='anytime#50000'"); s == "anytime-bellingham-public-library" {
		t.Errorf("a recorded slug was given to another library")
	}
	// registry-only members are filed by consortium and name (their key carries the registry row number)
	if k := slugKey(&lib{key: "anytime#r12", norm: "ferndale public library"}); k != "anytime#name:ferndale public library" {
		t.Errorf("slugKey %q", k)
	}
	if k := slugKey(&lib{key: "anytime#h4509", norm: "kelso"}); k != "anytime#h4509" {
		t.Errorf("slugKey %q", k)
	}
}

func TestApplyLive(t *testing.T) {
	db, a, out := fixture(t)
	v2 := build(t, db, a, out)
	three, zero := 3, 0
	n, err := ApplyLive(db, out, []Live{
		{Lib: "tacoma", Rid: "r-frank-1", At: "2026-11-05T01:00:00Z", Owned: &three, Avail: &three, Holds: &zero},
		{Lib: "nowhere", Rid: "r-frank-1", At: "2026-11-05T01:00:00Z", Avail: &three}, // unknown library: skipped
	})
	if err != nil || n != 1 {
		t.Fatalf("ApplyLive = %d, %v; want 1 holding", n, err)
	}
	// the working index has the answer
	if got := one[int](t, db, "SELECT avail FROM avail WHERE rid='r-frank-1' AND lib_id=0"); got != 3 {
		t.Errorf("working index avail = %d, want 3", got)
	}
	// the published holding now shows the edition with copies free, with the live time
	var rid, at string
	var avail int
	if err := v2.QueryRow(`SELECT e.rid, h.avail, h.avail_at FROM holding h JOIN edition e ON e.id=h.edition_id JOIN library l ON l.id=h.lib_id
		WHERE h.work_id=10 AND l.slug='tacoma'`).Scan(&rid, &avail, &at); err != nil {
		t.Fatal(err)
	}
	if rid != "r-frank-1" || avail != 3 || at != "2026-11-05T01:00:00Z" {
		t.Errorf("holding = %s, %d, %s; want r-frank-1, 3, the live time", rid, avail, at)
	}
	if n, _ := ApplyLive(db, out, nil); n != 0 {
		t.Errorf("empty batch updated %d", n)
	}
}

func TestSimilarReuse(t *testing.T) {
	db, a, out := fixture(t)
	opts := Options{Src: db, Archive: a, Out: out, States: map[string]string{"tacoma": "WA"}, Generator: "test", Log: log.New(io.Discard, "", 0)}
	first, err := Build(opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.SimilarKept != 0 {
		t.Fatalf("first build kept %d lists", first.SimilarKept)
	}
	rowsOf := func(file string) string {
		d, err := sql.Open("sqlite", "file:"+file+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		var s string
		d.QueryRow("SELECT group_concat(work_id||':'||rank||':'||neighbour_id||':'||coalesce(why,''), ' ') FROM (SELECT * FROM similar ORDER BY work_id, rank)").Scan(&s)
		return s
	}
	want := rowsOf(first.File)

	// nothing changed: every list is kept, row for row
	second, err := Build(opts)
	if err != nil {
		t.Fatal(err)
	}
	if second.SimilarKept != second.Works {
		t.Errorf("second build kept %d of %d lists", second.SimilarKept, second.Works)
	}
	if got := rowsOf(second.File); got != want {
		t.Errorf("kept lists differ:\n got %s\nwant %s", got, want)
	}

	// one book's subjects change: its work is recomputed, the others kept
	if _, err := db.Exec("INSERT INTO subject(id, name) VALUES(900, 'Vampires'); INSERT INTO book_subject(book_id, subject_id) VALUES(12, 900)"); err != nil {
		t.Fatal(err)
	}
	third, err := Build(opts)
	if err != nil {
		t.Fatal(err)
	}
	if third.SimilarKept != third.Works-1 {
		t.Errorf("after one change kept %d of %d lists, want all but one", third.SimilarKept, third.Works)
	}

	// a full recompute is forced by SimilarFullDays < 0
	opts.SimilarFullDays = -1
	fourth, err := Build(opts)
	if err != nil {
		t.Fatal(err)
	}
	if fourth.SimilarKept != 0 {
		t.Errorf("forced full recompute kept %d lists", fourth.SimilarKept)
	}
}
