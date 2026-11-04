package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/fenndev/shelf-crawler/internal/archive"
	"github.com/fenndev/shelf-crawler/internal/index"
	"github.com/fenndev/shelf-crawler/internal/overdrive"
)

// Consortia: a consortium's shared collection is crawled once, under its own key (e.g. `anytime`); a member library (e.g.
// `anytime-puyallup`) shows that whole collection plus any Advantage titles bought for its own patrons. So a member is only
// worth crawling when its catalogue is bigger than the consortium's. `consortia` compares the two ebook counts (one request
// per library), records every comparison in the archive (table member_check), and with apply crawls members that have
// titles of their own and stops crawling members that no longer do. `run` repeats it every MEMBER_CHECK_DAYS (default 7).

// accounts: the library's /libraries/<key> record, fetched once ever and kept in the archive.
func (e *env) accounts(key string) (overdrive.LibraryAccounts, bool) {
	var a overdrive.LibraryAccounts
	e.libraryInfo(key)
	var b []byte
	if e.a.DB.QueryRow("SELECT body FROM library_info WHERE key=?", key).Scan(&b) != nil {
		return a, false
	}
	return a, json.Unmarshal(archive.Unpack(b), &a) == nil
}

// ensureDirectory loads Libby's library directory (downloading it once, ~550 requests, when there is none).
func (e *env) ensureDirectory() error {
	var n int
	e.db.QueryRow("SELECT count(*) FROM library_directory").Scan(&n)
	if n > 0 {
		return nil
	}
	if err := index.LoadDirectoryFile(e.db, e.cfg.directory); err != nil {
		return err
	}
	if e.db.QueryRow("SELECT count(*) FROM library_directory").Scan(&n); n > 0 {
		return nil
	}
	logger.Print("library directory empty - downloading (one-time, ~550 requests)...")
	entries, err := overdrive.Directory(e.ctx, e.od, nil)
	if err != nil {
		return err
	}
	return index.SaveDirectory(e.db, e.cfg.directory, entries)
}

type dirLib struct{ key, name, home string }

