// Package archive is the permanent local store of everything fetched from OverDrive and Open Library (data/archive.db).
//
// books.db is an index rebuilt from this file with no network (`shelf-crawler rebuild`); the archive is only ever added to, and
// nothing in it is requested again: a title OverDrive answered "not found" for, or an ISBN Open Library had nothing for, is
// remembered as such. The file format is the one the original Python pipeline wrote, so existing archives keep working.
//
//	title      raw /v2/media/bulk item per title id, zlib JSON (found=0: OverDrive has no such title)
//	slim       trimmed records imported from the old enrich.jsonl
//	series_of  title id -> OverDrive series (id, name, reading order)
//	bisac      BISAC code -> label counts
//	library    every library ever added
//	listing    raw catalogue item per (library, reserve id): first / last seen, `gone` once a complete crawl no longer finds it
//	crawl      one row per crawl (full | added | availability) with counts and requests
//	avail_last latest copies / holds / wait per (library, title); avail_hist gets a row whenever they change
//	ol         Open Library search doc per ISBN (body NULL: nothing found)
package archive

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fenndev/shelf-crawler/internal/overdrive"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS collection_size(key TEXT NOT NULL, at TEXT NOT NULL, ebooks INTEGER, PRIMARY KEY(key, at)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS title(tid TEXT PRIMARY KEY, fetched TEXT NOT NULL, found INTEGER NOT NULL, body BLOB) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS slim(tid TEXT PRIMARY KEY, body BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS series_of(tid TEXT PRIMARY KEY, sid TEXT, name TEXT, ord TEXT) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS bisac(code TEXT NOT NULL, name TEXT NOT NULL, n INTEGER DEFAULT 0, PRIMARY KEY(code, name)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS library(key TEXT PRIMARY KEY, name TEXT, home TEXT, consortium INTEGER, added TEXT) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS listing(lib TEXT NOT NULL, rid TEXT NOT NULL, tid TEXT, first_seen TEXT NOT NULL, last_seen TEXT NOT NULL,
  gone TEXT, body BLOB NOT NULL, PRIMARY KEY(lib, rid)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS crawl(id INTEGER PRIMARY KEY, lib TEXT NOT NULL, kind TEXT NOT NULL, started TEXT, finished TEXT,
  seen INTEGER, total INTEGER, requests INTEGER, ok INTEGER);
