package main

// Lookup by ENI, the eight-digit European number of an inland vessel. It resolves as an IMO does (imo.go), to the
// MMSIs whose inland static message reported it, but any tier may ask. An ENI is a string, since its leading
// zeros are part of it.

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// maxMMSIsPerENI caps the vessels one ENI answers with, as maxMMSIsPerIMO does for an IMO.
const maxMMSIsPerENI = maxMMSIsPerIMO

const eniRule = "eni must be eight digits"

// parseENIs reads eni=<eni>,<eni>,...
func parseENIs(q string) ([]string, string) {
	var out []string
	for _, f := range strings.Split(q, ",") {
		f = strings.TrimSpace(f)
		if !validENI(f) {
			return nil, eniRule
		}
		out = append(out, f)
	}
	return out, ""
}

// checkENIs is parseENIs' rule for a list already decoded from JSON.
func checkENIs(enis []string) string {
	for _, e := range enis {
		if !validENI(e) {
			return eniRule
		}
	}
	return ""
}

// resolveENIs is the vessels reporting each ENI, at most maxMMSIsPerENI each, most recently heard first. An ENI
// no vessel reports is absent. cut reports that the cap left vessels out.
func (p *Pipeline) resolveENIs(enis []string) (_ map[string][]record, cut bool, _ error) {
	out := map[string][]record{}
	if len(enis) == 0 {
		return out, false, nil
	}
	want := map[string]bool{}
	for _, e := range enis {
		want[e] = true
	}
	var recs []record
	if p.store != nil {
		// As resolveIMOs reads: the cache answers for the vessels the record has not caught up with, and the
		// record for the rest. The cache is read first, because a flush refreshes the mirror before it lets go
		// of its vessels, so none falls between the two reads.
		fresh := map[uint32]bool{}
		p.vmu.RLock()
		for _, set := range []map[uint32]struct{}{p.dirty, p.flushing} {
			for mmsi := range set {
				if v := p.vessels[mmsi]; v != nil && v.ENI != "" && !fresh[mmsi] {
					fresh[mmsi] = true
					if want[v.ENI] {
						recs = append(recs, record{mmsi: mmsi, v: v.state()})
					}
				}
			}
		}
		p.vmu.RUnlock()
		filed, err := p.store.find(recordQuery{enis: enis})
		if err != nil {
			return nil, false, err
		}
		for _, r := range filed {
			if !fresh[r.mmsi] {
				recs = append(recs, r)
			}
		}
	} else {
		p.vmu.RLock()
		for mmsi, v := range p.vessels {
			if v.ENI != "" && want[v.ENI] {
				recs = append(recs, record{mmsi: mmsi, v: v.state()})
			}
		}
		p.vmu.RUnlock()
	}
	slices.SortFunc(recs, func(a, b record) int {
		if c := b.v.Seen.Compare(a.v.Seen); c != 0 {
			return c
		}
		return cmp.Compare(a.mmsi, b.mmsi)
	})
	for _, r := range recs {
		if len(out[r.v.ENI]) < maxMMSIsPerENI {
			out[r.v.ENI] = append(out[r.v.ENI], r)
		} else {
			cut = true
		}
	}
	return out, cut, nil
}

// followENIs adds the vessels reporting enis to s. A subscription keeps no ENIs to follow a vessel that first
// reports one later, since a vessel's ENI is broadcast with the rest of its static data and does not appear
// after its first report.
func (p *Pipeline) followENIs(s *v1Sub, enis []string) error {
	if len(enis) == 0 {
		return nil
	}
	byENI, cut, err := p.resolveENIs(enis)
	if err != nil {
		return err
	}
	s.cut = s.cut || cut
	if s.mmsi == nil {
		s.mmsi = map[uint32]bool{}
	}
	for _, e := range enis {
		for _, r := range byENI[e] {
			s.mmsi[r.mmsi] = true
		}
	}
	return nil
}

var eniQueryPattern = regexp.MustCompile(`(?i)^ENI\s*(\d{8})$`)

// eniQuery reads a search for an ENI: "ENI 02103547" or "ENI02103547", any case, is explicit, and a bare eight
// digits may be one. Text that is no ENI, such as ENI 123, stays a name search.
func eniQuery(text string) (eni string, explicit bool) {
	if m := eniQueryPattern.FindStringSubmatch(text); m != nil {
		if validENI(m[1]) {
			return m[1], true
		}
		return "", false
	}
	if validENI(text) {
		return text, false
	}
	return "", false
}
