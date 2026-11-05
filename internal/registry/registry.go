// Package registry reads the national library list: every US library on OverDrive/Libby (and Hoopla), with its type and
// location. Generated outside this repository (see its "sources" and "notes"); imported once with `shelf-crawler registry`
// and kept in the archive. Only OverDrive entries matter to the crawler: those with their own collection (overdrive_key is
// their own site) are crawl candidates; members of a consortium (overdrive_via_consortium) borrow its collection.
package registry

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Entry is one library.
type Entry struct {
	Name          string   `json:"name"`
	Address       *string  `json:"address"`
	City          *string  `json:"city"`
	State         *string  `json:"state"`
	Zip           *string  `json:"zip"`
	Lat           *float64 `json:"latitude"`
	Lon           *float64 `json:"longitude"`
	Type          string   `json:"type"` // public | consortium | academic | school | other
	OverDrive     bool     `json:"overdrive_libby"`
	Key           string   `json:"overdrive_key"`
	ViaConsortium string   `json:"overdrive_via_consortium"`
	Hoopla        bool     `json:"hoopla"`
	HooplaID      *int     `json:"hoopla_library_id"`
	Website       *string  `json:"website"`
	WebsiteID     *int     `json:"overdrive_website_id"`
}

// Own: the entry is an OverDrive site with its own collection (not a member borrowing a consortium's).
func (e Entry) Own() bool { return e.OverDrive && e.Key != "" && e.ViaConsortium == "" }

// Member: the entry borrows the collection of the consortium site e.Key.
func (e Entry) Member() bool { return e.OverDrive && e.Key != "" && e.ViaConsortium != "" }

// Kind maps the registry type onto the contract's library.kind.
func (e Entry) Kind() string {
	switch e.Type {
	case "public", "consortium", "academic", "school":
		return e.Type
	case "other":
		return "special"
	}
	return "unknown"
}

func (e Entry) Str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

var reStateSuffix = regexp.MustCompile(`\s*\([A-Z]{2}\)$`)

// CleanName drops the registry's disambiguating " (WA)" suffix.
func CleanName(n string) string { return reStateSuffix.ReplaceAllString(strings.TrimSpace(n), "") }

// Parse reads the registry file.
func Parse(b []byte) ([]Entry, error) {
	var f struct {
		Libraries []Entry `json:"libraries"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	if len(f.Libraries) == 0 {
		return nil, fmt.Errorf("no libraries in the registry file")
	}
	out := f.Libraries[:0]
	for _, e := range f.Libraries {
		if !IsTestSite(e) {
			out = append(out, e)
		}
	}
	return out, nil
}

var reTestName = regexp.MustCompile(`(?i)\btesting\b|\bdemo\b`)

// IsTestSite: OverDrive's own test and demo sites and vendors' testing accounts ("QA Integration Site", "OverDrive
// Corporate Demo", "OCLC TESTING ACCOUNT", ...), which the registry lists like libraries. They are never crawled or offered
// to visitors. ("Training" is not a marker: training centres are real institutions.)
func IsTestSite(e Entry) bool { return e.Key == "qa" || reTestName.MatchString(e.Name) }
