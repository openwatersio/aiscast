package main

import (
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// A sitemap lists at most 50,000 URLs, so the web client's vessel sitemap is one file per page.
const sitemapPageSize = 50000

// sitemapSplitAt is the count above which a page splits. It sits below sitemapPageSize so a page that grows
// between two lists of pages, kept for sitemapMemoFor, is split before it is cut at the limit.
const sitemapSplitAt = 45000

// sitemapWhere is the vessels whose page a search engine may index: ships, named, with a position. Each
// such page answers 200 and is indexable however long ago the vessel was heard, so it is listed for as
// long as it answers that way. A sitemap that dropped quiet vessels would drop pages an engine had already
// indexed, which Bing reports as important pages missing from the sitemap. A nameless vessel's page is a
// bare MMSI, which the web client marks noindex. A ship's MMSI is nine digits starting 2 to 7 (ITU-R
// M.585); the record also holds what misconfigured transmitters send, such as 0 and 1, whose pages are
// noise or, for 0, not a page at all. Within that range the first three digits must be a country's (flag
// set): test units and buoys sit at defaults such as 200000002 or 200000008, in the unallocated 200.
const sitemapWhere = " WHERE mmsi BETWEEN 200000000 AND 799999999 AND flag != '' AND kind = 'vessel' AND name != '' AND has_pos = 1"

// A page is the listed vessels whose MMSI starts with its prefix: the three digits of a country's MID, and
// more digits where a country holds more than sitemapSplitAt. A vessel stays in the page its MMSI names
// whatever other vessels enter or leave the list, so an engine that reads the pages hours apart finds each
// vessel in one of them. Pages numbered by row would shift every vessel after an arrival into the next
// page, and a vessel near a boundary would be in neither copy. The largest country holds well under
// sitemapSplitAt, so a split is rare. When one comes, its vessels move to the ten longer prefixes and the
// old page answers 404, which engines holding the old index meet until they read the new one.
var sitemapPrefix = regexp.MustCompile(`^[2-7][0-9]{2,8}$`)

type sitemapPage struct {
	Prefix  string `json:"prefix"`
	Vessels int    `json:"vessels"`
	LastMod string `json:"lastmod"`
}

type sitemapVessel struct {
	MMSI    uint32 `json:"mmsi"`
	Name    string `json:"name"`
	LastMod string `json:"lastmod"` // page_at: when the vessel's identity or size last changed
}

// serveVesselSitemap: GET /sitemap/vessels → the pages of vessels a sitemap lists, each with its MMSI
// prefix, count and the newest lastmod in it; with prefix=p, that page's vessels in MMSI order. The web
// client builds openwaters.io/ais/sitemap.xml from these. It is the client's, for search engines, not an
// API: it sits outside /v1, and openapi.json leaves it out.
func (p *Pipeline) serveVesselSitemap(w http.ResponseWriter, r *http.Request) {
	if _, err := p.requestClaims(r); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if p.store == nil {
		http.Error(w, "vessel record unavailable", http.StatusServiceUnavailable)
		return
	}
	// page=n is refused rather than ignored, so a web client that still numbers pages by row is told the
	// API is unavailable instead of being handed the list of pages, which it would read as an empty page.
	prefix := r.URL.Query().Get("prefix")
	if r.URL.Query().Has("page") || r.URL.Query().Has("prefix") && !sitemapPrefix.MatchString(prefix) {
		http.Error(w, "prefix=<the MMSI digits a page lists>, as the list of pages gives them", http.StatusBadRequest)
		return
	}
	body, found, err := p.store.sitemapAnswer(prefix, time.Now())
	if err != nil {
		log.Printf("store: %v", err)
		http.Error(w, "vessel record unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !found {
		w.WriteHeader(http.StatusNotFound)
	}
	w.Write(body)
}

// sitemapMemoFor is how long the list of pages, and the answers built from it, are kept. The list is a
// read of the whole record, and the web client keeps what it builds for an hour anyway.
const sitemapMemoFor = 10 * time.Minute

// sitemapMemo keeps the list of pages and each page's answer. Its lock lets one answer be built at a time,
// so a burst of requests costs the record one read rather than holding its connections.
type sitemapMemo struct {
	mu      sync.Mutex
	pagesAt time.Time
	pages   []sitemapPage
	answers map[string]sitemapMemoAnswer // by prefix, "" being the list of pages
}

type sitemapMemoAnswer struct {
	body  []byte
	found bool
}

// sitemapAnswer is the JSON for the page whose prefix this is ("" for the list of pages), and whether
// there is such a page. A prefix is a page only if the list names it: a prefix that has split, or one
// inside a page, would list vessels another page lists.
func (s *store) sitemapAnswer(prefix string, now time.Time) (body []byte, found bool, err error) {
	m := &s.sitemap
	m.mu.Lock()
	defer m.mu.Unlock()
	// A new list of pages drops every answer, which the old list decided.
	if m.pages == nil || now.Sub(m.pagesAt) >= sitemapMemoFor {
		pages, err := s.sitemapPages(sitemapSplitAt)
		if err != nil {
			return nil, false, err
		}
		m.pages, m.pagesAt, m.answers = pages, now, nil
	}
	if a, ok := m.answers[prefix]; ok {
		return a.body, a.found, nil
	}
	var out any
	found = true
	if prefix == "" {
		out = map[string]any{"page_size": sitemapPageSize, "pages": m.pages}
	} else {
		found = false
		for _, pg := range m.pages {
			found = found || pg.Prefix == prefix
		}
		var vessels []sitemapVessel
		if found {
			if vessels, err = s.sitemapVessels(prefix, sitemapPageSize); err != nil {
				return nil, false, err
			}
		}
		if found = len(vessels) > 0; found {
			out = map[string]any{"vessels": vessels}
		} else {
			out = map[string]string{"error": "no such page"}
		}
	}
	body, err = json.Marshal(out)
	if err != nil {
		return nil, false, err
	}
	body = append(body, '\n')
	// Kept until the list of pages is rebuilt. Only the list and its pages are kept, so a scan of other
	// prefixes leaves nothing behind.
	if m.answers == nil {
		m.answers = map[string]sitemapMemoAnswer{}
	}
	if found || prefix == "" {
		m.answers[prefix] = sitemapMemoAnswer{body: body, found: found}
	}
	return body, found, nil
}

// prefixRange is the MMSIs a prefix covers.
func prefixRange(prefix string) (lo, hi int64) {
	n, _ := strconv.ParseInt(prefix, 10, 64)
	span := int64(1)
	for range 9 - len(prefix) {
		span *= 10
	}
	return n * span, n*span + span - 1
}

// sitemapPages is the pages, in MMSI order: each country's MID, split into longer prefixes while one holds
// more than splitAt vessels. Prefixes with no vessels are left out.
func (s *store) sitemapPages(splitAt int) ([]sitemapPage, error) {
	var pages []sitemapPage
	var walk func(parent string) error
	walk = func(parent string) error {
		// The first level is the MIDs, three digits; each level below adds one.
		lo, hi, span := int64(200000000), int64(799999999), int64(1000000)
		if parent != "" {
			lo, hi = prefixRange(parent)
			span = (hi - lo + 1) / 10
		}
		rows, err := s.db.Query(`SELECT mmsi / ?, count(*), max(page_at) FROM vessels`+sitemapWhere+
			` AND mmsi BETWEEN ? AND ? GROUP BY 1 ORDER BY 1`, span, lo, hi)
		if err != nil {
			return err
		}
		type child struct {
			prefix string
			n      int
			pageAt int64
		}
		var children []child
		for rows.Next() {
			var c child
			var p int64
			if err := rows.Scan(&p, &c.n, &c.pageAt); err != nil {
				rows.Close()
				return err
			}
			c.prefix = strconv.FormatInt(p, 10)
			children = append(children, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range children {
			// A full MMSI is one vessel, so it never splits.
			if c.n > splitAt && len(c.prefix) < 9 {
				if err := walk(c.prefix); err != nil {
					return err
				}
				continue
			}
			pages = append(pages, sitemapPage{Prefix: c.prefix, Vessels: c.n, LastMod: fromMs(c.pageAt).Format(time.RFC3339)})
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	if pages == nil {
		pages = []sitemapPage{}
	}
	return pages, nil
}

// sitemapVessels is the listed vessels whose MMSI starts with prefix, at most size of them. A page splits
// at sitemapSplitAt, so it reaches size only if it gains thousands of vessels between two lists of pages.
func (s *store) sitemapVessels(prefix string, size int) ([]sitemapVessel, error) {
	lo, hi := prefixRange(prefix)
	rows, err := s.db.Query("SELECT mmsi, name, page_at FROM vessels"+sitemapWhere+" AND mmsi BETWEEN ? AND ? ORDER BY mmsi LIMIT ?",
		lo, hi, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sitemapVessel
	for rows.Next() {
		var v sitemapVessel
		var pageAt int64
		if err := rows.Scan(&v.MMSI, &v.Name, &pageAt); err != nil {
			return nil, err
		}
		v.LastMod = fromMs(pageAt).Format(time.RFC3339)
		out = append(out, v)
	}
	return out, rows.Err()
}
