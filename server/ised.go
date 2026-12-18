package main

// Registered names and call signs of Canadian vessels from ISED's National Maritime Information
// Database, the registry of the MMSIs Canada assigns. ISED serves it publicly one vessel at a time and
// offers bulk only to the Canadian Coast Guard, so this source loads on demand, as the PSIX dimension
// backfill does: a background round asks about the CA-flag vessels the network has actually heard, a
// request a second, and stores the answer either way, so no vessel is asked about twice in a season.
// Serving reads only the table. Crown copyright; the per-vessel credit names the database.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	isedEndpoint = "https://ised-isde.canada.ca/mmsi-ismm/forms/public/ship/view/search-results"
	isedLicense  = "Crown copyright (Canada)"
	// isedRecheck is how long an answer stands, found or not: registrations change on the timescale of
	// boat sales, and a vessel with no record may get one.
	isedRecheck     = 90 * 24 * time.Hour
	isedRecordRetry = 24 * time.Hour
)

var (
	// isedPause spaces the round's requests. The endpoint states no limit; a request a second keeps us
	// a polite share of a public search tool.
	isedPause = time.Second
	// isedFailuresInARow ends a round: the service is down, not one vessel's record.
	isedFailuresInARow = 3
	// isedRecordFailuresPerRound advances past a bounded number of malformed individual records, then
	// stops in case the result shape changed for every vessel. Deferred records retry the next day.
	isedRecordFailuresPerRound = 20
)

var isedClient = &http.Client{
	Timeout: time.Minute,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// isedRecordError is a malformed record in an otherwise recognizable response. It must not let a
// few permanently bad records at the head of the queue stop checks for every older vessel.
type isedRecordError struct{ err error }

func (e *isedRecordError) Error() string { return e.err.Error() }

func isedBadRecord(mmsi uint32, problem string) error {
	return &isedRecordError{err: fmt.Errorf("%d: %s", mmsi, problem)}
}

// isedShip is one answer from the database, which can be that there is no record: a row with an empty
// name is a vessel ISED was asked about and had nothing for.
type isedShip struct {
	MMSI      uint32
	Name      string
	CallSign  string
	checkedAt int64 // unix ms of the last good answer, or a synthetic value that schedules a malformed-record retry
}

// isedStats is read by /metrics.
type isedStats struct {
	checked, failures, ships atomic.Int64
}

// fetchISED asks the database about one MMSI. A vessel with no record answers an empty ship, which is
// still an answer worth keeping.
func fetchISED(ctx context.Context, endpoint string, mmsi uint32) (*isedShip, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("mmsi", strconv.FormatUint(uint64(mmsi), 10))
	q.Set("lang", "en")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", wikidataUserAgent)
	req.Header.Set("Accept", "text/html")
	res, err := isedClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%d: %s", mmsi, res.Status)
	}
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("%d: %w", mmsi, err)
	}
	if len(body) > maxResponse {
		return nil, fmt.Errorf("%d: response exceeds %d bytes", mmsi, maxResponse)
	}
	mediaType, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/html" {
		return nil, fmt.Errorf("%d: unexpected Content-Type %q", mmsi, res.Header.Get("Content-Type"))
	}
	var decoded io.Reader = bytes.NewReader(body)
	if label := params["charset"]; label != "" {
		_, canonical := charset.Lookup(label)
		if canonical == "utf-8" && !utf8.Valid(body) {
			return nil, fmt.Errorf("%d: response declares UTF-8 but contains invalid bytes", mmsi)
		}
		decoded, err = charset.NewReaderLabel(label, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%d: decode response: %w", mmsi, err)
		}
	} else if !utf8.Valid(body) {
		return nil, fmt.Errorf("%d: response has no charset and is not UTF-8", mmsi)
	}
	doc, err := html.Parse(decoded)
	if err != nil {
		return nil, fmt.Errorf("%d: %w", mmsi, err)
	}
	// The empty panel follows the table on both hit and miss pages. Requiring each result id exactly
	// once prevents the HTML parser's recovery, or duplicate fragments, from becoming a negative.
	complete, completeOK := htmlUniqueElementByID(doc, "emptySearchResultsPanel")
	countNode, countOK := htmlUniqueElementByID(doc, "searchResultsCount")
	table, tableOK := htmlUniqueElementByID(doc, "searchResults")
	if !completeOK || !countOK || !tableOK || complete.Data != "section" || table.Data != "table" {
		return nil, fmt.Errorf("%d: incomplete or ambiguous search results page", mmsi)
	}
	countPanel := htmlAncestorByID(countNode, "searchResultsPanel")
	if countPanel == nil || countPanel != htmlAncestorByID(table, "searchResultsPanel") ||
		countPanel.Parent != complete.Parent || !htmlPrecedesSibling(countPanel, complete) {
		return nil, fmt.Errorf("%d: unrelated search result elements", mmsi)
	}
	sections := htmlChildElements(table, "thead", "tbody", "tfoot")
	if len(sections) != 2 || sections[0].Data != "thead" || sections[1].Data != "tbody" {
		return nil, fmt.Errorf("%d: unrecognized search results table", mmsi)
	}
	headerRows := htmlChildElements(sections[0], "tr")
	if len(headerRows) != 1 {
		return nil, fmt.Errorf("%d: unrecognized search results header", mmsi)
	}
	headers := htmlChildElements(headerRows[0], "th", "td")
	if len(headers) == 0 {
		return nil, fmt.Errorf("%d: search results header missing", mmsi)
	}
	columns := map[string]int{}
	for i, header := range headers {
		name := htmlText(header)
		if _, duplicate := columns[name]; duplicate {
			return nil, fmt.Errorf("%d: duplicate search results column %q", mmsi, name)
		}
		columns[name] = i
	}
	mmsiColumn, mmsiOK := columns["MMSI"]
	nameColumn, nameOK := columns["Vessel name"]
	callSignColumn, callSignOK := columns["Call sign"]
	if !mmsiOK || !nameOK || !callSignOK {
		return nil, fmt.Errorf("%d: unrecognized search results columns", mmsi)
	}

	rows := htmlChildElements(sections[1], "tr")
	want := strconv.FormatUint(uint64(mmsi), 10)
	var match *isedShip
	for _, row := range rows {
		cells := htmlChildElements(row, "th", "td")
		if len(cells) != len(headers) {
			return nil, fmt.Errorf("%d: unrecognized search result row", mmsi)
		}
		if htmlText(cells[mmsiColumn]) != want {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("%d: duplicate search results", mmsi)
		}
		match = &isedShip{
			MMSI:     mmsi,
			Name:     htmlText(cells[nameColumn]),
			CallSign: htmlText(cells[callSignColumn]),
		}
	}
	count := htmlText(countNode)
	if match != nil {
		if count != "1 record found" || len(rows) != 1 {
			return nil, fmt.Errorf("%d: contradictory search results", mmsi)
		}
		if match.Name == "" {
			return nil, isedBadRecord(mmsi, "search result has no vessel name")
		}
		if strings.ContainsRune(match.Name, utf8.RuneError) || strings.ContainsRune(match.CallSign, utf8.RuneError) {
			return nil, isedBadRecord(mmsi, "search result contains invalid text")
		}
		return match, nil
	}
	if len(rows) != 0 {
		return nil, fmt.Errorf("%d: search results did not contain the requested MMSI", mmsi)
	}
	if count != "No records found" {
		return nil, fmt.Errorf("%d: search results did not confirm an empty result", mmsi)
	}
	return &isedShip{MMSI: mmsi}, nil
}

