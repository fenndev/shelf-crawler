package index

import (
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/text"
)

// SeriesSource gives OverDrive's series per title id: [series id, name, reading order] (nil fields allowed).
type SeriesSource func() (map[string][3]*string, error)

// Derive recomputes the columns that need the whole index (cheap, idempotent; runs after every merge):
// HTML entities in names, book.author_id, and the series tables.
func Derive(db *sql.DB, series SeriesSource, logger *log.Logger) error {
	n, err := decodeEntities(db)
	if err != nil {
		return err
	}
	logger.Printf("entities decoded: %d", n)
	if n, err = authorIDs(db); err != nil {
		return err
	}
	logger.Printf("author_id set: %d", n)
	books, ser, err := Series(db, series)
	if err != nil {
		return err
	}
	logger.Printf("series linked (books, series): (%d, %d)", books, ser)
	return nil
}

func decodeEntities(db *sql.DB) (int, error) {
	n := 0
	for _, t := range []struct {
		table string
		cols  []string
	}{{"book", []string{"title", "subtitle", "author", "series", "publisher"}}, {"author", []string{"name"}}} {
		var like []string
		for _, c := range t.cols {
			like = append(like, c+" LIKE '%&%;%'")
		}
		rows, err := db.Query(fmt.Sprintf("SELECT rowid, %s FROM %s WHERE %s", strings.Join(t.cols, ","), t.table, strings.Join(like, " OR ")))
		if err != nil {
			return 0, err
		}
		type upd struct {
			id   int64
			vals []any
		}
		var todo []upd
		for rows.Next() {
			vals := make([]sql.NullString, len(t.cols))
			ptrs := []any{new(int64)}
			for i := range vals {
				ptrs = append(ptrs, &vals[i])
			}
			rows.Scan(ptrs...)
			changed := false
			out := make([]any, len(vals))
			for i, v := range vals {
				if !v.Valid {
					continue
				}
				d := text.Unescape(v.String)
				out[i] = d
				if d != v.String {
					changed = true
				}
			}
			if changed {
				todo = append(todo, upd{*ptrs[0].(*int64), out})
			}
		}
		rows.Close()
		var sets []string
		for _, c := range t.cols {
			sets = append(sets, c+"=?")
		}
		for _, u := range todo {
			if _, err := db.Exec(fmt.Sprintf("UPDATE %s SET %s WHERE rowid=?", t.table, strings.Join(sets, ",")), append(u.vals, u.id)...); err != nil {
				return 0, err
			}
			n++
		}
	}
	return n, nil
}

// authorIDs: the lead author is the one whose normalised name equals the book's display author, else the first 'Author' creator.
func authorIDs(db *sql.DB) (int, error) {
	norm := map[string]int{}
	rows, err := db.Query("SELECT id, norm FROM author")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var i int
		var s string
		rows.Scan(&i, &s)
		norm[s] = i
	}
	rows.Close()
	first := map[int]int{}
	rows, err = db.Query("SELECT ba.book_id, ba.author_id FROM book_author ba JOIN book b ON b.id=ba.book_id WHERE b.author_id IS NULL AND ba.role='Author'")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var b, a int
		rows.Scan(&b, &a)
		if _, ok := first[b]; !ok {
			first[b] = a
		}
	}
	rows.Close()
	type pair struct{ a, b int }
	var todo []pair
	rows, err = db.Query("SELECT id, coalesce(author,'') FROM book WHERE author_id IS NULL")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var b int
		var name string
		rows.Scan(&b, &name)
		a := norm[text.NormAuthor(name)]
		if a == 0 {
			a = first[b]
		}
		if a != 0 {
			todo = append(todo, pair{a, b})
		}
	}
	rows.Close()
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	for _, p := range todo {
		if _, err := tx.Exec("UPDATE book SET author_id=? WHERE id=?", p.a, p.b); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	return len(todo), tx.Commit()
}

