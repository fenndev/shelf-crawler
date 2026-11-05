package export

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	shelfcrawler "github.com/fenndev/shelf-crawler"
)

// UpdateAvailability refreshes the copies / holds / wait of every holding in the published index from the working index,
// in place, in one transaction, and sets a new meta.version (contract section 8: incremental updates). Works and holdings are
// not added or removed here: that takes a full Build. It is what a day without new titles needs, and it costs a pass over
// the holdings instead of a rebuild.
func UpdateAvailability(src *sql.DB, out string) (int, error) {
	target, err := filepath.EvalSymlinks(out)
	if err != nil {
		return 0, fmt.Errorf("no published index at %s: %w", out, err)
	}
	dst, err := sql.Open("sqlite", "file:"+target+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(30000)")
	if err != nil {
		return 0, err
	}
	defer dst.Close()
	dst.SetMaxOpenConns(1)
	if !sameMajor(dst) {
		return 0, fmt.Errorf("the published index at %s has another schema major: a full export is needed", target)
	}

	// edition (reserve id) -> v2 edition id and work; library key -> v2 library id
	ed := map[string][2]int{}
	rows, err := dst.Query("SELECT rid, id, work_id FROM edition")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var rid string
		var id, w int
		rows.Scan(&rid, &id, &w)
		ed[rid] = [2]int{id, w}
	}
	rows.Close()
	libOf := map[string]int{}
	if rows, err = dst.Query("SELECT key, id FROM library WHERE indexed=1"); err != nil {
		return 0, err
	}
	for rows.Next() {
		var k string
		var id int
		rows.Scan(&k, &id)
		libOf[k] = id
	}
	rows.Close()

	// the working index's rows, best edition per (work, library) as in Build, one library at a time (ORDER BY lib_id uses
	// avail_lib): memory is one library's collection, not the country's
	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	st, err := tx.Prepare(`UPDATE holding SET edition_id=?, editions=?, fmts=?, owned=?, avail=?, holds=?, wait=?, always=?, avail_at=?
		WHERE work_id=? AND lib_id=?`)
	if err != nil {
		tx.Rollback()
		return 0, err
	}
	defer st.Close()
	type best struct {
		row      availRow
		editions int
		fmts     int64
	}
	availAt := map[int]sql.NullString{}
	bests := map[int]*best{} // work -> best, for the current library
	var order []int
	cur, n := -1, 0
	flush := func() error {
		for _, w := range order {
			b := bests[w]
			a := b.row
			res, err := st.Exec(ed[a.rid][0], b.editions, b.fmts, a.owned, a.avail, a.holds, a.wait, a.always, availAt[cur], w, cur)
			if err != nil {
				return err
			}
			if c, _ := res.RowsAffected(); c > 0 {
				n++
			}
		}
		order = order[:0]
		clear(bests)
		return nil
	}
	if rows, err = src.Query(`SELECT a.book_id, a.lib_id, a.rid, coalesce(a.fmts,0), coalesce(a.atype,0), a.owned, a.avail, a.holds, a.wait, l.key, l.avail_at
		FROM avail a JOIN library l ON l.id=a.lib_id ORDER BY a.lib_id, a.book_id, a.rid`); err != nil {
		tx.Rollback()
		return 0, err
	}
	for rows.Next() {
		var a availRow
		var lkey string
		var at sql.NullString
		rows.Scan(&a.book, &a.lib, &a.rid, &a.fmts, &a.always, &a.owned, &a.avail, &a.holds, &a.wait, &lkey, &at)
		e, ok := ed[a.rid]
		lib, lok := libOf[lkey]
		if !ok || !lok {
			continue // a title or library the published index does not have yet: the next full build adds it
		}
		if lib != cur {
			if err := flush(); err != nil {
				rows.Close()
				tx.Rollback()
				return 0, err
			}
			cur = lib
		}
		availAt[lib] = at
		b := bests[e[1]]
		if b == nil {
			bests[e[1]] = &best{row: a, editions: 1, fmts: a.fmts}
			order = append(order, e[1])
			continue
		}
		b.editions++
		b.fmts |= a.fmts
		if holdingScore(a) > holdingScore(b.row) {
			b.row = a
		}
	}
	rows.Close()
	if err := flush(); err != nil {
		tx.Rollback()
		return 0, err
	}
	for lib, at := range availAt {
		tx.Exec("UPDATE library SET avail_at=? WHERE id=?", at, lib)
	}
	var built string
	tx.QueryRow("SELECT v FROM meta WHERE k='built_at'").Scan(&built)
	tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('version', ?)", built+"/"+time.Now().UTC().Format("20060102T150405.000Z"))
	tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('availability_at', ?)", time.Now().UTC().Format("2006-01-02T15:04:05Z"))
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// NeedsBuild: has the working index's set of books changed since the published index was built? (A merge records
// meta.merged_at in the working index; Build copies it to the published index as source_merged_at.)
func NeedsBuild(src *sql.DB, out string) bool {
	target, err := filepath.EvalSymlinks(out)
	if err != nil {
		return true
	}
	dst, err := sql.Open("sqlite", "file:"+target+"?mode=ro")
	if err != nil {
		return true
	}
	defer dst.Close()
	if !sameMajor(dst) {
		return true
	}
	var have, want sql.NullString
	if dst.QueryRow("SELECT v FROM meta WHERE k='source_merged_at'").Scan(&have) != nil {
		return true
	}
	src.QueryRow("SELECT v FROM meta WHERE k='merged_at'").Scan(&want)
	var libsDst, libsSrc int
	dst.QueryRow("SELECT count(*) FROM library WHERE indexed=1").Scan(&libsDst)
	src.QueryRow("SELECT count(*) FROM library WHERE crawled_at IS NOT NULL").Scan(&libsSrc)
	return !want.Valid || want.String != have.String || libsDst != libsSrc
}

// holdingScore ranks a library's editions of one work for its holding row (contract section 6): always available first,
// then the most copies free now, then the most copies owned.
func holdingScore(a availRow) int64 {
	var s int64
	if a.always != 0 {
		s += 1 << 50
	}
	return s + min(a.avail.Int64, 1<<20)<<25 + min(a.owned.Int64, 1<<24)
}

// sameMajor: does this index declare the schema major this crawler writes?
func sameMajor(db *sql.DB) bool {
	var v string
	if db.QueryRow("SELECT v FROM meta WHERE k='schema_version'").Scan(&v) != nil {
		return false
	}
	return strings.SplitN(v, ".", 2)[0] == strings.SplitN(shelfcrawler.SchemaVersion, ".", 2)[0]
}
