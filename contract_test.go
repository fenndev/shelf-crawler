package shelfcrawler

import (
	"database/sql"
	"os"
	"regexp"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func openV2(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/v2.db")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for i := 0; i < 2; i++ { // idempotent
		if _, err := db.Exec(SchemaV2); err != nil {
			t.Fatalf("apply schema (pass %d): %v", i+1, err)
		}
	}
	return db
}

func TestSchemaVersion(t *testing.T) {
	db := openV2(t)
	var v string
	if err := db.QueryRow("SELECT v FROM meta WHERE k='schema_version'").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != SchemaVersion {
		t.Fatalf("schema.sql declares %q, SchemaVersion is %q", v, SchemaVersion)
	}
}

// Every table in schema.sql is described in docs/contract.md, so the two can't drift apart silently.
func TestContractDocumentsEveryTable(t *testing.T) {
	doc, err := os.ReadFile("docs/contract.md")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`CREATE (?:VIRTUAL )?TABLE IF NOT EXISTS (\w+)`)
	for _, m := range re.FindAllStringSubmatch(SchemaV2, -1) {
		if !strings.Contains(string(doc), "`"+m[1]+"`") {
			t.Errorf("table %s is not mentioned (as `%s`) in docs/contract.md", m[1], m[1])
		}
	}
	if !strings.Contains(string(doc), "`"+SchemaVersion+"`") {
		t.Errorf("docs/contract.md does not mention schema version `%s`", SchemaVersion)
	}
}

// The query patterns contract.md promises the web app must be index lookups, not table scans, at national scale.
func TestQueryPlans(t *testing.T) {
	db := openV2(t)
	cases := []struct{ name, sql, want string }{
		{"works at my libraries", `SELECT w.id FROM holding h JOIN work w ON w.id=h.work_id WHERE h.lib_id IN (1,2,3)`, "holding_lib"},
		{"available now at my libraries", `SELECT work_id FROM holding WHERE lib_id IN (1,2) AND (always = 1 OR avail > 0)`, "holding_now"},
		{"holdings of one work", `SELECT lib_id FROM holding WHERE work_id=1`, "PRIMARY KEY"},
		{"similar list", `SELECT neighbour_id FROM similar WHERE work_id=1 ORDER BY rank`, "PRIMARY KEY"},
		{"consortium members", `SELECT id FROM library WHERE parent_id=1`, "library_parent"},
		{"editions of a work", `SELECT rid FROM edition WHERE work_id=1`, "edition_work"},
		{"series page", `SELECT id FROM work WHERE series_id=1 ORDER BY series_pos`, "work_series_id"},
		{"author page", `SELECT id FROM work WHERE author_id=1`, "work_author_id"},
		{"other languages", `SELECT id FROM work WHERE family_id=1`, "work_family"},
		{"alias redirect", `SELECT work_id FROM work_alias WHERE old_id=1`, "PRIMARY KEY"},
	}
	for _, c := range cases {
		rows, err := db.Query("EXPLAIN QUERY PLAN " + c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			rows.Scan(&id, &parent, &notused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		p := strings.Join(plan, " | ")
		if !strings.Contains(p, c.want) {
			t.Errorf("%s: plan %q does not use %s", c.name, p, c.want)
		}
	}
}
