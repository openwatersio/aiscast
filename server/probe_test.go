package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProbe(t *testing.T) {
	if !anonymousClaims("x").allowsArea(probeBoxes) {
		t.Fatal("probe boxes exceed the anonymous area cap")
	}
	p := testPipeline(t)
	p.probeKey = newProbeKey()
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	p.probeLast.Store(time.Now().Add(-3 * time.Minute).Unix())
	if rr := httptest.NewRecorder(); true {
		p.serveHealth(rr, httptest.NewRequest("GET", "/health", nil))
		if rr.Code != 503 || !strings.Contains(rr.Body.String(), "subscribers") {
			t.Fatalf("stale probe: %d %s", rr.Code, rr.Body)
		}
	}
	saved := probeBoxes
	probeBoxes = []bbox{{-90, -180, 90, 180}}
	defer func() { probeBoxes = saved }()
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			open := 0
			for k, n := range p.streams.snapshot() {
				if k[0] == "v1" {
					open += n
				}
			}
			if open == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("probe stream slot was not released")
	}()
	go p.probeOnce(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
		p.Ingest(Reception{Source: "t", Station: "t", RecvTime: time.Now(), Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
		rr := httptest.NewRecorder()
		p.serveHealth(rr, httptest.NewRequest("GET", "/health", nil))
		if rr.Code == 200 {
			if got := p.streams.websocketSnapshot()[[2]string{"v1", "disabled"}]; got != 0 {
				t.Fatalf("probe counted as external compression adoption: %d", got)
			}
			return
		}
	}
	t.Fatal("probe never received an event")
}