// sameSite: directory entries sharing a websiteId (the libraries of one consortium), excluding key itself.
func (e *env) sameSite(site, key string) ([]dirLib, error) {
	rows, err := e.db.Query("SELECT key, coalesce(name,''), coalesce(home,'') FROM library_directory WHERE CAST(website_id AS TEXT)=? AND key!=? ORDER BY key", site, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dirLib
	for rows.Next() {
		var d dirLib
		rows.Scan(&d.key, &d.name, &d.home)
		out = append(out, d)
	}
	return out, rows.Err()
}

// memberKeys: every key Shelf knows for a member of this consortium: directory entries and archived library records that
// share its websiteId, and indexed libraries. OverDrive publishes no list of member keys (the /branches list has names, not
// keys), so a member's own key ("anytime-puyallup") is known only once someone adds it or the directory lists it.
func (e *env) memberKeys(site, root string) ([]dirLib, error) {
	out, err := e.sameSite(site, root)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{root: true}
	for _, d := range out {
		seen[d.key] = true
	}
	info, err := e.a.LibraryInfo()
	if err != nil {
		return nil, err
	}
	for k, raw := range info {
		var a overdrive.LibraryAccounts
		if !seen[k] && json.Unmarshal(raw, &a) == nil && a.Site() == site {
			out = append(out, dirLib{key: k, name: a.Name})
			seen[k] = true
		}
	}
	return out, nil
}

// checkBranches fetches a consortium's member libraries, logs who joined or left since the last check, and archives the list
// (the v2 index gives each member a library row under its consortium).
func (e *env) checkBranches(root, name string) {
	raw, now, err := overdrive.Branches(e.ctx, e.od, root)
	if err != nil {
		logger.Printf("consortia: %s branches: %v", root, err)
		return
	}
	old := map[int]string{}
	if prev, err := e.a.Branches(); err == nil {
		if b, ok := prev[root]; ok {
			list, _ := overdrive.ParseBranches(b)
			for _, x := range list {
				old[x.ID] = x.Name
			}
		}
	}
	cur := map[int]bool{}
	for _, x := range now {
		cur[x.ID] = true
		if _, ok := old[x.ID]; !ok && len(old) > 0 {
			logger.Printf("consortia: %s joined %s", x.Name, name)
		}
	}
	for id, n := range old {
		if !cur[id] {
			logger.Printf("consortia: %s left %s", n, name)
		}
	}
	logger.Printf("consortia: %s (%s) has %d member libraries", name, root, len(now))
	e.a.PutBranches(root, raw)
}

// consortiumOf: the key of the consortium a member belongs to ("" when key is not a member, or none is found).
func (e *env) consortiumOf(key string) (string, error) {
	a, ok := e.accounts(key)
	if !ok || a.IsConsortiumRoot() || !a.IsConsortium || a.Site() == "" {
		return "", nil
	}
	if err := e.ensureDirectory(); err != nil {
		return "", err
	}
	sibs, err := e.memberKeys(a.Site(), key)
	if err != nil {
		return "", err
	}
	root := ""
	for _, s := range sibs { // the shared collection's key; prefer the shortest ("anytime" over "anytime-visitor")
		if r, ok := e.accounts(s.key); ok && r.IsConsortiumRoot() && (root == "" || len(s.key) < len(root)) {
			root = s.key
		}
	}
	return root, nil
}

// checkMember compares a member's ebook count with its consortium's and records it.
func (e *env) checkMember(member, parent string, parentEbooks int) (archive.MemberCheck, error) {
	n, err := overdrive.EbookCount(e.ctx, e.od, member)
	if err != nil {
		return archive.MemberCheck{}, err
	}
	m := archive.MemberCheck{Key: member, Parent: parent, At: archive.Now(), Ebooks: n, ParentEbooks: parentEbooks}
	return m, e.a.PutMemberCheck(m)
}

func (e *env) indexedID(key string) (int, bool) {
	var id int
	err := e.db.QueryRow("SELECT id FROM library WHERE key=?", key).Scan(&id)
	return id, err == nil
}

// consortia checks every member of every consortium Shelf indexes (or that an indexed member belongs to).
func (e *env) consortia(apply bool) error {
	libs, err := index.Libraries(e.db, "")
	if err != nil {
		return err
	}
	if err := e.ensureDirectory(); err != nil {
		return err
	}
	roots := map[string]bool{}
	var order []string
	for _, l := range libs {
		a, ok := e.accounts(l.Key)
		if !ok {
			continue
		}
		root := ""
		if a.IsConsortiumRoot() {
			root = l.Key
		} else if root, err = e.consortiumOf(l.Key); err != nil {
			return err
		}
		if root != "" && !roots[root] {
			roots[root] = true
			order = append(order, root)
		}
	}
	if len(order) == 0 {
		logger.Print("consortia: no indexed library belongs to a consortium")
		return nil
	}
	fmt.Printf("%-26s %-26s %9s %9s %7s  %s\n", "member", "consortium", "ebooks", "shared", "extra", "action")
	for _, root := range order {
		ra, _ := e.accounts(root)
		if _, ok := e.indexedID(root); !ok {
			if !apply {
				fmt.Printf("%-26s %-26s %9s %9s %7s  %s\n", root, "", "", "", "", "consortium not indexed: run with --apply to add it")
				continue
			}
			logger.Printf("consortia: adding the shared collection %s (%s)", root, ra.Name)
			if err := e.add(lib{key: root, name: ra.Name, consortium: true}); err != nil {
				return err
			}
		}
		pn, err := overdrive.EbookCount(e.ctx, e.od, root)
		if err != nil {
			return err
		}
		e.checkBranches(root, ra.Name)
		members, err := e.memberKeys(ra.Site(), root)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			fmt.Printf("%-26s %-26s %9s %9d %7s  %s\n", "(no member keys known)", root, "", pn, "", "members borrow the shared collection")
		}
		for _, m := range members {
			if a, ok := e.accounts(m.key); ok && a.IsConsortiumRoot() {
				continue // another key for the shared collection itself
			}
			c, err := e.checkMember(m.key, root, pn)
			if err != nil {
				logger.Printf("consortia: %s: %v", m.key, err)
				continue
			}
			id, indexed := e.indexedID(m.key)
			action := "shares the collection (not crawled)"
			switch {
			case c.Extra() > 0 && indexed:
				action = "own titles: crawled"
			case c.Extra() > 0:
				action = "own titles: crawl it"
				if apply {
					action = "own titles: crawling"
				}
			case indexed:
				action = "no own titles: stop crawling it"
				if apply {
					action = "no own titles: removed from crawling"
				}
			}
			fmt.Printf("%-26s %-26s %9d %9d %7d  %s\n", m.key, root, c.Ebooks, c.ParentEbooks, c.Extra(), action)
			if !apply {
				continue
			}
			if c.Extra() > 0 && !indexed {
				if err := e.add(lib{key: m.key, name: m.name, home: m.home, consortium: true}); err != nil {
					logger.Printf("consortia: %s: %v", m.key, err)
				}
			} else if c.Extra() <= 0 && indexed {
				if err := e.remove(id); err != nil {
					logger.Printf("consortia: %s: %v", m.key, err)
				}
			}
			if e.ctx.Err() != nil {
				return e.ctx.Err()
			}
		}
	}
	return nil
}

// memberCheckDue: every MEMBER_CHECK_DAYS days (default 7).
func (e *env) memberCheckDue() bool {
	days, _ := strconv.Atoi(getenv("MEMBER_CHECK_DAYS", "7"))
	if days <= 0 {
		days = 7
	}
	t, err := time.Parse("2006-01-02T15:04:05Z", e.a.LastMemberCheckAt())
	return err != nil || time.Since(t) >= time.Duration(days)*24*time.Hour
}

// memberGate: before crawling a library that turns out to be a consortium member, make sure the consortium itself is
// indexed, and crawl the member only when it has titles of its own. Returns true when the member needs no crawl.
func (e *env) memberGate(l lib) (bool, error) {
	root, err := e.consortiumOf(l.key)
	if err != nil || root == "" || root == l.key {
		return false, err
	}
	if _, ok := e.indexedID(root); !ok {
		ra, _ := e.accounts(root)
		logger.Printf("%s is a member of %s (%s): adding the shared collection first", l.key, root, ra.Name)
		if err := e.add(lib{key: root, name: ra.Name, consortium: true}); err != nil {
			return false, err
		}
	}
	pn, err := overdrive.EbookCount(e.ctx, e.od, root)
	if err != nil {
		return false, err
	}
	c, err := e.checkMember(l.key, root, pn)
	if err != nil {
		return false, err
	}
	if c.Extra() <= 0 {
		logger.Printf("%s shows %d ebooks, the same collection as %s (%d): not crawled separately; `consortia` re-checks it weekly",
			l.key, c.Ebooks, root, c.ParentEbooks)
		return true, nil
	}
	logger.Printf("%s has %d titles beyond %s's shared collection: crawling it", l.key, c.Extra(), root)
	return false, nil
}