CREATE TABLE IF NOT EXISTS avail_last(lib TEXT NOT NULL, tid TEXT NOT NULL, at TEXT, owned INTEGER, avail INTEGER, holds INTEGER,
  wait INTEGER, always INTEGER, PRIMARY KEY(lib, tid)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS avail_hist(lib TEXT NOT NULL, tid TEXT NOT NULL, at TEXT NOT NULL, owned INTEGER, avail INTEGER,
  holds INTEGER, wait INTEGER, always INTEGER);
CREATE INDEX IF NOT EXISTS avail_hist_t ON avail_hist(lib, tid, at);
CREATE TABLE IF NOT EXISTS ol(isbn TEXT PRIMARY KEY, fetched TEXT NOT NULL, body BLOB) WITHOUT ROWID;
-- added for index v2 (existing tables above are unchanged):
-- raw /libraries/<key> record, fetched once per library (its accounts and websiteId say which consortium a library belongs to)
CREATE TABLE IF NOT EXISTS library_info(key TEXT PRIMARY KEY, fetched TEXT NOT NULL, body BLOB) WITHOUT ROWID;
-- public work ids (docs/contract.md section 4): the edition each id was created for (never changes) ...
CREATE TABLE IF NOT EXISTS work_anchor(id INTEGER PRIMARY KEY, rid TEXT NOT NULL, created TEXT NOT NULL);
-- ... and the id each edition belonged to at the last build
CREATE TABLE IF NOT EXISTS work_rid(rid TEXT PRIMARY KEY, id INTEGER NOT NULL) WITHOUT ROWID;
-- a consortium's member libraries (/libraries/<key>/branches: names and websites, no keys of their own), latest answer
CREATE TABLE IF NOT EXISTS library_branches(key TEXT PRIMARY KEY, fetched TEXT NOT NULL, body BLOB) WITHOUT ROWID;
-- every upstream request, counted per hour, host, endpoint and status (the budget and politeness are auditable)
CREATE TABLE IF NOT EXISTS request_log(day TEXT NOT NULL, hour INTEGER NOT NULL, host TEXT NOT NULL, endpoint TEXT NOT NULL,
  status INTEGER NOT NULL, n INTEGER NOT NULL, bytes INTEGER NOT NULL, ms INTEGER NOT NULL,
  PRIMARY KEY(day, hour, host, endpoint, status)) WITHOUT ROWID;
-- pages of crawls in progress, so an interrupted crawl resumes without asking again (cleared when the crawl completes)
CREATE TABLE IF NOT EXISTS page_cache(scope TEXT NOT NULL, url TEXT NOT NULL, fetched TEXT NOT NULL, body BLOB NOT NULL,
  PRIMARY KEY(scope, url)) WITHOUT ROWID;
-- the national library registry (a JSON list with locations and types, imported by shelf-crawler registry FILE)
CREATE TABLE IF NOT EXISTS registry(name TEXT PRIMARY KEY, imported TEXT NOT NULL, body BLOB NOT NULL) WITHOUT ROWID;
-- consortium member checks: a member's ebook count against its consortium's (more = it has Advantage titles of its own)
CREATE TABLE IF NOT EXISTS member_check(key TEXT NOT NULL, parent TEXT NOT NULL, at TEXT NOT NULL, ebooks INTEGER,
  parent_ebooks INTEGER, PRIMARY KEY(key, at)) WITHOUT ROWID;
-- the public slug each library was first given (visitors' saved choices name libraries by slug, so a slug never moves to
-- another library and a library keeps its slug through renames and list changes)
-- the inputs each work's similar list was computed from (a hash), so a build can reuse unchanged lists (export.similar)
CREATE TABLE IF NOT EXISTS similar_sig(id INTEGER PRIMARY KEY, sig INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS library_slug(key TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, assigned TEXT NOT NULL) WITHOUT ROWID;
`

// Now is the archive's timestamp format.
func Now() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// Pack / Unpack: zlib-compressed JSON, the on-disk format of every body column.
func Pack(b []byte) []byte {
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, 6)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

func Unpack(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	out, _ := io.ReadAll(r)
	return out
}

func packJSON(v any) []byte { b, _ := json.Marshal(v); return Pack(b) }

type Archive struct {
	DB  *sql.DB
	Log *log.Logger
}

// Open opens (or creates) the archive; on first use it imports dataDir/enrich/enrich.jsonl if present.
func Open(path, dataDir string, logger *log.Logger) (*Archive, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(120000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	a := &Archive{DB: db, Log: logger}
	return a, a.importEnrich(filepath.Join(dataDir, "enrich", "enrich.jsonl"))
}

func (a *Archive) Close() error { return a.DB.Close() }

// tx runs fn in one transaction.
func (a *Archive) tx(fn func(*sql.Tx) error) error {
	t, err := a.DB.Begin()
	if err != nil {
		return err
	}
	if err := fn(t); err != nil {
		t.Rollback()
		return err
	}
	return t.Commit()
}

// ------------------------------------------------------------------ titles (OverDrive /media/bulk)

// KnownTitles: every title id answered before (found or not).
func (a *Archive) KnownTitles() (map[string]bool, error) {
	return a.set("SELECT tid FROM title UNION SELECT tid FROM slim")
}

// FoundTitles: title ids with metadata (raw or imported).
func (a *Archive) FoundTitles() (map[string]bool, error) {
	return a.set("SELECT tid FROM title WHERE found=1 UNION SELECT tid FROM slim")
}

// RawTitleIDs: title ids with a raw response (found or not).
func (a *Archive) RawTitleIDs() (map[string]bool, error) { return a.set("SELECT tid FROM title") }

func (a *Archive) set(q string, args ...any) (map[string]bool, error) {
	rows, err := a.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		out[s] = true
	}
	return out, rows.Err()
}

func (a *Archive) HasTitle(tid string) bool {
	var x int
	return a.DB.QueryRow("SELECT 1 FROM title WHERE tid=? UNION ALL SELECT 1 FROM slim WHERE tid=? LIMIT 1", tid, tid).Scan(&x) == nil
}

// RawTitle returns the raw bulk item, nil when not archived or not found.
func (a *Archive) RawTitle(tid string) json.RawMessage {
	var b []byte
	if a.DB.QueryRow("SELECT body FROM title WHERE tid=? AND found=1", tid).Scan(&b) != nil {
		return nil
	}
	return Unpack(b)
}

// SlimTitle is the trimmed record: from the raw response when archived, else from the imported enrich.jsonl.
func (a *Archive) SlimTitle(tid string) (overdrive.Meta, bool) {
	if raw := a.RawTitle(tid); raw != nil {
		return overdrive.Slim(raw)
	}
	var b []byte
	if a.DB.QueryRow("SELECT body FROM slim WHERE tid=?", tid).Scan(&b) != nil {
		return overdrive.Meta{}, false
	}
	var m overdrive.Meta
	return m, json.Unmarshal(Unpack(b), &m) == nil
}

// PutTitles stores raw bulk items; ids in asked that came back missing are stored as not found.
func (a *Archive) PutTitles(items []json.RawMessage, asked []string) error {
	t := Now()
	got := map[string]bool{}
	return a.tx(func(tx *sql.Tx) error {
		for _, raw := range items {
			var head struct {
				ID json.RawMessage `json:"id"`
			}
			if json.Unmarshal(raw, &head) != nil {
				continue
			}
			tid := overdrive.IDString(head.ID)
			if tid == "" {
				continue
			}
			got[tid] = true
			if _, err := tx.Exec("INSERT OR REPLACE INTO title VALUES(?,?,1,?)", tid, t, Pack(raw)); err != nil {
				return err
			}
			if ss := overdrive.SeriesOf(raw); ss != nil {
				if _, err := tx.Exec("INSERT OR REPLACE INTO series_of VALUES(?,?,?,?)", tid, anyStr(ss[0]), ss[1], ss[2]); err != nil {
					return err
				}
			}
			for _, b := range overdrive.RawBisac(raw) {
				if _, err := tx.Exec("INSERT INTO bisac(code, name, n) VALUES(?,?,1) ON CONFLICT(code, name) DO UPDATE SET n = n + 1", b[0], b[1]); err != nil {
					return err
				}
			}
		}
		for _, tid := range asked {
			if !got[tid] {
				if _, err := tx.Exec("INSERT OR REPLACE INTO title VALUES(?,?,0,NULL)", tid, t); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// anyStr renders a JSON scalar (series ids come as numbers or strings) the way Python's str() did; nil stays nil.
func anyStr(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	default:
		return fmt.Sprint(x)
	}
}

// SeriesMap: title id -> [series id, name, reading order].
func (a *Archive) SeriesMap() (map[string][3]*string, error) {
	rows, err := a.DB.Query("SELECT tid, sid, name, ord FROM series_of")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][3]*string{}
	for rows.Next() {
		var t string
		var s, n, o sql.NullString
		rows.Scan(&t, &s, &n, &o)
		out[t] = [3]*string{ptr(s), ptr(n), ptr(o)}
	}
	return out, rows.Err()
}

func ptr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

// BisacNames: code -> most common label (ties: the last in table order, as the Python version did).
func (a *Archive) BisacNames() (map[string]string, error) {
	rows, err := a.DB.Query("SELECT code, name, n FROM bisac ORDER BY n")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var c, n string
		var k int
		rows.Scan(&c, &n, &k)
		out[c] = n
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ libraries and catalogue listings

type Library struct {
	Key, Name, Home, Added string
	Consortium             bool
}

func (a *Archive) PutLibrary(key, name, home string, consortium bool) error {
	_, err := a.DB.Exec(`INSERT INTO library VALUES(?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET name=excluded.name, home=coalesce(excluded.home, home)`,
		key, name, nullable(home), b2i(consortium), Now())
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (a *Archive) Libraries() ([]Library, error) {
	rows, err := a.DB.Query("SELECT key, name, coalesce(home,''), coalesce(consortium,0), coalesce(added,'') FROM library ORDER BY added, key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		var l Library
		var c int
		rows.Scan(&l.Key, &l.Name, &l.Home, &c, &l.Added)
		l.Consortium = c != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

// PutListings stores raw catalogue items (in the order given). full=true: listings this crawl did not see are marked gone.
func (a *Archive) PutListings(lib string, order []string, raw map[string]json.RawMessage, titleIDs map[string]string, full bool) (int64, error) {
	t := Now()
	var gone int64
	err := a.tx(func(tx *sql.Tx) error {
		st, err := tx.Prepare(`INSERT INTO listing(lib, rid, tid, first_seen, last_seen, gone, body) VALUES(?,?,?,?,?,NULL,?)
			ON CONFLICT(lib, rid) DO UPDATE SET tid=excluded.tid, last_seen=excluded.last_seen, gone=NULL, body=excluded.body`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, rid := range order {
			if _, err := st.Exec(lib, rid, titleIDs[rid], t, t, Pack(raw[rid])); err != nil {
				return err
			}
		}
		if full {
			r, err := tx.Exec("UPDATE listing SET gone=? WHERE lib=? AND gone IS NULL AND last_seen < ?", t, lib, t)
			if err != nil {
				return err
			}
			gone, _ = r.RowsAffected()
		}
		return nil
	})
	return gone, err
}

// Listings: the current (not withdrawn) raw items of one library, in storage order.
func (a *Archive) Listings(lib string) ([]json.RawMessage, error) {
	rows, err := a.DB.Query("SELECT body FROM listing WHERE lib=? AND gone IS NULL", lib)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var b []byte
		rows.Scan(&b)
		out = append(out, Unpack(b))
	}
	return out, rows.Err()
}

func (a *Archive) LogCrawl(lib, kind, started string, seen, total, requests int, ok bool) error {
	_, err := a.DB.Exec("INSERT INTO crawl(lib, kind, started, finished, seen, total, requests, ok) VALUES(?,?,?,?,?,?,?,?)",
		lib, kind, started, Now(), seen, total, requests, b2i(ok))
	return err
}

// LastCrawl: start time of the last good crawl of these kinds, "" when none.
func (a *Archive) LastCrawl(lib string, kinds ...string) string {
	if len(kinds) == 0 {
		kinds = []string{"full", "added"}
	}
	args := []any{lib}
	for _, k := range kinds {
		args = append(args, k)
	}
	var s sql.NullString
	a.DB.QueryRow("SELECT max(started) FROM crawl WHERE lib=? AND ok=1 AND kind IN (?"+strings.Repeat(",?", len(kinds)-1)+")", args...).Scan(&s)
	return s.String
}

// ------------------------------------------------------------------ availability (latest + history of changes)

// AvailRow: one title's copies / holds at one library. Wait nil = OverDrive gave no estimate.
type AvailRow struct {
	At                  string // when observed (filled by reads)
	TID                 string
	Owned, Avail, Holds *int // nil = OverDrive sent no number (kept as NULL)
	Wait                *int
	Always              int
}

func same(a, b *int) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// PutAvailability appends to avail_hist only what changed; returns the number of changes.
func (a *Archive) PutAvailability(lib string, rows []AvailRow) (int, error) {
	prev, err := a.Availability(lib)
	if err != nil {
		return 0, err
	}
	at := Now()
	n := 0
	err = a.tx(func(tx *sql.Tx) error {
		for _, r := range rows {
			if p, ok := prev[r.TID]; ok && same(p.Owned, r.Owned) && same(p.Avail, r.Avail) && same(p.Holds, r.Holds) && same(p.Wait, r.Wait) && p.Always == r.Always {
				continue
			}
			n++
			if _, err := tx.Exec("INSERT INTO avail_hist VALUES(?,?,?,?,?,?,?,?)", lib, r.TID, at, r.Owned, r.Avail, r.Holds, r.Wait, r.Always); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT OR REPLACE INTO avail_last VALUES(?,?,?,?,?,?,?,?)", lib, r.TID, at, r.Owned, r.Avail, r.Holds, r.Wait, r.Always); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	x := int(v.Int64)
	return &x
}

// Availability: the latest known values per title at one library.
func (a *Archive) Availability(lib string) (map[string]AvailRow, error) {
	rows, err := a.DB.Query("SELECT tid, owned, avail, holds, wait, coalesce(always,0) FROM avail_last WHERE lib=?", lib)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]AvailRow{}
	for rows.Next() {
		var r AvailRow
		var o, v, h, w sql.NullInt64
		rows.Scan(&r.TID, &o, &v, &h, &w, &r.Always)
		r.Owned, r.Avail, r.Holds, r.Wait = intPtr(o), intPtr(v), intPtr(h), intPtr(w)
		out[r.TID] = r
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ Open Library

// OLKnown: archived Open Library docs for these ISBNs (value nil = asked, nothing found).
func (a *Archive) OLKnown(isbns []string) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	for i := 0; i < len(isbns); i += 500 {
		part := isbns[i:min(i+500, len(isbns))]
		args := make([]any, len(part))
		for k, s := range part {
			args[k] = s
		}
		rows, err := a.DB.Query("SELECT isbn, body FROM ol WHERE isbn IN (?"+strings.Repeat(",?", len(part)-1)+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s string
			var b []byte
			rows.Scan(&s, &b)
			out[s] = Unpack(b)
		}
		rows.Close()
	}
	return out, nil
}

func (a *Archive) PutOL(docs map[string]json.RawMessage, asked []string) error {
	t := Now()
	return a.tx(func(tx *sql.Tx) error {
		for _, i := range asked {
			var body any
			if d, ok := docs[i]; ok && d != nil {
				body = Pack(d)
			}
			if _, err := tx.Exec("INSERT OR REPLACE INTO ol VALUES(?,?,?)", i, t, body); err != nil {
				return err
			}
		}
		return nil
	})
}

// ------------------------------------------------------------------ meta flags

func (a *Archive) Flag(k string) bool {
	var v string
	return a.DB.QueryRow("SELECT v FROM meta WHERE k=?", k).Scan(&v) == nil
}

// MetaValue: a value from the archive's meta table ("" when absent).
func (a *Archive) MetaValue(k string) string {
	var v string
	a.DB.QueryRow("SELECT v FROM meta WHERE k=?", k).Scan(&v)
	return v
}

// SimilarSigs / PutSimilarSigs: per work, the hash of the inputs its published similar list was computed from.
func (a *Archive) SimilarSigs() (map[int]uint64, error) {
	out := map[int]uint64{}
	rows, err := a.DB.Query("SELECT id, sig FROM similar_sig")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var sig int64
		rows.Scan(&id, &sig)
		out[id] = uint64(sig)
	}
	return out, rows.Err()
}

func (a *Archive) PutSimilarSigs(sigs map[int]uint64) error {
	return a.tx(func(t *sql.Tx) error {
		if _, err := t.Exec("DELETE FROM similar_sig"); err != nil {
			return err
		}
		st, err := t.Prepare("INSERT INTO similar_sig(id, sig) VALUES(?,?)")
		if err != nil {
			return err
		}
		defer st.Close()
		for id, sig := range sigs {
			if _, err := st.Exec(id, int64(sig)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *Archive) SetFlag(k, v string) error {
	_, err := a.DB.Exec("INSERT OR REPLACE INTO meta VALUES(?,?)", k, v)
	return err
}

// importEnrich: one-time import of the old trimmed metadata file.
func (a *Archive) importEnrich(src string) error {
	if a.Flag("enrich_imported") {
		return nil
	}
	n := 0
	if f, err := os.Open(src); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		err := a.tx(func(tx *sql.Tx) error {
			for sc.Scan() {
				var m overdrive.Meta
				line := sc.Bytes()
				if json.Unmarshal(line, &m) != nil || m.T == "" {
					continue
				}
				if _, err := tx.Exec("INSERT OR IGNORE INTO slim VALUES(?,?)", m.T, Pack(line)); err != nil {
					return err
				}
				if len(m.SS) == 3 {
					if _, err := tx.Exec("INSERT OR IGNORE INTO series_of VALUES(?,?,?,?)", m.T, anyStr(m.SS[0]), m.SS[1], m.SS[2]); err != nil {
						return err
					}
				}
				for _, b := range m.B {
					if b[0] != nil && b[1] != nil && *b[1] != "" {
						if _, err := tx.Exec("INSERT INTO bisac(code, name, n) VALUES(?,?,1) ON CONFLICT(code, name) DO UPDATE SET n = n + 1", *b[0], *b[1]); err != nil {
							return err
						}
					}
				}
				n++
			}
			return sc.Err()
		})
		if err != nil {
			return err
		}
	}
	if n > 0 {
		a.Log.Printf("archive: imported %d records from %s", n, src)
	}
	return a.SetFlag("enrich_imported", fmt.Sprintf("%s (%d records)", Now(), n))
}

// ------------------------------------------------------------------ library records (consortium membership)

// PutLibraryInfo stores the raw /libraries/<key> record.
func (a *Archive) PutLibraryInfo(key string, body []byte) error {
	_, err := a.DB.Exec("INSERT OR REPLACE INTO library_info VALUES(?,?,?)", key, Now(), Pack(body))
	return err
}

// LibraryInfo: raw /libraries/<key> records by key.
func (a *Archive) LibraryInfo() (map[string]json.RawMessage, error) {
	rows, err := a.DB.Query("SELECT key, body FROM library_info")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var k string
		var b []byte
		rows.Scan(&k, &b)
		out[k] = Unpack(b)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ work ids

// WorkIDs is the id state carried from build to build.
type WorkIDs struct {
	Anchor map[int]string // id -> the edition it was created for
	RidID  map[string]int // edition -> its id at the last build
}

// WorkIDs loads the id state (empty maps before the first v2 build).
func (a *Archive) WorkIDs() (WorkIDs, error) {
	w := WorkIDs{Anchor: map[int]string{}, RidID: map[string]int{}}
	rows, err := a.DB.Query("SELECT id, rid FROM work_anchor")
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var id int
		var rid string
		rows.Scan(&id, &rid)
		w.Anchor[id] = rid
	}
	rows.Close()
	rows, err = a.DB.Query("SELECT rid, id FROM work_rid")
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var rid string
		rows.Scan(&rid, &id)
		w.RidID[rid] = id
	}
	return w, rows.Err()
}

// PutWorkIDs records new anchors (existing ones never change) and the current edition -> id assignment.
func (a *Archive) PutWorkIDs(newAnchors map[int]string, ridID map[string]int) error {
	return a.tx(func(t *sql.Tx) error {
		now := Now()
		for id, rid := range newAnchors {
			if _, err := t.Exec("INSERT OR IGNORE INTO work_anchor VALUES(?,?,?)", id, rid, now); err != nil {
				return err
			}
		}
		st, err := t.Prepare("INSERT INTO work_rid VALUES(?,?) ON CONFLICT(rid) DO UPDATE SET id=excluded.id WHERE id != excluded.id")
		if err != nil {
			return err
		}
		defer st.Close()
		for rid, id := range ridID {
			if _, err := st.Exec(rid, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// LibrarySlugs: library identity -> the slug it was first given.
func (a *Archive) LibrarySlugs() (map[string]string, error) {
	out := map[string]string{}
	rows, err := a.DB.Query("SELECT key, slug FROM library_slug")
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, s string
		rows.Scan(&k, &s)
		out[k] = s
	}
	return out, rows.Err()
}

// PutLibrarySlugs records slugs for libraries that have none yet (a recorded slug never changes).
func (a *Archive) PutLibrarySlugs(slugs map[string]string) error {
	return a.tx(func(t *sql.Tx) error {
		now := Now()
		for k, s := range slugs {
			if _, err := t.Exec("INSERT OR IGNORE INTO library_slug VALUES(?,?,?)", k, s, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// HighWater: the newest listing or availability observation in the archive.
func (a *Archive) HighWater() string {
	var s sql.NullString
	a.DB.QueryRow("SELECT max(x) FROM (SELECT max(last_seen) x FROM listing UNION ALL SELECT max(at) FROM avail_last)").Scan(&s)
	return s.String
}

// ------------------------------------------------------------------ consortium member checks

// MemberCheck is one comparison of a member's ebook count with its consortium's.
type MemberCheck struct {
	Key, Parent, At      string
	Ebooks, ParentEbooks int
}

// Extra: titles the member shows beyond the shared collection (its own Advantage titles).
func (m MemberCheck) Extra() int { return m.Ebooks - m.ParentEbooks }

// PutMemberCheck records a check.
func (a *Archive) PutMemberCheck(m MemberCheck) error {
	_, err := a.DB.Exec("INSERT OR REPLACE INTO member_check VALUES(?,?,?,?,?)", m.Key, m.Parent, m.At, m.Ebooks, m.ParentEbooks)
	return err
}

// LastMemberChecks: the latest check per member key.
func (a *Archive) LastMemberChecks() (map[string]MemberCheck, error) {
	rows, err := a.DB.Query(`SELECT key, parent, at, coalesce(ebooks,0), coalesce(parent_ebooks,0) FROM member_check m
		WHERE at = (SELECT max(at) FROM member_check WHERE key = m.key)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MemberCheck{}
	for rows.Next() {
		var m MemberCheck
		rows.Scan(&m.Key, &m.Parent, &m.At, &m.Ebooks, &m.ParentEbooks)
		out[m.Key] = m
	}
	return out, rows.Err()
}

// LastMemberCheckAt: when members were last checked ("" never).
func (a *Archive) LastMemberCheckAt() string {
	var s sql.NullString
	a.DB.QueryRow("SELECT max(at) FROM member_check").Scan(&s)
	return s.String
}

// PutBranches stores a consortium's raw /branches answer (the latest one; changes are logged by the caller).
func (a *Archive) PutBranches(key string, body []byte) error {
	_, err := a.DB.Exec("INSERT OR REPLACE INTO library_branches VALUES(?,?,?)", key, Now(), Pack(body))
	return err
}

// Branches: raw /branches answers by consortium key.
func (a *Archive) Branches() (map[string]json.RawMessage, error) {
	rows, err := a.DB.Query("SELECT key, body FROM library_branches")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]json.RawMessage{}
	for rows.Next() {
		var k string
		var b []byte
		rows.Scan(&k, &b)
		out[k] = Unpack(b)
	}
	return out, rows.Err()
}

// PutRegistry stores the national library registry (replacing an earlier import).
func (a *Archive) PutRegistry(body []byte) error {
	_, err := a.DB.Exec("INSERT OR REPLACE INTO registry VALUES('us', ?, ?)", Now(), Pack(body))
	return err
}

// Registry returns the imported registry JSON (nil when none).
func (a *Archive) Registry() []byte {
	var b []byte
	if a.DB.QueryRow("SELECT body FROM registry WHERE name='us'").Scan(&b) != nil {
		return nil
	}
	return Unpack(b)
}

// ------------------------------------------------------------------ request budget and log

// Budget implements overdrive.Recorder: a daily cap on upstream requests (0 = none), of which the last Reserve share is kept
// for interactive requests (a visitor waiting on live availability or a cover), and an hourly request log.
type Budget struct {
	a       *Archive
	Cap     int
	Reserve float64
	mu      sync.Mutex
	day     string
	used    int
}

// NewBudget loads today's count from the log.
func (a *Archive) NewBudget(cap int, reserve float64) *Budget {
	b := &Budget{a: a, Cap: cap, Reserve: reserve}
	b.roll()
	return b
}

func today() string { return time.Now().UTC().Format("2006-01-02") }

func (b *Budget) roll() {
	if d := today(); d != b.day {
		b.day, b.used = d, 0
		b.a.DB.QueryRow("SELECT coalesce(sum(n),0) FROM request_log WHERE day=?", d).Scan(&b.used)
	}
}

// Allow refuses once the day's budget is spent (background work stops at Cap*(1-Reserve)).
func (b *Budget) Allow(host string, interactive bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roll()
	if b.Cap <= 0 {
		return nil
	}
	limit := b.Cap
	if !interactive {
		limit = int(float64(b.Cap) * (1 - b.Reserve))
	}
	if b.used >= limit {
		return fmt.Errorf("%w (%d of %d today)", overdrive.ErrBudget, b.used, b.Cap)
	}
	return nil
}

// Record counts one request.
func (b *Budget) Record(host, endpoint string, status, bytes int, ms int64) {
	b.mu.Lock()
	b.roll()
	b.used++
	day := b.day
	b.mu.Unlock()
	b.a.DB.Exec(`INSERT INTO request_log VALUES(?,?,?,?,?,1,?,?) ON CONFLICT(day,hour,host,endpoint,status)
		DO UPDATE SET n=n+1, bytes=bytes+excluded.bytes, ms=ms+excluded.ms`, day, time.Now().UTC().Hour(), host, endpoint, status, bytes, ms)
}

// Used: requests made today.
func (b *Budget) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roll()
	return b.used
}

