package store

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store/capturemeta"
)

var ErrCursor = errors.New("invalid page_token")

// cursor marks a capture by its Unix microsecond timestamp and UUID. Prefix
// cursors also carry the queried prefix and boundary link. Omitting both row
// fields on a prefix cursor marks a boundary between links.
type cursor struct {
	T         *int64     `json:"t,omitempty"`
	ID        *uuid.UUID `json:"i,omitempty"`
	Direction string     `json:"d"`
	Prefix    *string    `json:"p,omitempty"`
	Link      *string    `json:"l,omitempty"`
}

type Page struct {
	Items    []Capture
	Next     string
	Previous string
}

func decodeCursor(token string, prefix *string) (*cursor, error) {
	if token == "" {
		return nil, nil
	}

	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || !utf8.Valid(b) {
		return nil, ErrCursor
	}

	var c cursor

	if json.Unmarshal(
		b,
		&c,
		json.RejectUnknownMembers(true),
	) != nil {
		return nil, ErrCursor
	}

	if c.Direction != "next" && c.Direction != "previous" {
		return nil, ErrCursor
	}

	if (c.T == nil) != (c.ID == nil) {
		return nil, ErrCursor
	}

	if prefix == nil {
		if c.T == nil || c.Prefix != nil || c.Link != nil {
			return nil, ErrCursor
		}
	} else if c.Prefix == nil || *c.Prefix != *prefix || c.Link == nil || !strings.HasPrefix(*c.Link, *prefix) {
		return nil, ErrCursor
	}

	return &c, nil
}

func encodeCursor(c cursor) string {
	b, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}

	return base64.RawURLEncoding.EncodeToString(b)
}

func boundary(
	c Capture,
	direction string,
	prefix *string,
	within bool,
) string {
	v := cursor{
		Direction: direction,
		Prefix:    prefix,
	}

	if prefix != nil {
		v.Link = &c.Link
	}

	if within {
		t := c.CreatedAt.UnixMicro()
		v.T = &t
		v.ID = &c.ID
	}

	return encodeCursor(v)
}

func (s *Store) rowsForLink(
	ctx context.Context,
	host, key string,
	limit int,
	c *cursor,
) ([]Capture, error) {
	q := capturemeta.New(s.Capture)
	uri := key[len(host):]
	if c == nil || c.T == nil {
		return pageCaptures(q.SelectCaptureByLinkFirst(ctx, capturemeta.SelectCaptureByLinkFirstParams{
			Host:     host,
			URI:      uri,
			PageSize: int64(limit),
		}))
	}

	params := capturemeta.SelectCaptureByLinkNextParams{
		Host:       host,
		URI:        uri,
		CursorTime: time.UnixMicro(*c.T),
		CursorID:   *c.ID,
		PageSize:   int64(limit),
	}
	if c.Direction == "previous" {
		return pageCaptures(q.SelectCaptureByLinkPrev(ctx, capturemeta.SelectCaptureByLinkPrevParams(params)))
	}
	return pageCaptures(q.SelectCaptureByLinkNext(ctx, params))
}

// sqlc names each projection after its query. All three pages select the same fields.
func pageCaptures[T capturemeta.SelectCaptureByLinkFirstRow |
	capturemeta.SelectCaptureByLinkNextRow |
	capturemeta.SelectCaptureByLinkPrevRow](rows []T, err error) ([]Capture, error) {
	if err != nil {
		return nil, err
	}
	captures := make([]Capture, len(rows))
	for i, row := range rows {
		r := capturemeta.SelectCaptureByLinkFirstRow(row)
		captures[i] = Capture{ID: r.ID, CreatedAt: r.CreatedAt}
	}
	return captures, nil
}

// LinkPage returns a link's captures newest first, using ascending UUIDs
// to break timestamp ties. Tokens continue from the first or last returned row.
func (s *Store) LinkPage(
	ctx context.Context,
	l link.Link,
	token string,
	limit int,
) (Page, error) {
	p := Page{Items: []Capture{}}
	c, err := decodeCursor(token, nil)
	if err != nil {
		return p, err
	}

	// Read one extra row to detect another page in the requested direction.
	rows, err := s.rowsForLink(
		ctx,
		l.Host,
		l.Key,
		limit+1,
		c,
	)
	if err != nil {
		return p, err
	}

	prev, next := c != nil && c.Direction == "next", c != nil && c.Direction == "previous"

	if len(rows) > limit {
		rows = rows[:limit]

		if c != nil && c.Direction == "previous" {
			prev = true
		} else {
			next = true
		}
	}

	if c != nil && c.Direction == "previous" {
		// Reverse SQL order finds the nearest earlier rows within the limit.
		// Restore the public order before constructing the response and tokens.
		slices.Reverse(rows)
	}

	p.Items = rows

	if len(rows) > 0 {
		if prev {
			p.Previous = boundary(
				rows[0],
				"previous",
				nil,
				true,
			)
		}

		if next {
			p.Next = boundary(
				rows[len(rows)-1],
				"next",
				nil,
				true,
			)
		}
	}

	return p, nil
}

