package index

import (
	"database/sql"
	"encoding/json"
	"os"
	"sort"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/text"
)

// SaveDirectory writes the directory to dir.json and the library_directory table.
func SaveDirectory(db *sql.DB, path string, entries []overdrive.DirEntry) error {
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return err
	}
	return loadDirectory(db, entries)
}

// LoadDirectoryFile fills library_directory from a saved directory.json (no network). Missing file: nothing to do.
func LoadDirectoryFile(db *sql.DB, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var entries []overdrive.DirEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return err
	}
	return loadDirectory(db, entries)
}

func loadDirectory(db *sql.DB, entries []overdrive.DirEntry) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	tx.Exec("DELETE FROM library_directory")
	for _, e := range entries {
		if _, err := tx.Exec("INSERT OR REPLACE INTO library_directory VALUES(?,?,?,?,?,?,?)", e.Key, e.Name, nullStr(e.Fulfillment),
			e.WebsiteID, b2i(e.Consortium), nullStr(e.Home), e.Norm); err != nil {
			tx.Rollback()
			return err
		}
	}
	tx.Exec("INSERT OR REPLACE INTO meta(k,v) VALUES('directory_updated', datetime('now'))")
	return tx.Commit()
}

var abbr = map[string]string{"pl": "public library", "lib": "library", "libs": "libraries", "co": "county", "dist": "district",
	"reg": "regional", "univ": "university", "st": "saint"}
var stop = map[string]bool{"the": true, "of": true, "and": true, "library": true, "libraries": true, "public": true, "system": true, "county": true}

func dirTokens(s string) []string {
	var out []string
	for _, t := range text.Fields(text.NormKey(s)) {
		if a, ok := abbr[t]; ok {
			out = append(out, strings.Fields(a)...)
		} else {
			out = append(out, t)
		}
	}
	return out
}

func trigrams(s string) map[string]bool {
	s = "  " + s + " "
	r := []rune(s)
	out := map[string]bool{}
	for i := 0; i+3 <= len(r); i++ {
		out[string(r[i:i+3])] = true
	}
	return out
}

// Candidate is a directory match for a name search.
type Candidate struct {
	Score      float64
	Key, Name  string
	Consortium bool
	Home       string
}

// FindLibraries ranks directory entries against a name ("sno isle", "multnomah").
func FindLibraries(db *sql.DB, query string, limit int) ([]Candidate, error) {
	q := dirTokens(query)
	if len(q) == 0 {
		return nil, nil
	}
	qn, qkey := strings.Join(q, " "), strings.ToLower(text.Strip(query))
	qt := trigrams(qn)
	var distinct []string
	for _, t := range q {
		if !stop[t] {
			distinct = append(distinct, t)
		}
	}
	if len(distinct) == 0 {
		distinct = q
	}
	rows, err := db.Query("SELECT key, name, coalesce(consortium,0), coalesce(home,''), norm FROM library_directory")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var res []Candidate
	for rows.Next() {
		var c Candidate
		var cons int
		var nrm string
		rows.Scan(&c.Key, &c.Name, &cons, &c.Home, &nrm)
		c.Consortium = cons != 0
		nt := strings.Fields(nrm)
		if c.Key == qkey {
			c.Score = 10
		} else {
			hit := 0.0
			for _, t := range distinct {
				switch {
				case contains(nt, t):
					hit += 1
				case anyPrefix(nt, t):
					hit += 0.8
				case len(t) > 4 && anyPrefix(nt, t[:4]):
					hit += 0.3
				}
			}
			cov := hit / float64(len(distinct))
			if cov < 0.3 && !strings.Contains(nrm, qn) {
				continue
			}
			n3 := trigrams(nrm)
			inter := 0
			for g := range qt {
				if n3[g] {
					inter++
				}
			}
			jac := float64(inter) / float64(len(qt)+len(n3)-inter)
			c.Score = 2*cov + 1.5*jac - 0.002*float64(len(nt))
			if strings.Contains(nrm, qn) {
				c.Score++
			}
			if strings.HasPrefix(nrm, qn) {
				c.Score += 0.3
			}
		}
		res = append(res, c)
	}
	sort.SliceStable(res, func(i, j int) bool {
		if res[i].Score != res[j].Score {
			return res[i].Score > res[j].Score
		}
		return len(res[i].Name) < len(res[j].Name)
	})
	if len(res) > limit {
		res = res[:limit]
	}
	return res, rows.Err()
}

func contains(s []string, x string) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}

func anyPrefix(s []string, p string) bool {
	for _, v := range s {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	return false
}