// UsageByHost: today's requests per host.
func (a *Archive) UsageByHost(day string) map[string]int {
	out := map[string]int{}
	rows, err := a.DB.Query("SELECT host, sum(n) FROM request_log WHERE day=? GROUP BY host", day)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		var n int
		rows.Scan(&h, &n)
		out[h] = n
	}
	return out
}

// ------------------------------------------------------------------ page cache for crawls in progress

// PageCache implements overdrive.PageCache for one crawl (scope = library key + kind). Pages older than MaxAge are ignored:
// a crawl resumed days later starts over rather than mixing old and new pages.
type PageCache struct {
	a      *Archive
	Scope  string
	MaxAge time.Duration
}

func (a *Archive) PageCache(scope string) *PageCache {
	return &PageCache{a: a, Scope: scope, MaxAge: 72 * time.Hour}
}

func (p *PageCache) Get(u string) ([]byte, bool) {
	var b []byte
	var at string
	if p.a.DB.QueryRow("SELECT body, fetched FROM page_cache WHERE scope=? AND url=?", p.Scope, u).Scan(&b, &at) != nil {
		return nil, false
	}
	if t, err := time.Parse("2006-01-02T15:04:05Z", at); err != nil || time.Since(t) > p.MaxAge {
		return nil, false
	}
	return Unpack(b), true
}