func (s *Store) prefixLinks(
	ctx context.Context,
	l link.Link,
	limit int,
	from, direction string,
) ([]string, error) {
	q := capturemeta.New(s.Capture)
	uri := l.RequestURI()
	upper := link.PrefixUpper(uri)
	if direction == "" {
		return q.SelectDistinctLinksByPrefixFirst(ctx, capturemeta.SelectDistinctLinksByPrefixFirstParams{
			Host:       l.Host,
			URI:        uri,
			UpperBound: upper,
			PageSize:   int64(limit),
		})
	}

	params := capturemeta.SelectDistinctLinksByPrefixNextParams{
		Host:       l.Host,
		URI:        uri,
		UpperBound: upper,
		FromLink:   from,
		PageSize:   int64(limit),
	}
	if direction == "previous" {
		return q.SelectDistinctLinksByPrefixPrev(ctx, capturemeta.SelectDistinctLinksByPrefixPrevParams(params))
	}
	return q.SelectDistinctLinksByPrefixNext(ctx, params)
}

// PrefixPage pages over normalized links in C collation order and returns up
// to perLink captures from each. Tokens can resume within the boundary link.
func (s *Store) PrefixPage(
	ctx context.Context,
	l link.Link,
	token string,
	linksMax, perLink int,
) (Page, error) {
	p := Page{Items: []Capture{}}
	prefix := l.Key
	c, err := decodeCursor(token, &prefix)
	if err != nil {
		return p, err
	}

	var links []string
	morePrev, moreNext := false, false

	if c != nil && c.Direction == "previous" {
		// Count the boundary link only if it has captures before the cursor.
		// Earlier links are filled from their newest captures.
		include := false

		if c.T != nil {
			rows, e := s.rowsForLink(
				ctx,
				l.Host,
				*c.Link,
				1,
				c,
			)
			if e != nil {
				return p, e
			}

			include = len(rows) > 0
		}

		n := linksMax

		if include {
			n--
		}

		links, err = s.prefixLinks(
			ctx,
			l,
			n+1,
			*c.Link,
			"previous",
		)
		if err != nil {
			return p, err
		}

		if len(links) > n {
			morePrev = true
			links = links[:n]
		}

		slices.Reverse(links)

		if include {
			links = append(links, *c.Link)
		}
	} else {
		from, dir := "", ""
		n := linksMax + 1

		if c != nil {
			from, dir = *c.Link, "next"

			// If this page continues the previous link, count it toward the page limit.
			if c.T != nil {
				links = append(links, *c.Link)
				n--
			}
		}

		more, e := s.prefixLinks(
			ctx,
			l,
			n,
			from,
			dir,
		)
		if e != nil {
			return p, e
		}

		links = append(links, more...)
		if len(links) > linksMax {
			moreNext = true
			links = links[:linksMax]
		}
	}

	withinPrev, withinNext := false, false

	for i, key := range links {
		var rowCursor *cursor
		prevCursor := c != nil && c.T != nil && c.Direction == "previous" && key == *c.Link
		if prevCursor ||
			(i == 0 && c != nil && c.T != nil && c.Direction == "next") {
			rowCursor = c
		}

		rows, e := s.rowsForLink(
			ctx,
			l.Host,
			key,
			perLink+1,
			rowCursor,
		)
		if e != nil {
			return p, e
		}

		if len(rows) > perLink {
			rows = rows[:perLink]

			// Only an edge link can extend the page in that direction. Other
			// links contribute up to perLink rows to this page.
			if prevCursor {
				withinPrev = true
			} else if i == len(links)-1 {
				withinNext = true
			}
		}

		if prevCursor {
			if len(rows) > 0 {
				withinNext = true
			}

			slices.Reverse(rows)
		}

		for _, r := range rows {
			r.Link = key
			p.Items = append(p.Items, r)
		}
	}

	if len(p.Items) > 0 {
		if (c != nil && c.Direction == "next") || morePrev || withinPrev {
			p.Previous = boundary(
				p.Items[0],
				"previous",
				&prefix,
				true,
			)
		}

		if (c != nil && c.Direction == "previous") || moreNext || withinNext {
			p.Next = boundary(
				p.Items[len(p.Items)-1],
				"next",
				&prefix,
				withinNext,
			)
		}
	}

	return p, nil
}
