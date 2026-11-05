package export

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Live is one live availability answer (a visitor opened a book page and the crawler asked OverDrive).
type Live struct {
	Lib, Rid            string // library key, reserve id
	At                  string // when OverDrive answered (UTC, archive format)
	Owned, Avail, Holds *int
	Wait                *int
	Always              int
}

// ApplyLive writes live answers into the working index and the published index's holding rows, so cards, filters and
// the "available now" sort agree with what book pages showed. The crawler batches the answers (every few minutes, not
// per request), because every write to the published index makes the web app drop its caches. Only the holdings of the
// works concerned are recomputed, with the same best-edition rule as Build; nothing is added or removed. Answers for
// titles or libraries the published index does not have are kept in the working index only.
func ApplyLive(src *sql.DB, out string, lives []Live) (int, error) {
	if len(lives) == 0 {
		return 0, nil
	}
	// 1. the working index (the next full build and the next in-place pass start from it)
	tx, err := src.Begin()
	if err != nil {
		return 0, err
	}
	for _, l := range lives {
		if _, err := tx.Exec(`UPDATE avail SET owned=?, avail=?, holds=?, wait=?, atype=?
			WHERE rid=? AND lib_id=(SELECT id FROM library WHERE key=?)`, l.Owned, l.Avail, l.Holds, l.Wait, l.Always, l.Rid, l.Lib); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}

	// 2. the published index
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
		return 0, nil // a full export is due anyway; the working index already has the answers
	}
	type pair struct {
		work, lib int
		libKey    string
	}
	when := map[pair]string{}
	for _, l := range lives {
		var p pair
		if dst.QueryRow("SELECT work_id FROM edition WHERE rid=?", l.Rid).Scan(&p.work) != nil ||
			dst.QueryRow("SELECT id FROM library WHERE key=? AND indexed=1", l.Lib).Scan(&p.lib) != nil {
			continue
		}
		p.libKey = l.Lib
		if l.At > when[p] {
			when[p] = l.At
		}
	}
	n := 0
	dtx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	for p, at := range when {
		// every edition of the work at this library, from the working index, best one first (as Build and UpdateAvailability)
		var rids []any
		rows, err := dtx.Query("SELECT rid FROM edition WHERE work_id=?", p.work)
		if err != nil {
			dtx.Rollback()
			return 0, err
		}
		for rows.Next() {
			var r string
			rows.Scan(&r)
			rids = append(rids, r)
		}
		rows.Close()
		if len(rids) == 0 {
			continue
		}
		q := `SELECT a.rid, coalesce(a.fmts,0), coalesce(a.atype,0), a.owned, a.avail, a.holds, a.wait FROM avail a
			WHERE a.lib_id=(SELECT id FROM library WHERE key=?) AND a.rid IN (?` + strings.Repeat(",?", len(rids)-1) + `)`
		srows, err := src.Query(q, append([]any{p.libKey}, rids...)...)
		if err != nil {
			dtx.Rollback()
			return 0, err
		}
		var best availRow
		editions, found := 0, false
		var fmts int64
		for srows.Next() {
			var a availRow
			srows.Scan(&a.rid, &a.fmts, &a.always, &a.owned, &a.avail, &a.holds, &a.wait)
			editions++
			fmts |= a.fmts
			if !found || holdingScore(a) > holdingScore(best) {
				best, found = a, true
			}
		}
		srows.Close()
		if !found {
			continue
		}
		res, err := dtx.Exec(`UPDATE holding SET edition_id=(SELECT id FROM edition WHERE rid=?), editions=?, fmts=?, owned=?, avail=?,
			holds=?, wait=?, always=?, avail_at=? WHERE work_id=? AND lib_id=?`,
			best.rid, editions, fmts, best.owned, best.avail, best.holds, best.wait, best.always, at, p.work, p.lib)
		if err != nil {
			dtx.Rollback()
			return 0, err
		}
		if c, _ := res.RowsAffected(); c > 0 {
			n++
		}
	}
	if n > 0 {
		var built string
		dtx.QueryRow("SELECT v FROM meta WHERE k='built_at'").Scan(&built)
		dtx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('version', ?)", built+"/"+time.Now().UTC().Format("20060102T150405.000Z"))
	}
	return n, dtx.Commit()
}
