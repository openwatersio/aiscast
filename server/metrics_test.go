package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestMetrics(t *testing.T) {
	p := testPipeline(t)
	srv := httptest.NewServer(httpHandler(p))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	get := func(path string) string {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	// The fan-out counter moves after the write returns, so the client can read the event first.
	waitFor := func(lines ...string) {
		t.Helper()
		var m string
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			m = get("/metrics")
			missing := false
			for _, l := range lines {
				missing = missing || !strings.Contains(m, l+"\n")
			}
			if !missing {
				return
			}
		}
		for _, l := range lines {
			if !strings.Contains(m, l+"\n") {
				t.Errorf("/metrics lacks %q", l)
			}
		}
	}

	get("/v1/vessels?bbox=49,0,50,1")
	get("/nope")

	// The upgrade goes through the status-recording wrapper, so this also checks it still hijacks.
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, _, err := c.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}
	if err := wsWriteJSON(ctx, c, v1Frame{Type: "subscribe"}); err != nil {
		t.Fatal(err)
	}
	waitFor(`aiscast_websocket_streams{protocol="v1",compression="enabled"} 1`)
	p.Ingest(Reception{Source: "t", Station: "t", RecvTime: time.Now(), Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
	_, msg, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}

	waitFor(
		`aiscast_http_requests_total{route="/v1/vessels",status="200"} 1`,
		`aiscast_http_requests_total{route="other",status="404"} 1`,
		`aiscast_http_request_duration_seconds_count{route="/v1/vessels"} 1`,
		`aiscast_http_request_duration_seconds_bucket{route="/v1/vessels",le="+Inf"} 1`,
		`aiscast_http_request_duration_seconds_count{route="/mcp"} 0`,
		`aiscast_streams{protocol="v1",tier="admin"} 1`, // INSECURE_NO_AUTH in tests: a tokenless socket is admin
		`aiscast_streams{protocol="mqtt",tier="feeder"} 0`,
		`aiscast_websocket_streams{protocol="v0",compression="disabled"} 0`,
		`aiscast_websocket_streams{protocol="v1",compression="enabled"} 1`,
		`aiscast_websocket_streams{protocol="nmea",compression="enabled"} 0`,
		`aiscast_fanout_sends_total{protocol="v1"} 1`,
		fmt.Sprintf(`aiscast_fanout_bytes_total{protocol="v1"} %d`, len(msg)),
		`aiscast_fanout_sends_total{protocol="v0"} 0`,
		fmt.Sprintf("process_start_time_seconds %d", bootTime.Unix()),
		fmt.Sprintf("aiscast_build_info{revision=%q,go_version=%q} 1", buildRevision, runtime.Version()),
	)
	m := get("/metrics")
	for _, prefix := range []string{"process_cpu_seconds_total ", "go_goroutines ", `aiscast_source_delay_seconds{source="t",quantile="0.99"} `} {
		if !strings.Contains(m, "\n"+prefix) {
			t.Errorf("/metrics lacks %q", prefix)
		}
	}

	c.Close(websocket.StatusNormalClosure, "")
	waitFor(
		`aiscast_streams{protocol="v1",tier="admin"} 0`,
		`aiscast_websocket_streams{protocol="v1",compression="enabled"} 0`,
		`aiscast_http_requests_total{route="/v1/stream",status="101"} 1`,
	)

	plain, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plain.Read(ctx); err != nil { // welcome
		t.Fatal(err)
	}
	waitFor(`aiscast_websocket_streams{protocol="v1",compression="disabled"} 0`)
	wsWriteJSON(ctx, plain, v1Frame{Type: "subscribe"})
	waitFor(`aiscast_websocket_streams{protocol="v1",compression="disabled"} 1`)
	wsWriteJSON(ctx, plain, v1Frame{Type: "unsubscribe"})
	waitFor(`aiscast_websocket_streams{protocol="v1",compression="disabled"} 0`)
	plain.Close(websocket.StatusNormalClosure, "")
	waitFor(`aiscast_http_requests_total{route="/v1/stream",status="101"} 2`)

	v0, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v0/stream", &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatal(err)
	}
	wsWriteJSON(ctx, v0, map[string]any{"APIKey": "test", "BoundingBoxes": [][][]float64{{{-90, -180}, {90, 180}}}})
	if _, _, err := v0.Read(ctx); err != nil { // subscription confirmation
		t.Fatal(err)
	}
	waitFor(`aiscast_websocket_streams{protocol="v0",compression="enabled"} 1`)
	v0.Close(websocket.StatusNormalClosure, "")
	waitFor(`aiscast_websocket_streams{protocol="v0",compression="enabled"} 0`)

	nmea, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/nmea", &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(`aiscast_websocket_streams{protocol="nmea",compression="enabled"} 1`)
	nmea.Close(websocket.StatusNormalClosure, "")
	waitFor(`aiscast_websocket_streams{protocol="nmea",compression="enabled"} 0`)
}

func TestTierOf(t *testing.T) {
	cases := map[string]*Claims{
		"anonymous": anonymousClaims("192.0.2.1"),
		"personal":  {Role: "personal"},
		"feeder":    {Role: "personal", Feeder: true},
		"partner":   {Role: "partner"},
		"other":     {Role: "mystery"},
	}
	for want, c := range cases {
		if got := tierOf(c); got != want {
			t.Errorf("%+v: tier %q, want %q", c, got, want)
		}
	}
}

// /metrics carries the garbage collector's cost, which the record mirror adds to.
func TestRuntimeMetrics(t *testing.T) {
	p := testPipeline(t)
	w := httptest.NewRecorder()
	p.serveMetrics(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, m := range runtimeMetrics {
		if !regexp.MustCompile(`(?m)^` + m.name + ` [0-9.e+-]+$`).MatchString(w.Body.String()) {
			t.Errorf("no %s sample in /metrics", m.name)
		}
	}
}
