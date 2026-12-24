// aiscast: AIS ingest → dedupe → decode → bbox fan-out, aisstream.io-compatible at /v0/stream.
package main

import (
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// The listeners' addresses when ADDR and UDP_ADDR are unset: loopback, so a server takes no connection from a
// network its operator did not name. IPv4 only, as every local client of the server dials.
const (
	defaultAddr    = "127.0.0.1:8080"
	defaultUDPAddr = "127.0.0.1:10110"
)

// upstreamOn is whether the keyless upstream named by its setting is pulled: only when set to 1.
func upstreamOn(setting string) bool { return os.Getenv(setting) == "1" }

// usageEvery spaces the usage counter writes. Shutdown writes the file too, so a deploy loses nothing, and
// a crash loses at most this much of the counters.
const usageEvery = time.Minute

func main() {
	if _, set := os.LookupEnv("ALLOW_ANON"); set { // set to anything, nothing included: the name is gone
		log.Fatal("ALLOW_ANON is not a setting. INSECURE_NO_AUTH=1 turns authentication off for local development; ANONYMOUS_ACCESS=off refuses requests with no token.")
	}
	if err := accessConflict(); err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "replay":
			runReplay(os.Args[2:])
			return
		case "convert-receptions":
			runConvertReceptions(os.Args[2:])
			return
		case "clickhouse-cleanup":
			runClickHouseCleanup()
			return
		case "rebuild-positions-1m":
			runRebuildPositions1m(os.Args[2:])
			return
		case "source-overlap":
			runSourceOverlap(os.Args[2:])
			return
		case "sweep":
			runSweep()
			return
		}
	}
	if err := archiveOffConflict(); err != nil {
		log.Fatal(err)
	}
	portHost := os.Getenv("STATION_UDP_HOST")
	portLo, portHi, err := stationPortRange(portHost, env("STATION_UDP_PORTS", defaultStationPorts))
	if err != nil {
		log.Fatal(err)
	}
	if s := os.Getenv("STATION_SALT"); s != "" {
		stationSalt = []byte(s)
	} else {
		path := filepath.Join(filepath.Dir(env("NODE_KEY", "node.key")), "station.salt")
		if salt, err := loadStationSalt(path); err != nil {
			log.Printf("station salt: %v; UDP station ids change on restart", err)
		} else {
			stationSalt = salt
		}
	}
	arch := newArchive(archiveDir(), s3FromEnv())
	if arch.dir == "" {
		log.Printf("keeping no raw archive, so nothing received can be replayed (ARCHIVE_DIR names a directory for one)")
	}
	go arch.sweepLoop() // reclaim what the bucket already has; slow, so it must not hold up ingest
	p := newPipeline(arch)
	p.auth.startEntitlements()
	p.access = newAccessArchive(accessDir(), accessStoreFromEnv())
	if _, err := os.Stat("access"); p.access.dir == "" && err == nil && os.Getenv("ACCESS_DIR") == "" {
		log.Printf("keeping no access log, and ./access holds hours nothing will delete: set ACCESS_DIR=access to keep sweeping them, or remove the directory")
	}
	go p.access.sweepLoop()

	// The record restores the vessel cache, so a restart resumes the map the last process left. A record
	// that will not open costs the restored map and the lookups it serves, never live ingest or the stream:
	// the server runs without it, the feeds refill the map within minutes, and aiscast_store_up says so.
	if path := env("STORE", "aiscast.db"); path != "off" {
		st, err := openStore(path)
		if err == nil {
			if err = p.attachStore(st); err != nil {
				st.close()
			}
		}
		if err != nil {
			log.Printf("store: %v; running without the vessel record", err)
		} else {
			log.Printf("restored %d vessels from %s", p.vesselCount(), path)
			if err := p.names.attach(st); err != nil {
				log.Printf("stations: %v; station names will not survive a restart", err)
			}
			go runForgetPortCallers(st.db)
			if portHost != "" {
				if p.ports, err = newStationPorts(portHost, portLo, portHi, st.db); err != nil {
					log.Printf("station ports: %v", err)
				}
			}
			if os.Getenv("CLICKHOUSE_URL") != "" {
				p.vesselHistory = p.vesselHistoryFromClickHouse
				go p.runImport()
			}
			go p.runStore()
			if err := p.loadWikidataStats(); err != nil {
				log.Printf("wikidata: %v", err)
			}
			if env("WIKIDATA", "1") == "1" {
				p.wikidata.enabled.Store(true)
				go p.runWikidata(env("WIKIDATA_URL", wikidataSPARQL))
			}
			if err := p.loadUSCGStats(); err != nil {
				log.Printf("uscg: %v", err)
			}
			if env("USCG", "1") == "1" {
				p.uscg.enabled.Store(true)
				go p.runUSCG(env("USCG_URL", psixEndpoint))
			}
			if err := p.loadFiskeridirStats(); err != nil {
				log.Printf("fiskeridir: %v", err)
			}
			if env("FISKERIDIR", "1") == "1" {
				p.fiskeridir.enabled.Store(true)
				go p.runFiskeridir(env("FISKERIDIR_URL", fdirEndpoint))
			}
			if err := p.loadFCCStats(); err != nil {
				log.Printf("fcc: %v", err)
			}
			if env("FCC", "1") == "1" {
				p.fcc.enabled.Store(true)
				go p.runFCC(env("FCC_URL", fccEndpoint))
			}
			if err := p.loadTCStats(); err != nil {
				log.Printf("tc: %v", err)
			}
			if env("TC", "1") == "1" {
				p.tc.enabled.Store(true)
				go p.runTC(env("TC_URL", tcEndpoint))
			}
			if err := p.loadAMSAStats(); err != nil {
				log.Printf("amsa: %v", err)
			}
			if env("AMSA", "1") == "1" {
				p.amsa.enabled.Store(true)
				go p.runAMSA(env("AMSA_URL", amsaPage))
			}
			if err := p.loadISEDStats(); err != nil {
				log.Printf("ised: %v", err)
			}
			if env("ISED", "1") == "1" {
				go p.runISED(env("ISED_URL", isedEndpoint))
			}
			// Off unless asked for: only the production box speaks for openwaters.io.
			if os.Getenv("INDEXNOW") == "1" {
				p.indexNow.enabled.Store(true)
				go p.runIndexNow(env("INDEXNOW_URL", indexNowEndpoint), envInt("INDEXNOW_DAILY", indexNowDaily))
			}
			go p.runRecordCounts()
		}
	}
	dedupe := env("DEDUPE", "dedupe.json")
	if n, err := p.loadDedupe(dedupe); err == nil {
		log.Printf("restored %d dedupe entries from %s", n, dedupe)
	}
	bansState := env("BANS_STATE", "bans.json")
	if n, err := p.bans.load(bansState); err == nil {
		log.Printf("restored %d penalized or struck subjects from %s", n, bansState)
	} else if !os.IsNotExist(err) {
		log.Printf("bans: %v (strikes and penalties start empty)", err)
	}
	usage := env("USAGE", "vessels-usage.json")
	if err := p.loadUsage(usage); err == nil {
		log.Printf("restored usage counters from %s", usage)
	} else if !os.IsNotExist(err) {
		log.Printf("usage: %v (counters start empty)", err)
	}
	// Before any source starts, so every producer sees them: receive times taken at admission make
	// live processing order the raw archive's order, and AISHub snapshots are delivered paced.
	p.stampAtAdmission = true
	if os.Getenv("AISHUB_USERNAME") != "" {
		p.startAishubPacing(45 * time.Second)
	}
	if upstreamOn("KYSTVERKET") {
		go runTCPSource(p, "kystverket", env("KYSTVERKET_ADDR", "153.44.253.27:5631"))
	}
	if id := os.Getenv("BARENTSWATCH_CLIENT_ID"); id != "" {
		if secret := os.Getenv("BARENTSWATCH_CLIENT_SECRET"); secret == "" {
			log.Printf("BARENTSWATCH_CLIENT_SECRET unset: barentswatch upstream off")
		} else {
			go runBarentswatch(p, env("BARENTSWATCH_URL", "https://live.ais.barentswatch.no/v1/ais"), id, secret)
		}
	}
	if upstreamOn("DIGITRAFFIC") {
		go runDigitraffic(p, env("DIGITRAFFIC_URL", "wss://meri.digitraffic.fi:443/mqtt"))
	}
	if key := os.Getenv("AISSTREAM_API_KEY"); key != "" {
		subs, err := aisstreamSubscriptions(env("AISSTREAM_BBOX", aisstreamDefaultBoxes))
		if err != nil { // aisstream is best effort: a bad box turns it off, not the server
			log.Printf("AISSTREAM_BBOX: %v: aisstream upstream off", err)
		}
		url := env("AISSTREAM_URL", "wss://stream.aisstream.io/v0/stream")
		for _, sub := range subs {
			go runAisstream(p, url, key, sub)
		}
	}
	if addr := os.Getenv("AISHUB_FEED"); addr != "" { // reciprocity: our received stream to AISHub's assigned UDP port
		f, err := newUDPFeeder(addr)
		if err != nil {
			log.Fatalf("AISHUB_FEED: %v", err)
		}
		p.feeder = f
	}
	if u := os.Getenv("AISHUB_USERNAME"); u != "" {
		go runAishub(p, u, aishubInterval(os.Getenv("AISHUB_INTERVAL"))) // best effort, outside the health gate like aisstream
	}
	p.nodeSubs = parseNodeSubs(os.Getenv("NODE_SUBS"))
	p.auth.spared = p.nodeSubs
	if len(peers) == 0 {
		log.Printf("built with -tags nonetwork: not joining the network")
	} else if key, err := loadNodeKey(env("NODE_KEY", "node.key")); err != nil {
		log.Printf("NODE_KEY: %v; not joining the network", err)
	} else {
		log.Printf("node %s", nodeSub(key))
		if !noAuth { // local development stays off the network
			for _, pr := range peers {
				go runPeer(p, pr, key)
			}
		}
	}
	udpAddr := env("UDP_ADDR", defaultUDPAddr)
	udp, err := parseUDPAddrs(udpAddr)
	if err != nil {
		log.Fatal(err)
	}
	if portHost != "" {
		if err := stationPortsClear(udp, portLo, portHi); err != nil {
			log.Fatal(err)
		}
	}
	p.udp = udp
	for _, l := range p.udp {
		go runUDP(p, l)
	}
	if p.ports != nil {
		open, failed := p.openStationPorts()
		log.Printf("station ports: %d open, %d not", open, failed)
		go p.runStationPorts()
	} else if portHost != "" {
		log.Printf("station ports: off, and any assigned are closed: their assignments could not be read from the vessel record (STORE)")
	}
	if url := os.Getenv("CLICKHOUSE_URL"); url != "" {
		// Until runStationSeries reads the candidates back, or ownPendingMax passes without ClickHouse answering.
		p.stations.ownPending.Store(true)
		time.AfterFunc(ownPendingMax, func() { p.stations.ownPending.Store(false) })
		go p.runClickHouse(url)
		var sources []historySource
		if os.Getenv("MARINECADASTRE") != "" {
			sources = append(sources, marineCadastre(historyFrom("MARINECADASTRE_FROM")))
		}
		if os.Getenv("DMA") != "" {
			sources = append(sources, dma(historyFrom("DMA_FROM")))
		}
		// Restricted terms: only an explicit 1 turns it on, so a 0 or false cannot enable it.
		if upstreamOn("AISHUB_HISTORY") {
			if from, err := aishubHistoryFrom(); err != nil {
				log.Printf("history: %v; aishub:history does not load", err)
			} else {
				sources = append(sources, aishubHistory(from))
			}
		}
		if len(sources) > 0 {
			if loader, err := historyLoaderURL(url, os.Getenv("CLICKHOUSE_LOADER_URL")); err != nil {
				log.Printf("history: %v; archives do not load", err)
			} else {
				p.history = newHistoryStats(sources)
				go p.runHistory(loader, sources)
			}
		}
		p.coverage = newCoverageMap()
		go p.runCoverage()
		p.series.expected.Store(true)
		go p.runStationSeries()
		go p.runStatics()
	}
	go p.logStats()
	go p.runStationNames()
	go func() {
		for range time.Tick(time.Minute) {
			if err := p.bans.save(bansState, false); err != nil {
				log.Printf("bans: %v", err)
			}
		}
	}()
	go func() {
		for range time.Tick(usageEvery) {
			if err := p.saveUsage(usage); err != nil {
				log.Printf("usage: %v", err)
			}
		}
	}()
	go func() { // SIGTERM/SIGINT: close the open archive hours, save state, exit; the next process uploads the hours
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		log.Printf("shutting down")
		p.closeArchives() // state saves follow, so they see everything the archives saw
		if err := p.saveUsage(usage); err != nil {
			log.Printf("usage: %v", err)
		}
		if err := p.bans.save(bansState, true); err != nil {
			log.Printf("bans: %v (the next process forgets strikes and penalties since the last save)", err)
		}
		if err := p.saveDedupe(dedupe); err != nil {
			log.Printf("dedupe: %v (the next process may re-accept copies inside the window)", err)
		}
		if err := p.names.flush(); err != nil {
			log.Printf("station names: %v", err)
		}
		if p.ports != nil {
			if err := p.ports.save(true); err != nil {
				log.Printf("station ports: %v", err)
			}
		}
		if err := p.closeStore(); err != nil {
			log.Printf("store: %v", err)
		}
		if err := p.drainClickHouse(); err != nil {
			log.Printf("clickhouse: %v", err)
		}
		os.Exit(0)
	}()

	// net/http/pprof registers on the default mux, which only this listener serves; the public mux never has it.
	if a := env("PPROF_ADDR", "127.0.0.1:6060"); a != "off" {
		go func() { log.Printf("pprof: %v", http.ListenAndServe(a, nil)) }()
	}

	addr := env("ADDR", defaultAddr)
	log.Printf("listening on %s (udp %s)", addr, udpAddr)
	p.probeKey = newProbeKey()
	go p.runProbe(probeURL(addr))
	log.Fatal(http.ListenAndServe(addr, httpHandler(p)))
}