// Series sets book.series_id / series_pos / series from OverDrive's detailedSeries (else the library-supplied series text),
// recomputed for every book (a second or two). Name variants merge ("Discworld" / "The Discworld Series"), but one name can
// belong to unrelated series ("Border Trilogy" by Cormac McCarthy and by Amanda Scott): inside a name, books are grouped when
// they share an author or OverDrive's series id; the biggest group keeps the plain key, the others become "<key>#<lead author>".
// Books with no author and no id join the biggest group. Single-book series are dropped. IDs come from the series table by key.
func Series(db *sql.DB, source SeriesSource) (int, int, error) {
	ss, err := source()
	if err != nil {
		return 0, 0, err
	}
	eds := map[int][]string{}
	rows, err := db.Query("SELECT book_id, tid FROM edition WHERE tid IS NOT NULL")
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var b int
		var t string
		rows.Scan(&b, &t)
		eds[b] = append(eds[b], t)
	}
	rows.Close()
	auth := map[int]map[int]bool{}
	rows, err = db.Query("SELECT book_id, author_id FROM book_author WHERE role='Author'")
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var b, a int
		rows.Scan(&b, &a)
		if auth[b] == nil {
			auth[b] = map[int]bool{}
		}
		auth[b][a] = true
	}
	rows.Close()
	anorm := map[int]string{}
	rows, _ = db.Query("SELECT id, norm FROM author")
	for rows.Next() {
		var i int
		var s string
		rows.Scan(&i, &s)
		anorm[i] = s
	}
	rows.Close()
	ids := map[string]int{}
	nxt := 1
	rows, _ = db.Query("SELECT id, norm FROM series")
	for rows.Next() {
		var i int
		var s string
		rows.Scan(&i, &s)
		ids[s] = i
		nxt = max(nxt, i+1)
	}
	rows.Close()

	type member struct {
		book int
		pos  *float64
		od   string
	}
	names := map[string]map[string]int{} // key -> spelling -> count (display name = most common, first seen on ties)
	nameOrder := map[string][]string{}
	var keyOrder []string
	byKey := map[string][]member{}
	rows, err = db.Query("SELECT id, coalesce(tid,''), coalesce(series,''), title FROM book")
	if err != nil {
		return 0, 0, err
	}
	type brow struct {
		id              int
		tid, raw, title string
	}
	var books []brow
	for rows.Next() {
		var r brow
		rows.Scan(&r.id, &r.tid, &r.raw, &r.title)
		books = append(books, r)
	}
	rows.Close()
	for _, r := range books {
		v, ok := ss[r.tid]
		if !ok || v[1] == nil {
			ok = false
			for _, t := range eds[r.id] {
				if x, has := ss[t]; has && x[1] != nil {
					v, ok = x, true
					break
				}
			}
		}
		var name, order, od string
		if ok {
			name = *v[1]
			if v[2] != nil {
				order = *v[2]
			}
			if v[0] != nil {
				od = *v[0]
			}
		} else if text.Strip(r.raw) != "" {
			name = text.Strip(r.raw)
		} else {
			continue
		}
		k := text.SeriesNorm(name)
		if len([]rune(k)) < 2 {
			continue
		}
		disp := text.Strip(text.Unescape(name))
		if names[k] == nil {
			names[k] = map[string]int{}
		}
		if names[k][disp] == 0 {
			nameOrder[k] = append(nameOrder[k], disp)
		}
		names[k][disp]++
		if _, seen := byKey[k]; !seen {
			keyOrder = append(keyOrder, k)
		}
		byKey[k] = append(byKey[k], member{r.id, text.ParsePos(order, r.title), od})
	}
	display := func(k string) string {
		best, n := "", -1
		for _, s := range nameOrder[k] {
			if names[k][s] > n {
				best, n = s, names[k][s]
			}
		}
		return best
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, 0, err
	}
	type grp struct {
		ms   []member
		auth map[int]bool
		od   map[string]bool
	}
	var rowsOut [][3]any
	for _, k := range keyOrder {
		var groups []*grp
		var loose []member
		for _, m := range byKey[k] {
			a := auth[m.book]
			if len(a) == 0 && m.od == "" {
				loose = append(loose, m)
				continue
			}
			ng := &grp{ms: []member{m}, auth: map[int]bool{}, od: map[string]bool{}}
			for x := range a {
				ng.auth[x] = true
			}
			if m.od != "" {
				ng.od[m.od] = true
			}
			var keep []*grp
			for _, g := range groups {
				hit := m.od != "" && g.od[m.od]
				for x := range a {
					if g.auth[x] {
						hit = true
					}
				}
				if hit {
					ng.ms = append(ng.ms, g.ms...)
					for x := range g.auth {
						ng.auth[x] = true
					}
					for x := range g.od {
						ng.od[x] = true
					}
				} else {
					keep = append(keep, g)
				}
			}
			groups = append(keep, ng)
		}
		sort.SliceStable(groups, func(i, j int) bool { return len(groups[i].ms) > len(groups[j].ms) })
		if len(groups) > 0 {
			groups[0].ms = append(groups[0].ms, loose...)
		} else {
			groups = []*grp{{ms: loose}}
		}
		for gi, g := range groups {
			if len(g.ms) < 2 {
				continue
			}
			key := k
			if gi > 0 {
				lead := ""
				for x := range g.auth {
					if n := anorm[x]; lead == "" || n < lead {
						lead = n
					}
				}
				if lead == "" {
					lead = fmt.Sprint(gi)
				}
				key = k + "#" + lead
			}
			if _, ok := ids[key]; !ok {
				ids[key] = nxt
				nxt++
				if _, err := tx.Exec("INSERT INTO series(id, norm, name) VALUES(?,?,?)", ids[key], key, display(k)); err != nil {
					tx.Rollback()
					return 0, 0, err
				}
			}
			for _, m := range g.ms {
				rowsOut = append(rowsOut, [3]any{ids[key], m.pos, m.book})
			}
		}
	}
	for _, q := range []string{"UPDATE book SET series_id=NULL, series_pos=NULL"} {
		if _, err := tx.Exec(q); err != nil {
			tx.Rollback()
			return 0, 0, err
		}
	}
	st, err := tx.Prepare("UPDATE book SET series_id=?, series_pos=? WHERE id=?")
	if err != nil {
		tx.Rollback()
		return 0, 0, err
	}
	for _, r := range rowsOut {
		if _, err := st.Exec(r[0], r[1], r[2]); err != nil {
			tx.Rollback()
			return 0, 0, err
		}
	}
	st.Close()
	for _, q := range []string{
		"UPDATE book SET series=(SELECT name FROM series WHERE series.id=book.series_id) WHERE series_id IS NOT NULL",
		"UPDATE series SET n=(SELECT count(*) FROM book WHERE series_id=series.id)",
		"DELETE FROM series WHERE n=0"} {
		if _, err := tx.Exec(q); err != nil {
			tx.Rollback()
			return 0, 0, err
		}
	}
	var n int
	tx.QueryRow("SELECT count(*) FROM series").Scan(&n)
	return len(rowsOut), n, tx.Commit()
}
