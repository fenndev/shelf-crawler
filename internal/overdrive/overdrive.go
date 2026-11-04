// Package overdrive talks to OverDrive's public "thunder" API (the one Libby's web app uses).
//
//	GET /v2/libraries/{key}/media?mediaTypes=ebook&perPage=100&page=N   catalogue + per-library availability
//	GET /v2/media/bulk?titleIds=...                                      full metadata, 200 titles per request
//	GET /v2/libraries/{key}/media/availability?titleIds=...              availability, 250 titles per request
//	GET /v2/libraries?page=N                                             the Libby library directory (24 per page)
//
// Every request goes through one Client: a minimum gap between requests, retries with backoff, and a request count.
package overdrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fenndev/shelf-crawler/internal/text"
)

const (
	Thunder = "https://thunder.api.overdrive.com/v2"
	UA      = "Shelf/1.0 (ebook catalog search; polite crawler)"
)

// Client is a polite HTTP client: at most one request per Gap, retries, a running request count.
type Client struct {
	HTTP     *http.Client
	Gap      time.Duration
	Log      *log.Logger
	Requests int
	last     time.Time
}

func NewClient(rps float64, logger *log.Logger) *Client {
	if rps <= 0 {
		rps = 2
	}
	return &Client{HTTP: &http.Client{Timeout: 90 * time.Second}, Gap: time.Duration(float64(time.Second) / rps), Log: logger}
}

// ErrNotFound is returned for HTTP 404 (past the last page, unknown library, no such titles).
var ErrNotFound = errors.New("not found")

// Get fetches a thunder path with query parameters and returns the body. 404 -> ErrNotFound; other failures are retried.
func (c *Client) Get(ctx context.Context, path string, q url.Values, tries int) ([]byte, error) {
	u := Thunder + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	delay := 2 * time.Second
	var lastErr error
	for i := 0; i < tries; i++ {
		if w := time.Until(c.last.Add(c.Gap)); w > 0 {
			select {
			case <-time.After(w):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		c.last = time.Now()
		c.Requests++
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		req.Header.Set("User-Agent", UA)
		resp, err := c.HTTP.Do(req)
		if err == nil {
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case rerr != nil:
				err = rerr
			case resp.StatusCode == 200:
				return body, nil
			case resp.StatusCode == 404:
				return nil, ErrNotFound
			default:
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
				if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 {
					delay *= 4 // being told to slow down: slow down a lot
				}
			}
		}
		lastErr = err
		c.Log.Printf("%s on %s %v (retry in %s)", err, path, q, delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		delay = min(delay*2, 2*time.Minute)
	}
	return nil, fmt.Errorf("giving up on %s %v: %w", path, q, lastErr)
}

// Record is one library's listing of one ebook, flattened to what the index needs (merge.py's record shape).
type Record struct {
	ReserveID        string
	TitleID          string
	Title, Subtitle  string
	Author           string
	Creators         []string
	Languages        []string
	ISBNs            []string
	Formats          []string
	Series           string
	Publisher        string
	HasSeries        bool // the API sent a series field (possibly ""); absent is stored as NULL
	HasPublisher     bool
	PublishDate      string
	AvailabilityType string
	IsAvailable      bool
	Owned, Available *int
	Holds            *int
	Wait             *int
	Levels           []text.Level
}

// Item is the subset of a thunder media item Record needs.
type Item struct {
	ID       json.RawMessage `json:"id"`
	Reserve  string          `json:"reserveId"`
	Title    string          `json:"title"`
	Subtitle string          `json:"subtitle"`
	First    string          `json:"firstCreatorName"`
	Creators []struct {
		Name string `json:"name"`
		Role string `json:"role"`
	} `json:"creators"`
	Languages []struct {
		ID string `json:"id"`
	} `json:"languages"`
	Formats []struct {
		ID          string `json:"id"`
		Identifiers []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"identifiers"`
	} `json:"formats"`
	Type struct {
		ID string `json:"id"`
	} `json:"type"`
	Series    *string `json:"series"`
	Publisher *struct {
		Name *string `json:"name"`
	} `json:"publisher"`
	PublishDate      string       `json:"publishDate"`
	EstimatedRelease string       `json:"estimatedReleaseDate"`
	AvailabilityType string       `json:"availabilityType"`
	IsAvailable      bool         `json:"isAvailable"`
	IsOwned          *bool        `json:"isOwned"`
	Owned            *int         `json:"ownedCopies"`
	Available        *int         `json:"availableCopies"`
	Holds            *int         `json:"holdsCount"`
	Wait             *int         `json:"estimatedWaitDays"`
	Levels           []text.Level `json:"levels"`
}

// IDString renders the title id, which the API sends as a string (and older data as a number).
func IDString(raw json.RawMessage) string {
	s := strings.Trim(string(raw), `"`)
	if s == "null" {
		return ""
	}
	return s
}

// ToRecord flattens an item; ok=false for non-ebooks and items without a reserve id.
func (it *Item) ToRecord() (Record, bool) {
	if it.Reserve == "" || (it.Type.ID != "" && it.Type.ID != "ebook") {
		return Record{}, false
	}
	r := Record{ReserveID: it.Reserve, TitleID: IDString(it.ID), Title: it.Title, Subtitle: it.Subtitle,
		AvailabilityType: it.AvailabilityType, IsAvailable: it.IsAvailable,
		Owned: it.Owned, Available: it.Available, Holds: it.Holds, Wait: it.Wait}
	if it.Series != nil {
		r.Series, r.HasSeries = *it.Series, true
	}
	if it.Publisher != nil && it.Publisher.Name != nil {
		r.Publisher, r.HasPublisher = *it.Publisher.Name, true
	}
	seen := map[string]bool{}
	for _, f := range it.Formats {
		for _, i := range f.Identifiers {
			if (i.Type == "ISBN" || i.Type == "ISBN13" || i.Type == "ISBN10") && !seen[i.Value] {
				seen[i.Value] = true
				r.ISBNs = append(r.ISBNs, i.Value)
			}
		}
		if f.ID != "" {
			r.Formats = append(r.Formats, f.ID)
		}
	}
	for _, c := range it.Creators {
		if c.Name != "" {
			r.Creators = append(r.Creators, c.Name)
		}
	}
	r.Author = it.First
	if r.Author == "" && len(r.Creators) > 0 {
		r.Author = r.Creators[0]
	}
	for _, l := range it.Languages {
		if l.ID != "" {
			r.Languages = append(r.Languages, l.ID)
		}
	}
	if len(r.Languages) == 0 {
		r.Languages = []string{"en"}
	}
	d := it.PublishDate
	if d == "" {
		d = it.EstimatedRelease
	}
	if len(d) > 10 {
		d = d[:10]
	}
	r.PublishDate = d
	for _, l := range it.Levels {
		r.Levels = append(r.Levels, text.Level{ID: l.ID, Value: l.Value})
	}
	return r, true
}

// Lang is the record's first language.
func (r *Record) Lang() string { return r.Languages[0] }

// WorkKey is "lang|normalised title|normalised author", "" when either part is empty.
func (r *Record) WorkKey() string {
	a, t := text.NormAuthor(r.Author), text.NormWorkTitle(r.Title, r.Subtitle)
	if a == "" || t == "" {
		return ""
	}
	return r.Lang() + "|" + t + "|" + a
}

// FreeNow: always available, flagged available, or copies on the shelf.
func (r *Record) FreeNow() bool {
	return r.AvailabilityType == "always" || r.IsAvailable || (r.Available != nil && *r.Available > 0)
}