func htmlUniqueElementByID(n *html.Node, id string) (*html.Node, bool) {
	var found *html.Node
	count := 0
	var countMatches func(*html.Node)
	countMatches = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if a.Key == "id" && a.Val == id {
					count++
					if count == 1 {
						found = n
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			countMatches(c)
		}
	}
	found = nil
	countMatches(n)
	return found, count == 1
}

func htmlAncestorByID(n *html.Node, id string) *html.Node {
	for n = n.Parent; n != nil; n = n.Parent {
		if n.Type != html.ElementNode {
			continue
		}
		for _, a := range n.Attr {
			if a.Key == "id" && a.Val == id {
				return n
			}
		}
	}
	return nil
}

func htmlPrecedesSibling(first, second *html.Node) bool {
	for n := first.NextSibling; n != nil; n = n.NextSibling {
		if n == second {
			return true
		}
	}
	return false
}

func htmlFirstElement(n *html.Node, name string) *html.Node {
	if n == nil {
		return nil
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == name {
			return c
		}
		if found := htmlFirstElement(c, name); found != nil {
			return found
		}
	}
	return nil
}

func htmlChildElements(n *html.Node, names ...string) []*html.Node {
	if n == nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && wanted[c.Data] {
			out = append(out, c)
		}
	}
	return out
}