func (p *PageCache) Put(u string, body []byte) {
	p.a.DB.Exec("INSERT OR REPLACE INTO page_cache VALUES(?,?,?,?)", p.Scope, u, Now(), Pack(body))
}

// Pages: how many pages are cached (a resumed crawl reports it).
func (p *PageCache) Pages() int {
	var n int
	p.a.DB.QueryRow("SELECT count(*) FROM page_cache WHERE scope=?", p.Scope).Scan(&n)
	return n
}

// Clear drops the scope's pages (the crawl completed and its listings are archived).
func (p *PageCache) Clear() { p.a.DB.Exec("DELETE FROM page_cache WHERE scope=?", p.Scope) }

// AvailabilityFor: the latest known values for some titles at one library.
func (a *Archive) AvailabilityFor(lib string, tids []string) map[string]AvailRow {
	out := map[string]AvailRow{}
	for _, t := range tids {
		var r AvailRow
		var o, av, h, w sql.NullInt64
		var at sql.NullString
		if a.DB.QueryRow("SELECT at, owned, avail, holds, wait, coalesce(always,0) FROM avail_last WHERE lib=? AND tid=?", lib, t).
			Scan(&at, &o, &av, &h, &w, &r.Always) == nil {
			r.TID, r.At = t, at.String
			r.Owned, r.Avail, r.Holds, r.Wait = intPtr(o), intPtr(av), intPtr(h), intPtr(w)
			out[t] = r
		}
	}
	return out
}

