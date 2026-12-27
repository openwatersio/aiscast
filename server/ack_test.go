package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The ack says how many of the sentences it took could not be read, and n still counts every one it took: a client
// sends whatever is past n again.
func TestAckCountsSentencesThatCouldNotBeRead(t *testing.T) {
	p, kid, key := accountPipeline(t)
	s := newEchoServer(t, p)
	c := s.dial("/v1/stream", signedToken(t, key, personalClaims(kid, "ed25519:a", time.Now())))
	nextFrame(t, s.ctx, c) // welcome

	badChecksum := strings.Replace(docsTestSentence, "*3D", "*00", 1)
	const part1 = "!AIVDM,2,1,4,A,55O0W7`00001L@gCWGA2uItLth@DqtL5@F22220j1h742t0Ht0000000,0*08"
	const part2 = "!AIVDM,2,2,4,A,000000000000000,2*20"
	stale := fmt.Sprintf("c:%d", time.Now().Add(-time.Hour).Unix())
	stale = `\` + nmeaSentence(stale)[1:] + `\` + docsTestSentence

	for _, tc := range []struct {
		name      string
		replay    bool
		nmea      []string
		undecoded float64
	}{
		{"a readable sentence", false, []string{docsTestSentence}, 0},
		{"a bad checksum", false, []string{badChecksum}, 1},
		{"text that is not NMEA", false, []string{"hello"}, 1},
		{"a blank string", false, []string{""}, 1},
		{"NMEA that is not AIS", false, []string{"$GPGLL,3723.2475,N,12158.3416,W,161229.487,A,A*41"}, 1},
		{"a payload that is no AIS message", false, []string{nmeaSentence("AIVDM,1,1,,A,0,0")}, 1},
		{"a fragment number past the count", false, []string{nmeaSentence("AIVDM,2,3,5,A,000000,0")}, 1},
		{"fragment number zero", false, []string{nmeaSentence("AIVDM,2,0,5,A,000000,0")}, 1},
		{"a single sentence numbered zero", false, []string{nmeaSentence("AIVDM,1,0,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0")}, 1},
		{"no fragments", false, []string{nmeaSentence("AIVDM,0,0,5,A,000000,0")}, 1},
		{"the most fragments a message has", false, []string{nmeaSentence("AIVDM,9,1,5,A,000000,0")}, 0},
		{"more fragments than a message has", false, []string{nmeaSentence("AIVDM,10,1,5,A,000000,0")}, 1},
		{"an empty payload", false, []string{nmeaSentence("AIVDM,1,1,,A,,0")}, 1},
		{"some of each", false, []string{docsTestSentence, badChecksum, docsTestSentence, "hello"}, 2},
		{"a fragment waiting for the rest", false, []string{part1}, 0},
		{"the rest of it", false, []string{part2}, 0},
		{"a multipart message that is no AIS message", false, []string{nmeaSentence("AIVDM,2,1,6,A,0,0"), nmeaSentence("AIVDM,2,2,6,A,0,0")}, 1},
		{"a placeholder MMSI, read and then dropped", false, []string{ownSentence(p, posReport(123456789, 41.5, -70.6))}, 0},
		{"a backlog too old to emit", true, []string{stale}, 0},
		{"no sentences", false, []string{}, 0},
	} {
		frame, _ := json.Marshal(map[string]any{"type": "publish", "replay": tc.replay, "nmea": tc.nmea})
		s.send(c, string(frame))
		m := nextFrame(t, s.ctx, c)
		if m["type"] != "ack" || m["n"] != float64(len(tc.nmea)) || m["undecoded"] != tc.undecoded {
			t.Errorf("%s: %v, want n %d and undecoded %v", tc.name, m, len(tc.nmea), tc.undecoded)
		}
	}
	if got := p.stats.replayed.Load(); got != 1 {
		t.Errorf("%d sentences withheld as old, want 1", got)
	}
}

// A shutdown that has just begun turns sentences away. The ack leaves them out of n, so a publisher that reads n keeps
// them for the next process.
func TestAckLeavesOutSentencesAShutdownTurnedAway(t *testing.T) {
	p, kid, key := accountPipeline(t)
	s := newEchoServer(t, p)
	c := s.dial("/v1/stream", signedToken(t, key, personalClaims(kid, "ed25519:a", time.Now())))
	nextFrame(t, s.ctx, c) // welcome
	p.closing.Store(true)  // closeArchives, before it takes the lock that would hold the sentences until exit
	s.send(c, `{"type":"publish","nmea":["`+docsTestSentence+`","`+docsTestSentence+`"]}`)
	if m := nextFrame(t, s.ctx, c); m["type"] != "ack" || m["n"] != 0.0 || m["undecoded"] != 0.0 {
		t.Errorf("%v, want n 0 and undecoded 0", m)
	}
}
