package main

import (
	"testing"
	"time"
)

// A UDP sender a token relays is filed apart from the token's own station whatever the token's role: a listed node
// keeps each sender apart, and any other token gets one station for them all.
func TestRelayedUDPIsFiledApart(t *testing.T) {
	for _, c := range []struct {
		stations     bool
		tag, station string
	}{
		{true, "udp:abc", "peer:mldsa44:n/udp:abc"},
		{true, "mmsi:368168720", "peer:mldsa44:n/mmsi:368168720"},
		{false, "udp:abc", "peer:mldsa44:n"},
	} {
		p := testPipeline(t)
		s := p.subscribe()
		now := time.Now()
		p.Ingest(Reception{Source: "station:mldsa44:n", Station: "station:mldsa44:n", RecvTime: now, Published: true, Stations: c.stations, Body: tagLine(c.tag, now, "!AIVDM,1,1,,A,15NJ5cPP00o?8pHG8CpSWwvP2<1h,0*6E")})
		select {
		case ev := <-s.ch:
			if ev.Source != "peer:mldsa44:n" || ev.Station != c.station {
				t.Errorf("%+v: filed as %s %s", c, ev.Source, ev.Station)
			}
		case <-time.After(time.Second):
			t.Errorf("%+v: no event", c)
		}
		p.unsubscribe(s)
	}
}
