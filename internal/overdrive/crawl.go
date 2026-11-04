package overdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

// The API serves at most 200 pages of 100; deeper pages repeat page 200. A query matching more than 20,000 titles is split by
// facet, recursively (maturity level, language, BISAC code or subject, whichever is cheapest to page at that level; filters
// combine and facet counts follow the other active filters). A slice still over the cap is paged once per sort order. Measured: Tacoma (27k ebooks) 278 requests, KCLS (258k)
// ~10.9k. Day to day, Added asks only for titles added in the last 7 / 14 / 30 / 90 / 180 days (2 requests a week for Tacoma).
const (
	PerPage  = 100
	MaxPages = 200
	Cap      = PerPage * MaxPages
)

var (
	splits       = [][2]string{{"maturityLevel", "maturityLevels"}, {"language", "languages"}, {"bisacCode", "bisacCodes"}, {"subject", "subjects"}}
	sorts        = []string{"title", "author", "releasedate", "newlyadded", "mostpopular"}
	AddedWindows = []int{7, 14, 30, 90, 180}
)

// Crawler collects one library's catalogue. Seen/Raw keep first-seen order (the merge assigns book ids in that order).
type Crawler struct {
	C      *Client
	Key    string
	Total  int
	Order  []string                   // reserve ids, first-seen order
	Seen   map[string]Record          // by reserve id (latest copy)
	Raw    map[string]json.RawMessage // raw item by reserve id, for the archive
	failed int
}

func NewCrawler(c *Client, key string) *Crawler {
	return &Crawler{C: c, Key: key, Seen: map[string]Record{}, Raw: map[string]json.RawMessage{}}
}

type page struct {
	Items      []json.RawMessage `json:"items"`
	TotalItems int               `json:"totalItems"`
	Links      struct {
		Last struct {
			Page int `json:"page"`
		} `json:"last"`
	} `json:"links"`
	Facets map[string]json.RawMessage `json:"facets"` // mixed: facet objects and plain numbers (appliedCount)
}

type facetValue struct {
	ID         json.RawMessage `json:"id"`
	TotalItems int             `json:"totalItems"`
}

// facet returns the values of one facet; nil when absent or not a facet object.
func (p *page) facet(name string) []facetValue {
	var f struct {
		Items []facetValue `json:"items"`
	}
	if json.Unmarshal(p.Facets[name], &f) != nil {
		return nil
	}
	return f.Items
}

