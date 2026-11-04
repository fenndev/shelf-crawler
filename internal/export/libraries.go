package export

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/text"
)

type lib struct {
	id                          int
	v1                          int // v1 library id, -1 when not indexed
	slug, key, name, norm, kind string
	site, home, state           string
	parent                      int // v2 id, 0 = none
	crawledAt, availAt          sql.NullString
	nWorks                      int
	indexed                     bool
	branchSlug                  string
}

var reSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

// Slug is the contract's slug for a library key: lower-cased, runs of other characters replaced by "-".
func Slug(key string) string {
	return strings.Trim(reSlugChars.ReplaceAllString(strings.ToLower(key), "-"), "-")
}

// libraries: every indexed library (v1 order, keeping its slug) then every directory entry (key order), with consortium
// parents found from the archived /libraries/<key> records: keys sharing a websiteId share a collection; the key whose
// accounts are exactly [-1] is the consortium itself, keys flagged as consortium with an Advantage account are its members.
func libraries(s *src, info, branches map[string]json.RawMessage, states, kinds map[string]string) ([]*lib, map[int]*lib) {
	var out []*lib
	byKey := map[string]*lib{}
	byV1 := map[int]*lib{}
	used := map[string]bool{}
	for _, l := range s.libs {
		x := &lib{v1: l.id, slug: l.slug, key: l.key, name: l.name, norm: text.NormKey(l.name), site: l.site, home: l.home,
			crawledAt: l.crawledAt, availAt: l.availAt}
		out = append(out, x)
		byKey[l.key] = x
		byV1[l.id] = x
		used[l.slug] = true
	}
	dirByKey := map[string]dirEntry{}
	for _, d := range s.dir {
		dirByKey[d.key] = d
		if x, ok := byKey[d.key]; ok {
			if x.home == "" {
				x.home = d.home
			}
			continue
		}
		x := &lib{v1: -1, key: d.key, name: d.name, norm: d.norm, home: d.home, site: d.key}
		if x.norm == "" {
			x.norm = text.NormKey(d.name)
		}
		out = append(out, x)
		byKey[d.key] = x
	}
	// libraries known only from an archived record (e.g. a member no longer crawled, without a directory download)
	var infoKeys []string
	for k := range info {
		if _, ok := byKey[k]; !ok {
			infoKeys = append(infoKeys, k)
		}
	}
	sort.Strings(infoKeys)
	for _, k := range infoKeys {
		var r overdrive.LibraryAccounts
		if json.Unmarshal(info[k], &r) != nil || r.Name == "" {
			continue
		}
		x := &lib{v1: -1, key: k, name: r.Name, norm: text.NormKey(r.Name), site: k}
		out = append(out, x)
		byKey[k] = x
	}
	// consortium members from the consortium's /branches list (they have no key of their own: key = "<consortium>#<branchId>")
	branchParent := map[*lib]string{}
	var roots []string
	for k := range branches {
		roots = append(roots, k)
	}
	sort.Strings(roots)
	for _, root := range roots {
		var r overdrive.LibraryAccounts
		if _, ok := byKey[root]; !ok || json.Unmarshal(info[root], &r) != nil || !r.IsConsortiumRoot() {
			continue // only a consortium's branches are member libraries; an ordinary library's are its buildings
		}
		list, err := overdrive.ParseBranches(branches[root])
		if err != nil {
			continue
		}
		for _, b := range list {
			k := fmt.Sprintf("%s#%d", root, b.ID)
			if _, ok := byKey[k]; ok || b.Name == "" {
				continue
			}
			x := &lib{v1: -1, key: k, name: b.Name, norm: text.NormKey(b.Name), home: b.URL, site: root, branchSlug: Slug(root + "-" + b.Name)}
			out = append(out, x)
			byKey[k] = x
			branchParent[x] = root
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.v1 >= 0) != (b.v1 >= 0) {
			return a.v1 >= 0
		}
		if a.v1 >= 0 {
			return a.v1 < b.v1
		}
		return a.key < b.key
	})
	for i, x := range out {
		x.id = i + 1
		if x.slug == "" {
			base := Slug(x.key)
			if x.branchSlug != "" {
				base = x.branchSlug
			}
			if base == "" {
				base = "library"
			}
			x.slug = base
			for n := 2; used[x.slug]; n++ {
				x.slug = fmt.Sprintf("%s-%d", base, n)
			}
			used[x.slug] = true
		}
		if x.site == "" {
			x.site = x.key
		}
		x.state = states[x.key]
		x.kind = "unknown"
		if k := kinds[x.key]; k != "" {
			x.kind = k
		}
	}

	for x, root := range branchParent {
		p := byKey[root]
		x.parent = p.id
		p.kind = "consortium"
	}
	// consortia
	type acct struct {
		site       string
		consortium bool
		accounts   []int
		known      bool
	}
	get := func(key string) acct {
		var a acct
		if raw, ok := info[key]; ok {
			var r overdrive.LibraryAccounts
			if json.Unmarshal(raw, &r) == nil {
				a.site, a.consortium, a.accounts, a.known = fmt.Sprint(r.WebsiteID), r.IsConsortium, r.Accounts, true
				if r.WebsiteID == nil {
					a.site = ""
				}
			}
		}
		if d, ok := dirByKey[key]; ok {
			if a.site == "" && d.websiteID.Valid {
				a.site = d.websiteID.String
			}
			a.consortium = a.consortium || d.consortium
		}
		return a
	}
	groups := map[string][]*lib{}
	accts := map[*lib]acct{}
	for _, x := range out {
		a := get(x.key)
		accts[x] = a
		if a.site != "" {
			groups[a.site] = append(groups[a.site], x)
		}
	}
	for _, g := range groups {
		if len(g) < 2 {
			continue
		}
		var parent *lib
		for _, x := range g {
			a := accts[x]
			if a.known && a.consortium && len(a.accounts) == 1 && a.accounts[0] == -1 {
				if parent == nil || (x.v1 >= 0 && parent.v1 < 0) || ((x.v1 >= 0) == (parent.v1 >= 0) && len(x.key) < len(parent.key)) {
					parent = x
				}
			}
		}
		if parent == nil {
			continue
		}
		parent.kind = "consortium"
		for _, x := range g {
			if x != parent && accts[x].consortium {
				x.parent = parent.id
			}
		}
	}
	return out, byV1
}
