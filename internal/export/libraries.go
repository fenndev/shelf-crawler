package export

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/overdrive"
	"github.com/fenndev/shelf-crawler/internal/registry"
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
	city, zip                   string
	lat, lon                    *float64
	inRegistry                  bool
}

func (x *lib) locate(e registry.Entry) {
	x.inRegistry = true
	x.city, x.zip, x.state = e.Str(e.City), e.Str(e.Zip), e.Str(e.State)
	x.lat, x.lon = e.Lat, e.Lon
	if x.kind == "" || x.kind == "unknown" {
		x.kind = e.Kind()
	}
	if x.home == "" {
		x.home = e.Str(e.Website)
	}
}

var reSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

// Slug is the contract's slug for a library key: lower-cased, runs of other characters replaced by "-".
func Slug(key string) string {
	return strings.Trim(reSlugChars.ReplaceAllString(strings.ToLower(key), "-"), "-")
}

// libraries: every indexed library (v1 order, keeping its slug) then every directory entry (key order), with consortium
// parents found from the archived /libraries/<key> records: keys sharing a websiteId share a collection; the key whose
// accounts are exactly [-1] is the consortium itself, keys flagged as consortium with an Advantage account are its members.
// slugKey: what a library's recorded slug is filed under. Its key, except for consortium members found only in the registry,
// whose key carries the registry row number (not stable across registry versions): those are filed by consortium and name.
func slugKey(x *lib) string {
	if i := strings.Index(x.key, "#r"); i > 0 {
		return x.key[:i] + "#name:" + x.norm
	}
	return x.key
}

// libraries ... saved: slugs recorded by earlier builds (slugKey -> slug); a library keeps its recorded slug, and no other
// library is given one that was recorded, even after its library left the list.
func libraries(s *src, info, branches map[string]json.RawMessage, reg []registry.Entry, states, kinds, saved map[string]string) ([]*lib, map[int]*lib) {
	var out []*lib
	byKey := map[string]*lib{}
	byV1 := map[int]*lib{}
	used := map[string]bool{}
	for _, sl := range saved {
		used[sl] = true
	}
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
	// the national registry: locations and types for libraries with their own collection, and rows for consortium members
	// (matched by name to the consortium's branch rows, else added). With a registry, the library list is the US: directory
	// entries it does not know (other countries, sites not live) are left out.
	if len(reg) > 0 {
		for _, e := range reg {
			if !e.Own() {
				continue
			}
			x, ok := byKey[e.Key]
			if !ok {
				x = &lib{v1: -1, key: e.Key, name: registry.CleanName(e.Name), site: e.Key}
				x.norm = text.NormKey(x.name)
				out = append(out, x)
				byKey[e.Key] = x
			}
			x.locate(e)
		}
		byNorm := map[string]*lib{}
		for x, root := range branchParent {
			byNorm[root+"|"+text.NormKey(x.name)] = x
		}
		for i, e := range reg {
			if !e.Member() {
				continue
			}
			if _, ok := byKey[e.Key]; !ok {
				continue // its consortium is not a known OverDrive site
			}
			name := registry.CleanName(e.Name)
			x, ok := byNorm[e.Key+"|"+text.NormKey(name)]
			if !ok {
				id := fmt.Sprintf("r%d", i)
				if e.HooplaID != nil {
					id = fmt.Sprintf("h%d", *e.HooplaID)
				}
				k := e.Key + "#" + id
				x = &lib{v1: -1, key: k, name: name, norm: text.NormKey(name), site: e.Key, branchSlug: Slug(e.Key + "-" + name)}
				out = append(out, x)
				byKey[k] = x
				branchParent[x] = e.Key
				byNorm[e.Key+"|"+x.norm] = x
			}
			x.locate(e)
		}
		kept := out[:0]
		for _, x := range out {
			_, branch := branchParent[x]
			if x.v1 >= 0 || x.inRegistry || (branch && byKey[branchParent[x]].inRegistry) {
				kept = append(kept, x)
			} else {
				delete(byKey, x.key)
			}
		}
		out = kept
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
		if sl, ok := saved[slugKey(x)]; ok && x.slug == "" {
			x.slug = sl
		}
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
		if x.state == "" {
			x.state = states[x.key]
		}
		if k := kinds[x.key]; k != "" && (x.kind == "" || x.kind == "unknown") {
			x.kind = k
		}
		if x.kind == "" {
			x.kind = "unknown"
		}
	}

	for x, root := range branchParent {
		p := byKey[root]
		if p == nil {
			continue // left out with its consortium
		}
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
