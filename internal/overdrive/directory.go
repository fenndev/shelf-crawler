package overdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/fenndev/shelf-crawler/internal/text"
)

// DirEntry is one library in Libby's directory. JSON form is the [key, name, fulfillment, websiteId, consortium, home, norm]
// list the old directory.json used, so existing files load.
type DirEntry struct {
	Key, Name, Fulfillment string
	WebsiteID              any
	Consortium             bool
	Home, Norm             string
}

func (d DirEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{d.Key, d.Name, nilIfEmpty(d.Fulfillment), d.WebsiteID, b2i(d.Consortium), nilIfEmpty(d.Home), d.Norm})
}

func (d *DirEntry) UnmarshalJSON(b []byte) error {
	var a []any
	if err := json.Unmarshal(b, &a); err != nil || len(a) < 7 {
		return errors.New("bad directory row")
	}
	s := func(v any) string { x, _ := v.(string); return x }
	d.Key, d.Name, d.Fulfillment, d.WebsiteID, d.Home, d.Norm = s(a[0]), s(a[1]), s(a[2]), a[3], s(a[5]), s(a[6])
	switch c := a[4].(type) {
	case float64:
		d.Consortium = c != 0
	case bool:
		d.Consortium = c
	}
	return nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

type dirItem struct {
	ID            string `json:"id"`
	PreferredKey  string `json:"preferredKey"`
	Name          string `json:"name"`
	FulfillmentID string `json:"fulfillmentId"`
	WebsiteID     any    `json:"websiteId"`
	IsConsortium  bool   `json:"isConsortium"`
	Links         struct {
		LibraryHome struct {
			Href string `json:"href"`
		} `json:"libraryHome"`
	} `json:"links"`
}

// Directory downloads Libby's whole library directory (~550 pages of 24).
func Directory(ctx context.Context, c *Client, progress func(done, total int)) ([]DirEntry, error) {
	var out []DirEntry
	seen := map[string]int{}
	last := 1
	for n := 1; n <= last; n++ {
		body, err := c.Get(ctx, "/libraries", url.Values{"page": {strconv.Itoa(n)}}, 5)
		if err != nil {
			return nil, err
		}
		var p struct {
			Items []dirItem `json:"items"`
			Links struct {
				Last struct {
					Page int `json:"page"`
				} `json:"last"`
			} `json:"links"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, err
		}
		if n == 1 {
			last = max(p.Links.Last.Page, 1)
		}
		for _, i := range p.Items {
			key := i.PreferredKey
			if key == "" {
				key = i.ID
			}
			e := DirEntry{key, i.Name, i.FulfillmentID, i.WebsiteID, i.IsConsortium, i.Links.LibraryHome.Href, text.NormKey(i.Name)}
			if k, ok := seen[key]; ok {
				out[k] = e
			} else {
				seen[key] = len(out)
				out = append(out, e)
			}
		}
		if progress != nil {
			progress(n, last)
		}
	}
	return out, nil
}

// Verified is a live check of one library key.
type Verified struct {
	OK         bool
	Key, Name  string
	Ebooks     *int
	Consortium bool
	Home       string
	Err        string
	Raw        []byte // the raw /libraries/<key> record (archived: it says which consortium the library belongs to)
}

// Verify checks a key against the live API and counts its ebooks.
func Verify(ctx context.Context, c *Client, key string) Verified {
	body, err := c.Get(ctx, "/libraries/"+url.PathEscape(key), nil, 2)
	if err != nil {
		return Verified{Key: key, Err: err.Error()}
	}
	var lib struct {
		Name         string `json:"name"`
		IsConsortium bool   `json:"isConsortium"`
		Links        struct {
			LibraryHome struct {
				Href string `json:"href"`
			} `json:"libraryHome"`
		} `json:"links"`
	}
	json.Unmarshal(body, &lib)
	v := Verified{OK: true, Key: key, Name: lib.Name, Consortium: lib.IsConsortium, Home: lib.Links.LibraryHome.Href, Raw: body}
	if n, err := EbookCount(ctx, c, key); err == nil {
		v.Ebooks = &n
	}
	return v
}

// EbookCount: how many ebooks a library's catalogue shows (one request). For a consortium member this is the shared
// collection plus the member's own Advantage titles, so comparing it with the consortium's count shows whether the member
// has titles of its own.
func EbookCount(ctx context.Context, c *Client, key string) (int, error) {
	body, err := c.Get(ctx, "/libraries/"+url.PathEscape(key)+"/media", url.Values{"perPage": {"1"}}, 2)
	if err != nil {
		return 0, err
	}
	var m struct {
		Facets struct {
			MediaTypes struct {
				Items []struct {
					ID         string `json:"id"`
					TotalItems int    `json:"totalItems"`
				} `json:"items"`
			} `json:"mediaTypes"`
		} `json:"facets"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return 0, err
	}
	n := 0
	for _, i := range m.Facets.MediaTypes.Items {
		if i.ID == "ebook" {
			n = i.TotalItems
		}
	}
	return n, nil
}

// IsConsortiumRoot: the record of a consortium's shared collection: flagged as a consortium, accounts exactly [-1].
// (An ordinary library also has accounts [-1], its only collection; its /branches are its buildings, not members.)
func (a LibraryAccounts) IsConsortiumRoot() bool {
	return a.IsConsortium && len(a.Accounts) == 1 && a.Accounts[0] == -1
}

// Site is the websiteId as text ("" when absent); libraries sharing it share a collection.
func (a LibraryAccounts) Site() string {
	if a.WebsiteID == nil {
		return ""
	}
	return fmt.Sprint(a.WebsiteID)
}

// LibraryRecord fetches the raw /libraries/<key> record (one request).
func LibraryRecord(ctx context.Context, c *Client, key string) ([]byte, error) {
	return c.Get(ctx, "/libraries/"+url.PathEscape(key), nil, 2)
}

// LibraryAccounts is the part of a /libraries/<key> record that places it in a consortium: libraries sharing a websiteId
// share a collection; account -1 is the shared (consortium) collection, a positive account is a member's Advantage collection.
type LibraryAccounts struct {
	WebsiteID    any    `json:"websiteId"`
	IsConsortium bool   `json:"isConsortium"`
	Accounts     []int  `json:"accounts"`
	Name         string `json:"name"`
}

// Branch is one member library of a consortium (from /libraries/<key>/branches).
type Branch struct {
	ID   int    `json:"branchId"`
	Name string `json:"branchName"`
	URL  string `json:"branchUrl"`
}

// Branches fetches a consortium's member libraries (one request); raw is what the archive keeps.
func Branches(ctx context.Context, c *Client, key string) (raw []byte, list []Branch, err error) {
	if raw, err = c.Get(ctx, "/libraries/"+url.PathEscape(key)+"/branches", nil, 2); err != nil {
		return nil, nil, err
	}
	list, err = ParseBranches(raw)
	return raw, list, err
}

// ParseBranches reads an archived /branches answer.
func ParseBranches(raw []byte) ([]Branch, error) {
	var p struct {
		Items []Branch `json:"items"`
	}
	err := json.Unmarshal(raw, &p)
	return p.Items, err
}
