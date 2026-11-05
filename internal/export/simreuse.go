package export

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"time"
)

// Incremental similar lists. Computing every work's list is the slowest part of a national build (about half of it), and
// most lists do not change from one day to the next. So a build copies the previous generation's list of every work whose
// inputs are unchanged (simSig) and whose neighbours all still exist, and computes the rest: new works, changed works, and
// works that pointed at a work that is gone. Every SimilarFullDays (default 7) everything is recomputed, so old works pick
// up new neighbours and popularity changes (popularity is left out of the signature: it drifts daily).

// simSig: a hash of what a work's similar list is computed from, except popularity.
func simSig(w *simWork) uint64 {
	h := fnv.New64a()
	var b [8]byte
	num := func(v int64) { binary.LittleEndian.PutUint64(b[:], uint64(v)); h.Write(b[:]) }
	str := func(s string) { num(int64(len(s))); h.Write([]byte(s)) }
	ints := func(l []int) {
		num(int64(len(l)))
		for _, v := range l {
			num(int64(v))
		}
	}
	num(int64(w.lang))
	num(int64(len(w.vec)))
	for _, v := range w.vec {
		h.Write([]byte{byte(v)})
	}
	num(w.seriesID)
	str(w.seriesName)
	ints(w.authors)
	str(w.authorLow)
	str(w.key)
	num(int64(len(w.tw)))
	for _, t := range w.tw {
		str(t)
	}
	ints(w.subjects)
	ints(w.bisac)
	return h.Sum64()
}

type simPlan struct {
	prev   string       // the previous generation's file, when its lists can be reused
	reuse  map[int]bool // work ids whose previous list is copied
	full   bool         // everything is recomputed
	prevAt string       // the previous generation's similar_at
}

// planSimilar decides which lists to reuse. Any doubt (no previous generation, another schema major or list length, a
// failed read, a full recompute due) means recomputing everything.
func planSimilar(o Options, in *simInput, sigs map[int]uint64, now time.Time) simPlan {
	full := simPlan{full: true}
	if o.SimilarFullDays < 0 {
		return full
	}
	days := o.SimilarFullDays
	if days == 0 {
		days = 7
	}
	last, err := time.Parse("2006-01-02T15:04:05Z", o.Archive.MetaValue("similar_full_at"))
	if err != nil || now.Sub(last) >= time.Duration(days)*24*time.Hour {
		return full
	}
	prev, err := filepath.EvalSymlinks(o.Out)
	if err != nil {
		return full
	}
	db, err := sql.Open("sqlite", "file:"+prev+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return full
	}
	defer db.Close()
	var k, at string
	if !sameMajor(db) || db.QueryRow("SELECT v FROM meta WHERE k='similar_k'").Scan(&k) != nil || k != fmt.Sprint(o.SimilarK) {
		return full
	}
	db.QueryRow("SELECT v FROM meta WHERE k='similar_at'").Scan(&at)
	prevSigs, err := o.Archive.SimilarSigs()
	if err != nil || len(prevSigs) == 0 {
		return full
	}
	live := make(map[int]bool, len(in.works))
	for _, w := range in.works {
		live[w.id] = true
	}
	stale := map[int]bool{}
	rows, err := db.Query("SELECT work_id, neighbour_id FROM similar")
	if err != nil {
		return full
	}
	for rows.Next() {
		var id, n int
		rows.Scan(&id, &n)
		if !live[n] {
			stale[id] = true
		}
	}
	if rows.Close(); rows.Err() != nil {
		return full
	}
	p := simPlan{prev: prev, reuse: map[int]bool{}, prevAt: at}
	for _, w := range in.works {
		// a work with a signature was in the previous build (with a list, or none found); a new work has none
		if old, ok := prevSigs[w.id]; ok && old == sigs[w.id] && !stale[w.id] {
			p.reuse[w.id] = true
		}
	}
	return p
}

// copySimilar copies the previous generation's rows of the reused works into the new file, streaming.
func copySimilar(w *writer, prev string, reuse map[int]bool) (int, error) {
	db, err := sql.Open("sqlite", "file:"+prev+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT work_id, rank, neighbour_id, why FROM similar ORDER BY work_id, rank")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, rank, nb int
		var why sql.NullString
		if err := rows.Scan(&id, &rank, &nb, &why); err != nil {
			return n, err
		}
		if reuse[id] {
			w.exec("INSERT INTO similar(work_id, rank, neighbour_id, why) VALUES(?,?,?,?)", id, rank, nb, why)
			n++
		}
	}
	return n, rows.Err()
}
