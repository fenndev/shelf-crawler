// Package index builds books.db, the search index the web app reads: schema, merge of crawled records into works,
// derived columns (authors, series), details (reading levels, page counts), similar-book vectors and the library registry.
package index

import (
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// Columns added after the first release (CREATE TABLE IF NOT EXISTS doesn't add them to an existing DB).
var migrations = [][3]string{{"library", "avail_at", "TEXT"}, {"avail", "wait", "INTEGER"}, {"book", "pages", "INTEGER"},
	{"book", "grade", "REAL"}, {"book", "lexile", "INTEGER"}, {"book", "interest", "TEXT"}}

// Open opens (or creates) an index database with the full schema.
func Open(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(60000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	for _, m := range migrations {
		if !hasColumn(db, m[0], m[1]) {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", m[0], m[1], m[2])); err != nil {
				return nil, err
			}
		}
	}
	for _, s := range []string{"CREATE INDEX IF NOT EXISTS book_author_id ON book(author_id) WHERE author_id IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS book_series_id ON book(series_id, series_pos) WHERE series_id IS NOT NULL"} {
		if _, err := db.Exec(s); err != nil {
			return nil, err
		}
	}
	return db, nil
}

func hasColumn(db *sql.DB, table, col string) bool {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk)
		if name == col {
			return true
		}
	}
	return false
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// MarkChanged records that the set of books or their details changed (meta.merged_at): the next publish rebuilds the v2
// index instead of only refreshing availability in place.
func MarkChanged(q interface {
	Exec(string, ...any) (sql.Result, error)
}) error {
	_, err := q.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('merged_at', ?)", time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// SetVersion bumps meta.version: the web app drops its caches when it changes.
func SetVersion(q interface {
	Exec(string, ...any) (sql.Result, error)
}) error {
	_, err := q.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('version', ?)", fmt.Sprintf("%.6f", float64(time.Now().UnixNano())/1e9))
	return err
}

// ------------------------------------------------------------------ library registry

// Library is one indexed library.
type Library struct {
	ID                    int
	Slug, Key, Name, Site string
	Home                  string
	Consortium            bool
	CrawledAt             string
}

// EnsureLibrary returns the id of the library with this slug, adding it when new. (Ids used to be bit positions in a
// 52-bit mask; they are plain ids now, with no limit.)
func EnsureLibrary(db *sql.DB, slug, key, name, site, home string, consortium bool) (int, error) {
	var id int
	if db.QueryRow("SELECT id FROM library WHERE slug=?", slug).Scan(&id) == nil {
		return id, nil
	}
	if err := db.QueryRow("SELECT coalesce(max(id)+1, 0) FROM library").Scan(&id); err != nil {
		return 0, err
	}
	if site == "" {
		site = key
	}
	_, err := db.Exec("INSERT INTO library(id,slug,key,name,site,home,held,is_consortium,status,added_at) VALUES(?,?,?,?,?,?,0,?,'ready',?)",
		id, slug, key, name, site, nullStr(home), b2i(consortium), now())
	return id, err
}

var reSlug = regexp.MustCompile(`[^a-z0-9]+`)

// SlugFor makes a unique slug from an OverDrive key.
func SlugFor(db *sql.DB, key string) string {
	s := strings.Trim(reSlug.ReplaceAllString(strings.ToLower(key), "-"), "-")
	if len(s) > 30 {
		s = s[:30]
	}
	base, n := s, 2
	for {
		var x int
		if db.QueryRow("SELECT 1 FROM library WHERE slug=?", s).Scan(&x) != nil {
			return s
		}
		s = fmt.Sprintf("%s-%d", base, n)
		n++
	}
}

// Libraries lists the registry.
func Libraries(db *sql.DB, where string, args ...any) ([]Library, error) {
	rows, err := db.Query("SELECT id, slug, key, name, coalesce(site,''), coalesce(home,''), is_consortium, coalesce(crawled_at,'') FROM library "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		var l Library
		var c int
		rows.Scan(&l.ID, &l.Slug, &l.Key, &l.Name, &l.Site, &l.Home, &c, &l.CrawledAt)
		l.Consortium = c != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

func nullStr(s string) any {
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