// CrawlRow is one entry of the crawl log.
type CrawlRow struct {
	Lib      string  `json:"lib"`
	Kind     string  `json:"kind"`
	Started  string  `json:"started"`
	Finished *string `json:"finished"`
	OK       bool    `json:"ok"`
	Requests int     `json:"requests"`
	Seen     int     `json:"seen"`
}

// RecentCrawls: the latest n crawl log entries.
func (a *Archive) RecentCrawls(n int) []CrawlRow {
	var out []CrawlRow
	rows, err := a.DB.Query("SELECT lib, kind, coalesce(started,''), finished, coalesce(ok,0), coalesce(requests,0), coalesce(seen,0) FROM crawl ORDER BY id DESC LIMIT ?", n)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var c CrawlRow
		var f sql.NullString
		var ok int
		rows.Scan(&c.Lib, &c.Kind, &c.Started, &f, &ok, &c.Requests, &c.Seen)
		c.OK = ok != 0
		if f.Valid {
			c.Finished = &f.String
		}
		out = append(out, c)
	}
	return out
}

// CollectionSize is an observed catalogue ebook count, including zero.
type CollectionSize struct {
	Key, At string
	Ebooks  int
}

func (a *Archive) PutCollectionSize(s CollectionSize) error {
	_, err := a.DB.Exec("INSERT INTO collection_size(key,at,ebooks) VALUES(?,?,?)", s.Key, s.At, s.Ebooks)
	return err
}
func (a *Archive) LatestCollectionSizes() (map[string]CollectionSize, error) {
	rows, err := a.DB.Query(`SELECT c.key,c.at,c.ebooks FROM collection_size c
 WHERE c.at=(SELECT max(x.at) FROM collection_size x WHERE x.key=c.key)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]CollectionSize{}
	for rows.Next() {
		var s CollectionSize
		if err := rows.Scan(&s.Key, &s.At, &s.Ebooks); err != nil {
			return nil, err
		}
		out[s.Key] = s
	}
	return out, rows.Err()
}
