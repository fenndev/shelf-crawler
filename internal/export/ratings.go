package export

import (
	"encoding/json"

	"github.com/fenndev/shelf-crawler/internal/archive"
)

// rating is what Open Library says about a work (contract section 6, schema 2.2). Fields are nil when it has nothing.
type rating struct {
	key       any
	avg, n    any
	want      any
	countSort int
}

// ratingsFor reads the archived Open Library answers (one per ISBN, fetched for page counts) and returns, per work, the
// answer with the most ratings among the work's ISBNs. No network.
func ratingsFor(a *archive.Archive, s *src) func(*work) rating {
	byISBN := map[string]rating{}
	rows, err := a.DB.Query("SELECT isbn, body FROM ol WHERE body IS NOT NULL")
	if err == nil {
		for rows.Next() {
			var isbn string
			var b []byte
			rows.Scan(&isbn, &b)
			var d struct {
				Key  string   `json:"key"`
				Avg  *float64 `json:"ratings_average"`
				N    *int     `json:"ratings_count"`
				Want *int     `json:"want_to_read_count"`
			}
			if json.Unmarshal(archive.Unpack(b), &d) != nil || d.Key == "" {
				continue
			}
			r := rating{key: d.Key}
			if d.Avg != nil && d.N != nil && *d.N > 0 {
				r.avg, r.n, r.countSort = float64(int(*d.Avg*100+0.5))/100, *d.N, *d.N
			}
			if d.Want != nil {
				r.want = *d.Want
			}
			byISBN[isbn] = r
		}
		rows.Close()
	}
	isbnsOf := map[int][]string{}
	for _, x := range s.isbns {
		b := int(x[1].(int64))
		isbnsOf[b] = append(isbnsOf[b], x[0].(string))
	}
	return func(w *work) rating {
		best, found := rating{}, false
		for _, b := range w.books {
			for _, i := range isbnsOf[b.id] {
				r, ok := byISBN[i]
				if ok && (!found || r.countSort > best.countSort) {
					best, found = r, true
				}
			}
		}
		return best
	}
}
