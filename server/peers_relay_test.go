package main

import (
	"testing"
	"time"
)

// A UDP sender a token relays is low trust whatever the token's role: a listed node keeps each sender apart, any
// other token gets one low-trust station, and neither touches the token's trusted station.
func TestRelayedUDPIsLowTrust(t *testing.T) {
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
			if ev.Source != "peer:mldsa44:n" || ev.Station != c.station || !ev.LowTrust {
				t.Errorf("%+v: filed as %s %s, low trust %v", c, ev.Source, ev.Station, ev.LowTrust)
			}
		case <-time.After(time.Second):
			t.Errorf("%+v: no event", c)
		}
		p.unsubscribe(s)
	}
}