func (cr *Crawler) get(ctx context.Context, params url.Values) (*page, error) {
	q := url.Values{"mediaTypes": {"ebook"}, "perPage": {strconv.Itoa(PerPage)}}
	for k, v := range params {
		q[k] = v
	}
	body, err := cr.C.Get(ctx, "/libraries/"+url.PathEscape(cr.Key)+"/media", q, 6)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p page
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func with(params url.Values, k, v string) url.Values {
	q := url.Values{}
	for a, b := range params {
		q[a] = b
	}
	q.Set(k, v)
	return q
}

func (cr *Crawler) take(p *page) {
	for _, raw := range p.Items {
		var it Item
		if json.Unmarshal(raw, &it) != nil {
			continue
		}
		r, ok := it.ToRecord()
		if !ok {
			continue
		}
		if _, dup := cr.Seen[r.ReserveID]; !dup {
			cr.Order = append(cr.Order, r.ReserveID)
		}
		cr.Seen[r.ReserveID] = r
		cr.Raw[r.ReserveID] = raw
	}
}

// pages fetches every reachable page of one query; first is its page 1 when already fetched.
func (cr *Crawler) pages(ctx context.Context, params url.Values, first *page) error {
	for n := 1; n <= MaxPages; n++ {
		p := first
		if n > 1 || p == nil {
			var err error
			if p, err = cr.get(ctx, with(params, "page", strconv.Itoa(n))); err != nil {
				if ctx.Err() != nil || errors.Is(err, ErrBudget) {
					return err
				}
				cr.failed++ // one bad page: skip it, the coverage check decides later
				if cr.failed > 25 {
					return err
				}
				cr.C.Log.Print(err)
				continue
			}
		}
		if p == nil || len(p.Items) == 0 {
			return nil
		}
		cr.take(p)
		last := p.Links.Last.Page
		if last == 0 {
			last = n
		}
		last = min(last, MaxPages)
		if n >= last || len(p.Items) < PerPage {
			return nil
		}
	}
	return nil
}

// splitCost estimates the requests needed to page every slice of one facet: one request per 100 titles (at least one per
// value); slices still over the cap cost double, for the further splitting and overlap they need.
func splitCost(vals []facetValue) int {
	n := 0
	for _, v := range vals {
		c := max(1, (v.TotalItems+PerPage-1)/PerPage)
		if v.TotalItems > Cap {
			c *= 2
		}
		n += c
	}
	return n
}

// cover collects every title matching params (first = its page 1), splitting queries the page cap would truncate. At each
// level it splits by the facet that is cheapest to page (from the counts on the first page), among those not yet applied:
// a 32k-title library split by BISAC took 2,700 requests; by subject a few hundred.
func (cr *Crawler) cover(ctx context.Context, params url.Values, first *page, used map[string]bool) error {
	if first == nil {
		return nil
	}
	if first.TotalItems <= Cap {
		return cr.pages(ctx, params, first)
	}
	best, bestCost := -1, 0
	var bestVals []facetValue
	for i, sp := range splits {
		if used[sp[0]] {
			continue
		}
		var vals []facetValue
		for _, v := range first.facet(sp[1]) {
			if v.TotalItems > 0 {
				vals = append(vals, v)
			}
		}
		if len(vals) < 2 {
			continue // this dimension doesn't divide the slice
		}
		if c := splitCost(vals); best < 0 || c < bestCost {
			best, bestCost, bestVals = i, c, vals
		}
	}
	if best >= 0 {
		name := splits[best][0]
		next := map[string]bool{name: true}
		for k := range used {
			next[k] = true
		}
		for _, v := range bestVals {
			sub := with(params, name, IDString(v.ID))
			p, err := cr.get(ctx, with(sub, "page", "1"))
			if err != nil {
				return err
			}
			if err := cr.cover(ctx, sub, p, next); err != nil {
				return err
			}
		}
		return nil
	}
	cr.C.Log.Printf("  %v: %d titles in one slice; paging by %d sort orders", params, first.TotalItems, len(sorts))
	for _, s := range sorts {
		if err := cr.pages(ctx, with(params, "sortBy", s), nil); err != nil {
			return err
		}
	}
	return nil
}

func (cr *Crawler) run(ctx context.Context, params url.Values, what string) ([]Record, error) {
	first, err := cr.get(ctx, with(params, "page", "1"))
	if err != nil || first == nil || len(first.Items) == 0 {
		return nil, err
	}
	cr.Total = first.TotalItems
	if err := cr.cover(ctx, params, first, map[string]bool{}); err != nil {
		return nil, err
	}
	cr.C.Log.Printf("%s: %d/%d ebooks%s (%d requests)", cr.Key, len(cr.Order), cr.Total, what, cr.C.Requests())
	return cr.Records(), nil
}

// Full crawls the whole catalogue.
func (cr *Crawler) Full(ctx context.Context) ([]Record, error) { return cr.run(ctx, url.Values{}, "") }

// Added crawls titles added in the last `days` (rounded up to an addedDate window; days beyond 180 is an error).
func (cr *Crawler) Added(ctx context.Context, days int) ([]Record, error) {
	for _, w := range AddedWindows {
		if w >= days {
			return cr.run(ctx, url.Values{"addedDate": {fmt.Sprintf("days-0-%d", w)}}, fmt.Sprintf(" added in the last %d days", w))
		}
	}
	return nil, fmt.Errorf("no addedDate window covers %d days", days)
}

// Records in first-seen order.
func (cr *Crawler) Records() []Record {
	out := make([]Record, len(cr.Order))
	for i, rid := range cr.Order {
		out[i] = cr.Seen[rid]
	}
	return out
}

// Avail is one title's current availability at one library.
type Avail struct {
	ID               json.RawMessage `json:"id"`
	AvailabilityType string          `json:"availabilityType"`
	IsOwned          *bool           `json:"isOwned"`
	Owned            *int            `json:"ownedCopies"`
	Available        *int            `json:"availableCopies"`
	Holds            *int            `json:"holdsCount"`
	Wait             *int            `json:"estimatedWaitDays"`
}

// Availability asks the bulk endpoint about known titles, 250 per request. Result keyed by title id.
func Availability(ctx context.Context, c *Client, key string, tids []string) (map[string]Avail, error) {
	out := map[string]Avail{}
	for i := 0; i < len(tids); i += 250 {
		chunk := tids[i:min(i+250, len(tids))]
		body, err := c.Get(ctx, "/libraries/"+url.PathEscape(key)+"/media/availability", url.Values{"titleIds": {join(chunk)}}, 6)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("availability for %s failed at %d: %w", key, i, err)
		}
		var j *struct {
			Items []*Avail `json:"items"`
		}
		if json.Unmarshal(body, &j) != nil || j == nil { // the API sometimes answers a batch with `null`
			continue
		}
		for _, it := range j.Items {
			if it != nil && IDString(it.ID) != "" {
				out[IDString(it.ID)] = *it
			}
		}
	}
	return out, nil
}

func join(s []string) string {
	b := make([]byte, 0, len(s)*9)
	for i, x := range s {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, x...)
	}
	return string(b)
}

// Bulk fetches full metadata for up to 200 title ids. Missing titles are simply absent; a 404 means none exist.
func Bulk(ctx context.Context, c *Client, tids []string) ([]json.RawMessage, error) {
	body, err := c.Get(ctx, "/media/bulk", url.Values{"titleIds": {join(tids)}}, 6)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if json.Unmarshal(body, &list) == nil {
		return list, nil
	}
	var obj *struct {
		Items []json.RawMessage `json:"items"`
	}
	if json.Unmarshal(body, &obj) == nil && obj != nil {
		return obj.Items, nil
	}
	return nil, nil
}
