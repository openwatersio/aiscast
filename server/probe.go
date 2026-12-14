package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// The probe is a loopback /v1/stream subscriber. /health fails when it has received nothing for upstreamSilence,
// so a server that ingests fine but delivers nothing to subscribers (the aisstream failure mode) reads as down.
// Anonymous tier, so the boxes must stay under anonArea; Oslofjord/Skagerrak and the Gulf of Finland always have traffic.
var probeBoxes = []bbox{{57.5, 7, 60, 12}, {59, 21, 60.8, 30}}

// newProbeKey is the probe's credential for this process: random, never written anywhere, and worth only what a
// request with no token gets while anonymous access is on. The probe must reach the stream while ANONYMOUS_ACCESS is off, and its address cannot vouch for
// it: ADDR may be a private address, and behind a proxy that sets no X-Forwarded-For every client is loopback.
func newProbeKey() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "probe." + hex.EncodeToString(b)
}

// isProbe is whether tok is this process's probe key.
func (p *Pipeline) isProbe(tok string) bool {
	return p.probeKey != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(p.probeKey)) == 1
}

// probeClient dials this server directly. The default client would send the probe, key and all, through a proxy
// named by HTTP_PROXY whenever ADDR is not loopback.
var probeClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{Transport: tr}
}()

func probeURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		host = "127.0.0.1"
	}
	return "ws://" + net.JoinHostPort(host, port) + "/v1/stream"
}

func (p *Pipeline) runProbe(url string) {
	p.probeLast.Store(time.Now().Unix())
	for {
		time.Sleep(10 * time.Second) // let the listener come up; reconnects stay under wsConnectLimit
		p.probeOnce(context.Background(), url)
	}
}

func (p *Pipeline) probeOnce(ctx context.Context, url string) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: probeClient, HTTPHeader: http.Header{"Authorization": {"Bearer " + p.probeKey}}})
	if err != nil {
		log.Printf("probe: %v", err)
		return
	}
	defer c.CloseNow()
	if err := wsWriteJSON(ctx, c, v1Frame{Type: "subscribe", BBox: probeBoxes}); err != nil {
		return
	}
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			log.Printf("probe: %v", err)
			return
		}
		if bytes.Contains(data, []byte(`"type":"event"`)) {
			p.probeLast.Store(time.Now().Unix())
		}
	}
}
