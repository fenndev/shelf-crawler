package overdrive

import (
	"encoding/json"
	"strings"

	"github.com/fenndev/shelf-crawler/internal/text"
)

// Meta is the trimmed title record the index uses. JSON keys match the old enrich.jsonl / archive `slim` rows, so those load as is.
type Meta struct {
	T  string       `json:"t"`  // title id
	R  string       `json:"r"`  // reserve id (lower case)
	D  string       `json:"d"`  // description, plain text
	K  []string     `json:"k"`  // keywords
	S  [][2]any     `json:"s"`  // subjects [id, name]
	B  [][2]*string `json:"b"`  // BISAC [code, description]
	C  *string      `json:"c"`  // cover URL (300 px), nil for placeholders
	C1 *string      `json:"c1"` // cover URL (150 px)
	CC *string      `json:"cc"` // cover primary colour
	M  *string      `json:"m"`  // maturity level id
	P  *float64     `json:"p"`  // popularity
	U  *float64     `json:"u"`  // units sold
	CR [][2]*string `json:"cr"` // creators [name, role]
	PD string       `json:"pd"` // publish date
	SM *string      `json:"sm"` // sample URL
	SS []any        `json:"ss"` // [series id, name, reading order]
	LV []text.Level `json:"lv"` // reading levels
}

type rawTitle struct {
	ID               json.RawMessage `json:"id"`
	ReserveID        string          `json:"reserveId"`
	FullDescription  string          `json:"fullDescription"`
	Description      string          `json:"description"`
	ShortDescription string          `json:"shortDescription"`
	Keywords         []any           `json:"keywords"`
	Subjects         []struct {
		ID   json.RawMessage `json:"id"`
		Name string          `json:"name"`
	} `json:"subjects"`
	Bisac []struct {
		Code        *string `json:"code"`
		Description *string `json:"description"`
	} `json:"bisac"`
	Covers map[string]struct {
		Href         *string `json:"href"`
		Placeholder  bool    `json:"isPlaceholderImage"`
		PrimaryColor *struct {
			Hex *string `json:"hex"`
		} `json:"primaryColor"`
	} `json:"covers"`
	Ratings *struct {
		Maturity *struct {
			ID *string `json:"id"`
		} `json:"maturityLevel"`
	} `json:"ratings"`
	Popularity *float64 `json:"popularity"`
	UnitsSold  *float64 `json:"unitsSold"`
	Creators   []struct {
		Name *string `json:"name"`
		Role *string `json:"role"`
	} `json:"creators"`
	PublishDate string `json:"publishDate"`
	Sample      *struct {
		Href *string `json:"href"`
	} `json:"sample"`
	Series *SeriesInfo  `json:"detailedSeries"`
	Levels []text.Level `json:"levels"`
}

// SeriesInfo is OverDrive's detailedSeries.
type SeriesInfo struct {
	ID    json.RawMessage `json:"seriesId"`
	Name  string          `json:"seriesName"`
	Order string          `json:"readingOrder"`
}

// Series returns [id, name, order] (order "" -> nil), or nil when the title is not in a series.
func (s *SeriesInfo) Series() []any {
	if s == nil || strings.TrimSpace(s.Name) == "" {
		return nil
	}
	var id any
	if len(s.ID) > 0 && string(s.ID) != "null" {
		json.Unmarshal(s.ID, &id)
	}
	var order any
	if o := strings.TrimSpace(s.Order); o != "" {
		order = o
	}
	return []any{id, strings.TrimSpace(s.Name), order}
}

// Slim trims a raw /media/bulk item to Meta.
func Slim(raw json.RawMessage) (Meta, bool) {
	var x rawTitle
	if json.Unmarshal(raw, &x) != nil {
		return Meta{}, false
	}
	m := Meta{T: IDString(x.ID), R: strings.ToLower(x.ReserveID), PD: x.PublishDate, P: x.Popularity, U: x.UnitsSold, SS: x.Series.Series()}
	if len(m.PD) > 10 {
		m.PD = m.PD[:10]
	}
	desc := x.FullDescription
	if desc == "" {
		desc = x.Description
	}
	if desc == "" {
		desc = x.ShortDescription
	}
	m.D = text.CleanHTML(desc)
	for _, k := range x.Keywords {
		if s, ok := k.(string); ok && len(m.K) < 20 {
			m.K = append(m.K, strings.ToLower(text.Strip(s)))
		}
	}
	for _, s := range x.Subjects {
		var id any
		json.Unmarshal(s.ID, &id)
		m.S = append(m.S, [2]any{id, s.Name})
	}
	for _, b := range x.Bisac {
		m.B = append(m.B, [2]*string{b.Code, b.Description})
	}
	c, ok := x.Covers["cover300Wide"]
	if !ok {
		c = x.Covers["cover150Wide"]
	}
	if !c.Placeholder {
		m.C = c.Href
	}
	m.C1 = x.Covers["cover150Wide"].Href
	if c.PrimaryColor != nil {
		m.CC = c.PrimaryColor.Hex
	}
	if x.Ratings != nil && x.Ratings.Maturity != nil {
		m.M = x.Ratings.Maturity.ID
	}
	for i, cr := range x.Creators {
		if i >= 8 {
			break
		}
		m.CR = append(m.CR, [2]*string{cr.Name, cr.Role})
	}
	if x.Sample != nil {
		m.SM = x.Sample.Href
	}
	for _, l := range x.Levels {
		m.LV = append(m.LV, text.Level{ID: l.ID, Value: l.Value})
	}
	return m, true
}

// SeriesOf reads detailedSeries straight from a raw item.
func SeriesOf(raw json.RawMessage) []any {
	var x struct {
		Series *SeriesInfo `json:"detailedSeries"`
	}
	json.Unmarshal(raw, &x)
	return x.Series.Series()
}

// RawBisac returns (code, description) pairs from a raw item.
func RawBisac(raw json.RawMessage) [][2]string {
	var x struct {
		Bisac []struct {
			Code        string `json:"code"`
			Description string `json:"description"`
		} `json:"bisac"`
	}
	json.Unmarshal(raw, &x)
	var out [][2]string
	for _, b := range x.Bisac {
		if b.Code != "" && b.Description != "" {
			out = append(out, [2]string{b.Code, b.Description})
		}
	}
	return out
}

// RawLevels returns a raw item's reading levels; ok=false when the item didn't parse.
func RawLevels(raw json.RawMessage) ([]text.Level, bool) {
	var x struct {
		Levels []text.Level `json:"levels"`
	}
	if json.Unmarshal(raw, &x) != nil {
		return nil, false
	}
	return x.Levels, true
}
