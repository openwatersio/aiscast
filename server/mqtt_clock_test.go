package main

import (
	"fmt"
	"testing"
	"time"
)

// Two stations hear one transmission 200 ms apart. Switching either (or both)
// to JSON must not turn a clock difference into a second transmission.
func TestMQTTClockDuplicate(t *testing.T) {
	for _, mode := range []string{"plain", "jsonSecond", "jsonFirst", "both"} {
		for _, delta := range []int{-31, -15, -5, 0, 5, 15, 31} {
			t.Run(fmt.Sprintf("%s_%+ds", mode, delta), func(t *testing.T) {
				p := testPipeline(t)
				dir := t.TempDir()
				p.arch = newArchive(dir, nil)
				live := p.subscribe()
				now := time.Date(2027, 1, 2, 12, 59, 59, 900000000, time.UTC)
				for i, src := range []string{"station:first", "station:second"} {
					ts := now.Add(time.Duration(i) * 200 * time.Millisecond)
					if mode == "both" || i == 0 && mode == "jsonFirst" || i == 1 && mode == "jsonSecond" {
						offset := time.Duration(delta) * time.Second
						if mode == "both" && i == 1 {
							offset = -offset
						}
						clock := ts.Add(offset)
						stamp := fmt.Sprintf(`"rxuxtime":%.3f`, float64(clock.UnixMilli())/1000)
						if i == 0 {
							stamp += fmt.Sprintf(`,"rxtime":%q`, clock.Format("20060102150405.000"))
						}
						line := fmt.Sprintf(`{"class":"AIS","device":"AIS-catcher",%s,"signalpower":-22.5,"nmea":[%q]}`, stamp, sentence)
						m, ok := mqttCatcher([]byte(line))
						if !ok {
							t.Fatal("fixture was rejected")
						}
						p.ingestMQTTCatcher(src, ts, m)
						h := p.receivers.bySource[src].Hours
						if len(h) != 1 || !h[0].From.Equal(ts.Truncate(time.Hour)) || h[0].Messages != 1 || h[0].SignalSamples != 1 {
							t.Fatalf("bad measurements for %s: %+v", src, h)
						}
					} else {
						p.Ingest(Reception{Source: src, Station: src, RecvTime: ts, Body: sentence, Published: true})
					}
				}
				p.closeArchives()
				rp := testPipeline(t)
				replayed := rp.subscribe()
				if n, err := replayReaders(rp, allReaders(t, dir), now.Add(time.Minute), nil); err != nil || n != 2 {
					t.Fatalf("replayed %d receptions: %v", n, err)
				}
				for name, sub := range map[string]*subscriber{"live": live, "replay": replayed} {
					if got := len(sub.ch); got != 1 {
						t.Fatalf("%s delivered %d events for one transmission", name, got)
					}
					ev := <-sub.ch
					if !ev.Time.Equal(now) || !ev.RecvTime.Equal(now) || ev.Station != "station:first" {
						t.Fatalf("%s used wrong first arrival: %+v", name, ev)
					}
				}
			})
		}
	}
}

// HTTP batches and previously stored envelopes keep their original clock policy.
func TestMQTTClockPreservesArchivedSourceTime(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, delta := range []time.Duration{-15 * time.Second, -31 * time.Second} {
		src := "station:old"
		stamp := now.Add(delta)
		body := fmt.Sprintf(`{"msgs":[{"rxtime":%q,"nmea":[%q]}]}`, stamp.Format("20060102150405"), sentence)
		p := testPipeline(t)
		sub := p.subscribe()
		if err := dispatch(p, src, Reception{Source: src, Station: src, RecvTime: now, Body: body}); err != nil {
			t.Fatal(err)
		}
		want := stamp
		if delta < -maxSkew {
			want = now
		}
		if len(sub.ch) != 1 || !(<-sub.ch).Time.Equal(want) {
			t.Errorf("archived source skew %s: want %s", delta, want)
		}
	}
}

// A delayed publication is indistinguishable from a new untagged reception.
// Deduplication must use the same ten-second boundary as plain MQTT, even if
// a retransmission still carries its original receiver timestamp.
func TestMQTTClockDelayedDelivery(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, delay := range []time.Duration{9 * time.Second, 10 * time.Second, 15 * time.Second} {
		p := testPipeline(t)
		sub := p.subscribe()
		p.Ingest(Reception{Source: "station:first", Station: "station:first", Body: sentence, Published: true, RecvTime: now})
		m, ok := mqttCatcher([]byte(fmt.Sprintf(radioJSON, now.Unix())))
		if !ok {
			t.Fatal("bad fixture")
		}
		p.ingestMQTTCatcher("station:late", now.Add(delay), m)
		want := 1
		if delay >= 10*time.Second {
			want = 2
		}
		if len(sub.ch) != want {
			t.Errorf("delay %v got %d events, want %d", delay, len(sub.ch), want)
		}
	}
}