// routes is the HTTP surface; openapi_test.go checks it against openapi.json, so a new endpoint fails the
// build until the document mentions it.
func routes(p *Pipeline) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/v0/stream":                     p.serveV0,
		"/v1/stream":                     p.serveV1,
		"/v1/receive":                    p.serveReceive,
		"/v1/keys":                       p.serveKeys,
		"/v1/udp-port":                   p.serveUDPPort,
		"/v1/nmea":                       p.serveNMEA,
		"/v1/stations":                   p.api(corsHeaders, p.serveStations),
		"/v1/stations/":                  p.api(corsHeaders, p.serveStations),
		"/v1/vessels":                    p.apiBudget(corsHeaders, vesselsBudget, p.serveVessels),
		"/v1/vessels/{mmsi}":             p.api(corsHeaders, p.serveVessel),
		"/v1/vessels/{mmsi}/track":       p.apiBudget(corsHeaders, trackBudget, p.serveTrack),
		"/v1/vessels/tiles.json":         p.api(corsHeaders, p.serveTileJSON),
		"/v1/vessels/tiles/{z}/{x}/{y}":  p.serveVesselTile,
		"/v1/coverage/tiles.json":        p.api(corsHeaders, p.serveCoverageTileJSON),
		"/v1/coverage/tiles/{z}/{x}/{y}": p.serveCoverageTile,
		"/v1/stats":                      p.api(corsHeaders, p.serveStats),
		"/mcp":                           p.api(mcpHeaders, p.serveMCP),
		"/health":                        p.serveHealth,
		"/metrics":                       p.serveMetrics,
		"/robots.txt":                    serveRobots,
		"/sitemap/vessels":               p.api(corsHeaders, p.serveVesselSitemap),
		"/openapi.json":                  p.api(corsHeaders, serveOpenAPI),

		"/v1/admin/stations/{station_id}/name": p.serveStationRename,
		"/v1/admin/bans":                       p.serveBans,
	}
}

func httpHandler(p *Pipeline) http.Handler {
	mux := http.NewServeMux()
	for pat, h := range routes(p) {
		mux.HandleFunc(pat, h)
	}
	// Permanent, so search engines credit openwaters.io/ais/ instead of indexing this root separately.
	mux.Handle("/{$}", http.RedirectHandler("https://openwaters.io/ais/", http.StatusMovedPermanently))
	return p.countRequests(mux)
}
