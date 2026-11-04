package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/text"
)

// Details fills the length / reading-level columns from the archive first:
//
//	reading level  OverDrive `levels` in the raw bulk item -> book.grade / lexile / interest. Titles archived before raw responses
//	               were kept (imported enrich.jsonl) are fetched once more, 200 per request; never again after that.
//	page count     Open Library search by ISBN (40 ISBNs per request, 1 request/s), work-level number_of_pages_median.
//	               Every ISBN asked is archived, found or not, with a few more fields (first published, ratings, subjects).
//
// offline (rebuild) only reads the archive; od may be nil then.
func Details(ctx context.Context, db *sql.DB, a *archive.Archive, od *overdrive.Client, offline bool, logger *log.Logger) error {
	if !offline {
		if err := importIndexPages(db, a, logger); err != nil {
			return err
		}
	}
	n1, err := levels(ctx, db, a, od, offline, logger)
	if err != nil {
		return err
	}
	n2, err := pages(ctx, db, a, offline, logger)
	if err != nil {
		return err
	}
	if err := SetVersion(db); err != nil {
		return err
	}
	logger.Printf("details: reading levels for %d books, page counts for %d books", n1, n2)
	return nil
}

func levels(ctx context.Context, db *sql.DB, a *archive.Archive, od *overdrive.Client, offline bool, logger *log.Logger) (int, error) {
	type row struct {
		id  int
		tid string
	}
	var todo []row
	rows, err := db.Query("SELECT id, tid FROM book WHERE grade IS NULL AND tid IS NOT NULL")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var r row
		rows.Scan(&r.id, &r.tid)
		todo = append(todo, r)
	}
	rows.Close()
	if len(todo) == 0 {
		return 0, nil
	}
	if !offline {
		raw, err := a.RawTitleIDs()
		if err != nil {
			return 0, err
		}
		var need []string
		for _, r := range todo {
			if !raw[r.tid] {
				need = append(need, r.tid)
			}
		}
		if len(need) > 0 {
			logger.Printf("levels: fetching %d titles once (archive had no raw response)", len(need))
			for i := 0; i < len(need); i += 200 {
				chunk := need[i:min(i+200, len(need))]
				items, err := overdrive.Bulk(ctx, od, chunk)
				if err != nil {
					return 0, err
				}
				if err := a.PutTitles(items, chunk); err != nil {
					return 0, err
				}
			}
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	for _, r := range todo {
		raw := a.RawTitle(r.tid)
		var g any
		var lex, interest any
		switch {
		case raw != nil:
			lv, _ := overdrive.RawLevels(raw)
			gr, lx, in := text.ParseLevels(lv)
			g, lex, interest = gr, lx, in
		case !offline:
			g = -1.0 // OverDrive has no such title any more: nothing to find
		default:
			continue // offline and never fetched: leave NULL for the next online run
		}
		if _, err := tx.Exec("UPDATE book SET grade=?, lexile=?, interest=? WHERE id=?", g, lex, interest, r.id); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	return len(todo), tx.Commit()
}

const (
	olSearch = "https://openlibrary.org/search.json"
	olFields = "key,isbn,number_of_pages_median,first_publish_year,edition_count,ratings_average,ratings_count,want_to_read_count,subject,language"
)

func docPages(doc json.RawMessage) int {
	var d struct {
		P *int `json:"number_of_pages_median"`
	}
	if doc == nil || json.Unmarshal(doc, &d) != nil || d.P == nil || *d.P < 10 || *d.P > 5000 {
		return 0
	}
	return *d.P
}

func pages(ctx context.Context, db *sql.DB, a *archive.Archive, offline bool, logger *log.Logger) (int, error) {
	if _, err := db.Exec("UPDATE book SET pages=0 WHERE pages IS NULL AND id NOT IN (SELECT book_id FROM isbn)"); err != nil {
		return 0, err
	}
	type row struct {
		id    int
		isbns []string
	}
	var todo []row
	rows, err := db.Query("SELECT book_id, group_concat(isbn) FROM isbn WHERE book_id IN (SELECT id FROM book WHERE pages IS NULL) GROUP BY book_id")
	if err != nil {
		return 0, err
	}
	all := map[string]bool{}
	for rows.Next() {
		var r row
		var s string
		rows.Scan(&r.id, &s)
		r.isbns = strings.Split(s, ",")
		if len(r.isbns) > 2 {
			r.isbns = r.isbns[:2]
		}
		for _, i := range r.isbns {
			all[i] = true
		}
		todo = append(todo, r)
	}
	rows.Close()
	if len(todo) == 0 {
		return 0, nil
	}
	list := make([]string, 0, len(all))
	for i := range all {
		list = append(list, i)
	}
	known, err := a.OLKnown(list)
	if err != nil {
		return 0, err
	}
	best := func(isbns []string) int {
		p := 0
		for _, i := range isbns {
			p = max(p, docPages(known[i]))
		}
		return p
	}
	var ask []row
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	for _, r := range todo {
		have := true
		for _, i := range r.isbns {
			if _, ok := known[i]; !ok {
				have = false
			}
		}
		if have {
			tx.Exec("UPDATE book SET pages=? WHERE id=?", best(r.isbns), r.id)
		} else {
			ask = append(ask, r)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if offline || len(ask) == 0 {
		return len(todo), nil
	}
	logger.Printf("pages: %d from the archive, asking Open Library about %d books", len(todo)-len(ask), len(ask))
	hc := &http.Client{Timeout: 90 * time.Second}
	flush := func(batch []row) error {
		var isbns []string
		for _, r := range batch {
			for _, i := range r.isbns {
				if _, ok := known[i]; !ok {
					isbns = append(isbns, i)
				}
			}
		}
		q := make([]string, len(isbns))
		for k, i := range isbns {
			q[k] = "isbn:" + i
		}
		u := olSearch + "?" + url.Values{"q": {strings.Join(q, " OR ")}, "fields": {olFields}, "limit": {"100"}}.Encode()
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		req.Header.Set("User-Agent", overdrive.UA)
		resp, err := hc.Do(req)
		if err != nil {
			logger.Printf("open library: %v", err)
			time.Sleep(5 * time.Second)
			return ctx.Err() // left unasked: retried next run
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			logger.Printf("open library HTTP %d", resp.StatusCode)
			if resp.StatusCode == 429 {
				time.Sleep(30 * time.Second)
			} else {
				time.Sleep(5 * time.Second)
			}
			return ctx.Err()
		}
		var res struct {
			Docs []map[string]json.RawMessage `json:"docs"`
		}
		if json.Unmarshal(body, &res) != nil {
			return nil
		}
		want := map[string]bool{}
		for _, i := range isbns {
			want[i] = true
		}
		docs := map[string]json.RawMessage{}
		for _, d := range res.Docs {
			var listed []string
			json.Unmarshal(d["isbn"], &listed)
			delete(d, "isbn")
			if s, ok := d["subject"]; ok {
				var subj []any
				if json.Unmarshal(s, &subj) == nil && len(subj) > 30 {
					d["subject"], _ = json.Marshal(subj[:30])
				}
			}
			slim, _ := json.Marshal(d)
			for _, i := range listed {
				if want[i] {
					docs[i] = slim
				}
			}
		}
		if err := a.PutOL(docs, isbns); err != nil {
			return err
		}
		for _, i := range isbns {
			known[i] = docs[i]
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, r := range batch {
			tx.Exec("UPDATE book SET pages=? WHERE id=?", best(r.isbns), r.id)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		time.Sleep(time.Second)
		return ctx.Err()
	}
	var batch []row
	count := 0
	for n, r := range ask {
		k := 0
		for _, i := range r.isbns {
			if _, ok := known[i]; !ok {
				k++
			}
		}
		if count+k > 40 && len(batch) > 0 {
			if err := flush(batch); err != nil {
				return 0, err
			}
			batch, count = nil, 0
		}
		batch = append(batch, r)
		count += k
		if (n+1)%5000 == 0 {
			logger.Printf("pages %d/%d", n+1, len(ask))
		}
	}
	if len(batch) > 0 {
		if err := flush(batch); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// importIndexPages: one-time, page counts looked up before the archive existed live only in books.db. Archive them per ISBN
// (found or not) so a rebuild keeps them and they are never requested again.
func importIndexPages(db *sql.DB, a *archive.Archive, logger *log.Logger) error {
	if a.Flag("pages_imported") {
		return nil
	}
	rows, err := db.Query("SELECT b.pages, group_concat(i.isbn) FROM book b JOIN isbn i ON i.book_id=b.id WHERE b.pages IS NOT NULL GROUP BY b.id")
	if err != nil {
		return err
	}
	type row struct {
		p     int
		isbns []string
	}
	var todo []row
	var all []string
	for rows.Next() {
		var r row
		var s string
		rows.Scan(&r.p, &s)
		r.isbns = strings.Split(s, ",")
		all = append(all, r.isbns...)
		todo = append(todo, r)
	}
	rows.Close()
	known, err := a.OLKnown(all)
	if err != nil {
		return err
	}
	docs := map[string]json.RawMessage{}
	var asked []string
	for _, r := range todo {
		isbns := r.isbns
		if len(isbns) > 2 {
			isbns = isbns[:2]
		}
		for _, i := range isbns {
			if _, ok := known[i]; ok {
				continue
			}
			asked = append(asked, i)
			if r.p > 0 {
				docs[i] = json.RawMessage(fmt.Sprintf(`{"number_of_pages_median":%d,"imported":"books.db"}`, r.p))
			}
		}
	}
	if err := a.PutOL(docs, asked); err != nil {
		return err
	}
	if len(asked) > 0 {
		logger.Printf("archive: imported %d page counts (%d ISBNs looked up before) from books.db", len(docs), len(asked))
	}
	return a.SetFlag("pages_imported", fmt.Sprintf("%d isbns", len(asked)))
}