func htmlText(n *html.Node) string {
	var b strings.Builder
	var visit func(*html.Node)
	visit = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			visit(c)
		}
	}
	visit(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

// ---- the store ----

// setISED stores one answer, found or empty.
func (s *store) setISED(v *isedShip, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ised (mmsi, name, callsign, checked_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (mmsi) DO UPDATE SET name = excluded.name, callsign = excluded.callsign, checked_at = excluded.checked_at`,
		v.MMSI, v.Name, v.CallSign, at.UnixMilli())
	return err
}

// deferISED keeps a malformed record out of the next rounds without treating it as a confirmed miss.
// An existing good registration stays available while the record waits for its shorter retry.
func (s *store) deferISED(mmsi uint32, retryAt time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ised (mmsi, name, callsign, checked_at) VALUES (?, '', '', ?)
		ON CONFLICT (mmsi) DO UPDATE SET checked_at = excluded.checked_at`, mmsi, retryAt.UnixMilli())
	return err
}

// isedByMMSI is the stored answers with a record, among the given MMSIs.
func (s *store) isedByMMSI(mmsis []uint32) (map[uint32]*isedShip, error) {
	out := map[uint32]*isedShip{}
	if len(mmsis) == 0 {
		return out, nil
	}
	args := make([]any, len(mmsis))
	for i, m := range mmsis {
		args[i] = m
	}
	rows, err := s.db.Query(`SELECT mmsi, name, callsign, checked_at FROM ised
		WHERE name != '' AND mmsi BETWEEN 316000000 AND 316999999 AND mmsi IN (?`+
		strings.Repeat(",?", len(mmsis)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		v := &isedShip{}
		if err := rows.Scan(&v.MMSI, &v.Name, &v.CallSign, &v.checkedAt); err != nil {
			return nil, err
		}
		out[v.MMSI] = v
	}
	return out, rows.Err()
}

// isedDueSQL is the round's due query: the nine-digit Canadian ship identities the network has heard
// that were never asked about, or not
// in a season, most recently heard first. Shorter group and coast identities need leading zeroes the
// numeric vessel record does not retain, and the public form accepts nine-digit ship MMSIs.
const isedDueSQL = `SELECT v.mmsi FROM vessels v LEFT JOIN ised i ON i.mmsi = v.mmsi
	WHERE v.flag = 'CA' AND v.kind = 'vessel' AND v.mmsi BETWEEN 316000000 AND 316999999
		AND (i.mmsi IS NULL OR i.checked_at < ?)
	ORDER BY v.seen DESC, v.mmsi LIMIT 2000`

func (s *store) isedDue(ctx context.Context, cutoff time.Time) ([]uint32, error) {
	rows, err := s.db.QueryContext(ctx, isedDueSQL, cutoff.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uint32
	for rows.Next() {
		var m uint32
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---- lookup and rounds ----

// isedOf is the stored registry answer for each MMSI that has one, for callers that have already
// checked the flag. A failed read costs the particulars, never the answer they ride on.
func (p *Pipeline) isedOf(mmsis ...uint32) map[uint32]*isedShip {
	if p.store == nil {
		return nil
	}
	out, err := p.store.isedByMMSI(mmsis)
	if err != nil {
		log.Printf("ised: %v", err)
		return nil
	}
	return out
}

// loadISEDStats reads what the rounds have stored, so /metrics reports it from boot and with the
// rounds off.
func (p *Pipeline) loadISEDStats() error {
	var n int64
	if err := p.store.db.QueryRow(`SELECT count(*) FROM ised WHERE name != '' AND mmsi BETWEEN 316000000 AND 316999999`).Scan(&n); err != nil {
		return err
	}
	p.ised.ships.Store(n)
	return nil
}

// runISED asks about the due vessels after each hourly check, as the PSIX backfill does.
func (p *Pipeline) runISED(endpoint string) {
	time.Sleep(6 * time.Minute) // after the boot flush and the other syncs' first requests
	for {
		p.backfillISED(time.Now().UTC(), endpoint, time.Hour)
		time.Sleep(time.Hour)
	}
}

// backfillISED asks about the vessels that are due, one at a time, until none are left or budget runs
// out. Service failures wait for the next round. A malformed individual record waits a day, while a
// bounded run can advance past it without either starving older vessels or treating it as a miss.
func (p *Pipeline) backfillISED(now time.Time, endpoint string, budget time.Duration) (n int) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	due, err := p.store.isedDue(ctx, now.Add(-isedRecheck))
	if err != nil {
		log.Printf("ised: %v", err)
		return 0
	}
	defer func() {
		if n == 0 {
			return
		}
		// Recount on every exit after a write. A recheck can replace a positive answer with an
		// empty one, and a later failure or the round budget must not leave the gauge stale.
		if err := p.loadISEDStats(); err != nil {
			log.Printf("ised: %v", err)
		}
		log.Printf("ised: checked %d Canadian vessels", n)
	}()
	failed, recordFailures := 0, 0
	for i, mmsi := range due {
		if i > 0 {
			select {
			case <-time.After(isedPause):
			case <-ctx.Done():
				return n
			}
		}
		v, err := fetchISED(ctx, endpoint, mmsi)
		if err == nil {
			err = p.store.setISED(v, now)
		}
		if err != nil {
			p.ised.failures.Add(1)
			log.Printf("ised: %v", err)
			var recordErr *isedRecordError
			if errors.As(err, &recordErr) {
				retryAt := now.Add(-(isedRecheck - isedRecordRetry))
				if deferErr := p.store.deferISED(mmsi, retryAt); deferErr == nil {
					failed = 0
					recordFailures++
					if recordFailures >= isedRecordFailuresPerRound {
						return n
					}
					continue
				} else {
					log.Printf("ised: defer %d: %v", mmsi, deferErr)
				}
			}
			if failed++; failed >= isedFailuresInARow {
				return n
			}
			continue
		}
		failed = 0
		n++
		p.ised.checked.Add(1)
	}
	return n
}

// isedSearchPage is the public search form the data comes from, for the credit. It is stable across
// vessels; a reader pastes the MMSI to inspect an individual result.
const isedSearchPage = "https://ised-isde.canada.ca/mmsi-ismm/forms/public/ship/view/search-criteria?lang=en"
