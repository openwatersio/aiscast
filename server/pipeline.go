package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BertoldVdb/go-ais"
	"github.com/BertoldVdb/go-ais/aisnmea"
	nmea "github.com/adrianmo/go-nmea"
)

// Reception is the immutable archive unit. MQTT JSON is minimized before storage (ingestMQTTCatcher).
type Reception struct {
	Source     string // kystverket, station:<sub>, udp:<hash>, mmsi:<n>
	Station    string // refined by TAG s: when present
	RecvTime   time.Time
	SourceTime time.Time // feeder-supplied, zero if none
	Body       string
	Buffered   bool // sender replays an offline backlog: sentences with a TAG time older than replayAge are archived, not emitted
	Published  bool // a /v1/stream publish or MQTT line, or one from a station's UDP port: replay must take the body as a line, never an AIS-catcher envelope
	// Stations: a volunteer's TAG s: that is a volunteer id names a receiver of its own (a node's stations),
	// filed as <source>/<s>, rather than a path inside one receiver.
	Stations bool
	// Synthesized: the sentence was built by the hub it came from, not received over VHF.
	Synthesized bool
	// Relayed: a node's hub served it live, so its TAG time is the event's however late; the vessel's stale check,
	// not replayAge, keeps an old one from overwriting a newer position.
	Relayed bool
}

// Event is one decoded AIS message after reassembly and dedupe.
type Event struct {
	ID          string
	Time        time.Time // canonical: validated source time, else receive time
	RecvTime    time.Time // when this copy arrived; Time can precede it by the source's claim
	Source      string
	Station     string
	Channel     byte // 'A' or 'B'
	Payload     []byte
	Packet      ais.Packet
	Type        string // go-ais struct name == aisstream MessageType
	MMSI        uint32
	Name        string // from vessel cache, untrimmed
	Lat, Lon    float64
	HasPos      bool
	PosAt       time.Time // when Lat, Lon was reported: Time, or earlier when the position is the vessel cache's
	Sentences   []string
	Synthesized bool
	Own         bool   // an own-ship sentence (!AIVDO): the sender reporting itself, not a reception
	Sender      string // the station before a UDP sender is relabeled by the MMSI it claims as its own; empty means Station
	rebuilt     bool   // from a non-NMEA source (BarentsWatch, Digitraffic, AISHub, aisstream), so near-duplicate in time = duplicate
	against     string // the other station whose position this report was judged an impossible jump from; none for a station's own jump
	unserved    bool   // kept out of history by the ClickHouse writer though not implausible to the stream: a stale report it does not believe
	Implausible bool   // position implying an impossible speed from the vessel's last; archived, not emitted
	Stale       bool   // older than the newest event already folded for the vessel; archived, not emitted

	// Each wire format is rendered on first use and shared by every subscriber after that; an event does
	// not change once it is broadcast.
	v0Once, v1Once, nmeaOnce sync.Once
	v0, v1, nmea             []byte
}

type subscriber struct {
	ch       chan *Event
	overflow atomic.Bool
	token    atomic.Pointer[string] // the subject of the token it opened with, for echoTest; nil gets no test reports
}

// opened records the token a stream belongs to. An anonymous caller has none: its subject is only its address.
func (s *subscriber) opened(c *Claims) {
	if c.Role != "anonymous" {
		s.token.Store(&c.Sub)
	}
}

type Pipeline struct {
	receivers *receivers   // live diagnostics only
	taps      atomic.Int32 // subscribers in subs that are not clients
	arch      *archive
	// access log: a line per HTTP request (access.go); no-op unless configured
	access        *archive
	trackUsage    bool
	accessDropped atomic.Int64 // lines dropped because the writer fell behind
	accessCapped  atomic.Int64 // subscriptions past subscriptionLogLimit
	codec         *ais.Codec

	mu      sync.Mutex         // ponytail: one lock around parse+dedupe; shard per station if it shows up in profiles
	encoder *aisnmea.NMEACodec // for synthesized events; has its own sequence counter
	codecs  map[string]*aisnmea.NMEACodec
	pending map[string][]fragment // per station, sequence id, and channel: fragment lines awaiting assembly
	ownOf   map[string]string     // UDP source → "mmsi:<n>" learned from its !AIVDO own-ship sentences
	// intake is the shutdown barrier. Every reception is archived raw and processed under the read
	// lock, and closeArchives takes the write lock, so once it holds it no reception is half
	// recorded (in ClickHouse's queue without its raw record, or the reverse) and none can start.
	intake           sync.RWMutex
	order            sync.Mutex // one reception at a time, in arrival order, as replay processes them (admit)
	stampAtAdmission bool       // live only, set before any producer starts: receive times are taken at admission
	// aishubPace hands each AISHub snapshot's events to deliverPaced, set before any source starts;
	// nil in replay and tests, where events broadcast directly. aishubBatch collects a snapshot's
	// events while it is ingested, under the ordering lock.
	aishubPace  chan []*Event
	aishubBatch []*Event
	closing     atomic.Bool

	seen       map[string]time.Time
	bad        map[string]badTx        // dedupe keys of transmissions the fold judged implausible, pruned with seen
	folding    map[string][]trackPoint // keys whose accepted copy is still folding, with the copies that arrived meanwhile
	fed        map[string]fedReport    // payloads of the rebuilt reports accepted within echoWindow, by when each arrived
	fedHW      time.Time               // newest arrival folded into fed; its prune cutoff
	seenHW     time.Time               // newest event time folded into seen; prune cutoff, so replay needs no wall clock
	replayGate time.Time               // replay warm-up: records received before this are state-building only, not written
	// anchorSeeds is where each vessel was last moving before a replay's lead-in, from positions_1m; nil live
	anchorSeeds map[uint32]*anchor
	nSeen       int

	vmu       sync.RWMutex
	nextSweep time.Time // reception time of the next vessel cache sweep; guarded by vmu
	vessels   map[uint32]*vessel
	cells     map[cellKey]map[uint32]*vessel // spatial index over vessels with a position; see vesselsIn
	tiles     tileCache                      // encoded vector tiles, shared for tileTTL (tiles.go)
	dirty     map[uint32]struct{}            // vessels folded since the last flush to the store; nil when none is attached
	flushing  map[uint32]struct{}            // the vessels a flush is writing, until the mirror holds them
	store     *store                         // the durable vessel record (store.go); nil in replay and tests that do not attach one
	coverage  *coverageMap                   // where there are vessel positions, from ClickHouse (coveragemap.go); nil without CLICKHOUSE_URL
	imports   importStats                    // the daily merge of ClickHouse's vessel history into the record (import.go)
	// vesselHistory reads the record import's pages (import.go); nil without ClickHouse or a record
	vesselHistory   func(ctx context.Context, after uint32, limit int) ([]historyRow, error)
	wikidata        wikidataStats              // the weekly sync of vessel particulars from Wikidata (wikidata.go)
	uscg            uscgStats                  // the weekly listing and backfill of US-flag vessels from PSIX (uscg.go)
	fiskeridir      fdirStats                  // the weekly sync of Norway's fishing vessel register (fiskeridir.go)
	fcc             fccStats                   // the weekly sync of FCC ship station licenses (fcc.go)
	tc              tcStats                    // the weekly sync of Transport Canada's vessel register (tc.go)
	amsa            amsaStats                  // the weekly sync of AMSA's list of registered ships (amsa.go)
	ised            isedStats                  // the on-demand rounds against ISED's Canadian MMSI registry (ised.go)
	indexNow        indexNowStats              // vessel pages submitted to IndexNow as recently placed vessels enter the sitemap (indexnow.go)
	ch              *chStore                   // history in ClickHouse (clickhouse.go); nil without CLICKHOUSE_URL or until it connects; guarded by vmu
	series          stationRollups             // the station series' figures, read at most once a minute (stationseries.go)
	details         stationDetails             // each station page's figures, read at most once a minute per station (stationseries.go)
	chMu            sync.Mutex                 // guards chQueue; taken after vmu when both are held
	chQueue         []trackPoint               // copies received since the last flush to ClickHouse; nil until it connects
	chOwn           map[ownKey]time.Time       // own-ship sightings since the last flush, the latest per key; nil until it connects
	chOwnClaimed    map[ownKey]map[uint32]bool // the vessels each station claimed as its own each hour it received them, keyed without mmsi, for maxOwnPerStation
	chOwnClaimHours map[int64]int              // how many claims chOwnClaimed holds for each hour, so pruning knows whether there is anything to scan for
	aishubStaticAt  map[uint32]int64           // the TIME of each vessel's AISHub row last noted for statics, guarded by chMu
	chStatics       map[staticKey]staticTimes  // static states since the last flush, first and last heard; nil until ClickHouse connects or without a statics writer
	chOwnHW         int64                      // the latest hour an own-ship message was received in, which claims older than its last hour are pruned against
	chOn            atomic.Bool                // ClickHouse is attached, so copies are worth building
	history         *historyStats              // historical archives loaded into ClickHouse (history.go); nil unless a source is on

	flushMu      sync.Mutex // one flush at a time, so the shutdown flush waits for the writer's
	storesClosed bool       // set by closeStore; flushes after it do nothing

	smu  sync.RWMutex
	subs map[*subscriber]struct{}

	auth         *verifier // issuer public keys for access tokens
	stations     *stationStats
	feeder       *udpFeeder      // optional: forward received (non-synthesized) events to an aggregator
	nodeSubs     map[string]bool // NODE_SUBS: token subs of the nodes served without stream limits
	blocked      map[string]bool // BLOCKED_STATIONS: station ids whose messages are dropped, for a sender no token can be revoked for
	udp          []*udpListener  // ingest sockets; /metrics counts datagrams per listener
	ports        *stationPorts   // a UDP port per station (station_ports.go); nil unless STATION_UDP_HOST is set
	trackVessels trackVessels    // vessels whose older history free callers are reading (track_vessels.go)
	last         atomic.Int64
	probeKey     string       // the loopback probe's credential; "" = no probe, so nothing matches it
	probeLast    atomic.Int64 // unix time of the last event the loopback probe received; 0 = probe not running
	rate         rateSample   // events/s over the last logStats interval; /v1/stats
	usage        usageCounters
	recordCounts atomic.Pointer[recordCounts] // the vessel record's counts, refreshed each minute; nil without a record
	lastBySource sync.Map                     // source → time.Time of last event; /metrics reads it
	delays       delayStats
	mcp          *mcpService // /mcp: the cache as tools for AI assistants
	streams      streamGauge // open streams by protocol and tier; /metrics
	requests     requestMetrics
	fanout       struct{ v0, v1, sse, nmea fanoutCounter }
	names        *stationNames
	renameAuth   stationRenameAuth
	mintKeys     mintBudget     // distinct keys given a token, per address
	refusals     refusalCounter // requests refused by a limit, by limit and tier
	turns        turns          // whose older-history read is under way, one per address and per token (historyTurn)
	historyReads chan struct{}  // full while HISTORY_READS free callers' older-history reads run (readTrack)
	bans         banTable       // strikes and penalties (bans.go)
	stats        struct {
		keysMinted, keysRefusedUnsigned                                                                                                                                            atomic.Int64 // personal-token mints, and requests refused for not being signed
		parseErr, decodeFail, dup, echoes, events, clientDrops, rateLimited, replayed, thinned, implausible, stale, blocked, longRangeYielded, pingTimeouts, invalidMMSI, testMMSI atomic.Int64
		bySource                                                                                                                                                                   sync.Map // source → *counterT
	}
}

func newPipeline(arch *archive) *Pipeline {
	c := ais.CodecNewFast(false, false, true) // reflection codec is ~4× slower
	c.DropSpace = true
	p := &Pipeline{
		receivers: &receivers{},
		arch:      arch, access: newArchive("", nil), codec: c, auth: verifierFromEnv(), stations: newStationStats(), names: newStationNames(),
		blocked: parseNodeSubs(os.Getenv("BLOCKED_STATIONS")), // read here so a replay drops what live dropped
		encoder: aisnmea.NMEACodecNew(c),
		codecs:  map[string]*aisnmea.NMEACodec{},
		pending: map[string][]fragment{},
		ownOf:   map[string]string{},
		seen:    map[string]time.Time{},
		bad:     map[string]badTx{},
		folding: map[string][]trackPoint{},
		fed:     map[string]fedReport{},
		vessels: map[uint32]*vessel{},
		cells:   map[cellKey]map[uint32]*vessel{},
		subs:    map[*subscriber]struct{}{},

		historyReads: make(chan struct{}, max(envInt("HISTORY_READS", historyReadsDefault), 1)),

		renameAuth: newStationRenameAuth(),
	}
	p.bans.mode = banModeFromEnv()
	p.mcp = newMCPService(p)
	return p
}

func (p *Pipeline) lastEvent() time.Time { return time.Unix(0, p.last.Load()) }

type counterT = atomic.Int64

func (p *Pipeline) touch(source string) {
	now := time.Now()
	p.lastBySource.Store(source, now)
	c, _ := p.stats.bySource.LoadOrStore(source, new(counterT))
	c.(*counterT).Add(1)
	p.usage.source(sourceKind(source)).add(now)
}

// sourceAge returns how long since source last produced an event (or since boot if never).
func (p *Pipeline) sourceAge(source string) time.Duration {
	if v, ok := p.lastBySource.Load(source); ok {
		return time.Since(v.(time.Time))
	}
	return time.Since(bootTime)
}

var bootTime = time.Now()

// Ingest archives a reception and feeds it to the pipeline. It reports whether the reception was taken, which it is
// not once shutdown has begun, and whether a taken one could not be read, as ingestLine does.
func (p *Pipeline) Ingest(rx Reception) (taken, undecoded bool) {
	if rx.RecvTime, taken = p.admit(rx.RecvTime); !taken {
		return false, false
	}
	defer p.release()
	p.arch.write(rx)
	return true, p.ingestLine(rx)
}

// admit holds the intake read lock for one reception, or refuses it once shutdown has begun, and
// takes order so the reception is processed whole: adapters run concurrently, and without it
// another source's reception could land between two rows of an AISHub snapshot, which replay
// processes as one record. It returns the reception's receive time. The live server stamps it here,
// inside the lock, so live processing order is receive-time order, which is the order the raw
// archive records and replay merges; a time taken before the lock (AISHub's before a fetch that
// takes seconds) would not be. Replay and tests keep the time they pass.
func (p *Pipeline) admit(recv time.Time) (time.Time, bool) {
	p.intake.RLock()
	if p.closing.Load() {
		p.intake.RUnlock()
		return recv, false
	}
	p.order.Lock()
	if p.stampAtAdmission {
		recv = time.Now()
	}
	return recv, true
}

// release ends a reception admitted by admit.
func (p *Pipeline) release() {
	p.order.Unlock()
	p.intake.RUnlock()
}

// closeArchives stops intake, then drains both archives. Setting closing turns away receptions not
// yet started; the write lock waits out those in flight; only then do the writers drain, so the raw
// archive holds every reception ClickHouse does and replay can rebuild a day across a restart. A
// producer turned away is dropped; the process is exiting.
func (p *Pipeline) closeArchives() {
	p.closing.Store(true)
	access := make(chan struct{})
	go func() { p.access.shutdown(); close(access) }() // in parallel, so its upload bound fits in TimeoutStopSec beside theirs
	p.intake.Lock()
	p.arch.shutdown()
	<-access
}

// fragment is one sentence of a multipart message awaiting the rest.
type fragment struct {
	n    int64
	line string
}

// addFragment adds f to a message's collected sentences. The same fragment number arriving again
// means the earlier sentences belong to a message that never completed and whose sequence id has
// come around again, so they are dropped rather than recorded with this one.
func addFragment(have []fragment, f fragment) []fragment {
	for _, h := range have {
		if h.n == f.n {
			return []fragment{f}
		}
	}
	return append(have, f)
}

// ingestLine parses one NMEA sentence (callers archive separately when the body isn't line-per-sentence). It reports
// whether the sentence could not be read as AIS, for a publisher's ack. A fragment waiting for the rest of its
// message, a backlog too old to emit, and a report that is read and then dropped, a corrupt base station report
// included, are not that.
func (p *Pipeline) ingestLine(rx Reception) (undecoded bool) {
	return p.ingestMeasured(rx, nil)
}

func (p *Pipeline) ingestMeasured(rx Reception, message *catcherObservation) (undecoded bool) {
	line := strings.TrimSpace(rx.Body)
	if line == "" {
		return true
	}
	line = stripTrailingFields(line)
	s, err := nmea.Parse(line)
	if err != nil {
		p.stats.parseErr.Add(1)
		return true
	}
	vdm, ok := s.(nmea.VDMVDO)
	if !ok {
		return true
	}
	if st := tagTime(vdm.TagBlock.Time); rx.Buffered && !st.IsZero() && rx.RecvTime.Sub(st) > replayAge {
		p.stats.replayed.Add(1)
		return false
	}
	// The assembler ignores these without saying so. Kept as fragments, they would go out with the next message to
	// use their sequence id.
	if vdm.NumFragments < 1 || vdm.NumFragments > 9 || vdm.FragmentNumber < 1 || vdm.FragmentNumber > vdm.NumFragments {
		return true
	}
	station := rx.Station
	if vdm.TagBlock.Source != "" {
		station = rx.Source + "/" + vdm.TagBlock.Source
	}

	p.mu.Lock()
	nc := p.codecs[station]
	isolated := message != nil && message.assembly != nil
	if isolated {
		nc = message.assembly
	} else if nc == nil {
		nc = aisnmea.NMEACodecNew(p.codec)
		p.codecs[station] = nc
	}
	var sentences []string
	// By type too, as the assembler keeps them: a station may send one message with its token as VDO and to its port,
	// where it becomes VDM. By length too: the end of a longer message whose start was lost is not part of this one.
	pk := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s", station, vdm.Type, vdm.NumFragments, vdm.MessageID, vdm.Channel)
	if !isolated && vdm.NumFragments > 1 {
		p.pending[pk] = addFragment(p.pending[pk], fragment{vdm.FragmentNumber, line})
	}
	pkt, err := nc.ParseVDMVDO(&vdm)
	if pkt != nil {
		if isolated {
			sentences = message.sentences
		} else if vdm.NumFragments > 1 {
			for _, f := range p.pending[pk] {
				sentences = append(sentences, f.line)
			}
			delete(p.pending, pk)
		} else {
			sentences = []string{line}
		}
	}
	p.mu.Unlock()
	if err != nil {
		return true
	}
	if pkt == nil { // a fragment, held for the rest
		return false
	}
	if pkt.Packet == nil {
		p.stats.decodeFail.Add(1)
		return true
	}

	t := rx.RecvTime
	// A buffered line's past TAG time is taken beyond maxSkew: the replayAge check above has already
	// vetted it, and falling back to receive time would compress a flushed backlog's last minute of
	// movement into the seconds of the flush — positions implying hundreds of knots. A relayed line's is
	// taken too: the hub served it live, and the vessel's stale check keeps an old one from moving it.
	// Future stamps stay held to maxSkew, buffered or not.
	if st := tagTime(vdm.TagBlock.Time); !st.IsZero() && (absDur(st.Sub(t)) <= maxSkew || (rx.Buffered || rx.Relayed) && st.Before(t)) {
		t = st
	} else if !rx.SourceTime.IsZero() && absDur(rx.SourceTime.Sub(t)) <= maxSkew {
		t = rx.SourceTime
	}
	ch := byte('A')
	if pkt.Channel == 2 {
		ch = 'B'
	}
	// A volunteer's TAG s: names a path inside one receiver, such as the Signal K plugin's n2k and self,
	// not another receiver, so its events keep the receiver's own station id. The tagged id above still
	// keeps each path's fragments apart. Feeds keep the split: their s: names real receivers, such as
	// BarentsWatch's terrestrial and satellite networks.
	// A peer's publish with stations names its own stations, whose ids are volunteer ids; any other s: is a path.
	if volunteer(rx.Source) && !(rx.Stations && volunteer(vdm.TagBlock.Source)) {
		station = rx.Station
	}
	// A node's UDP sender, s:udp: or s:mmsi:, is anyone who could reach the node's port: the node relays it, it does
	// not vouch for it. It is filed as peer:<sub>, apart from the node's own stations, rather than as the
	// token's authenticated station, whatever the token's role: one the hub has not listed keeps a single station.
	tag := vdm.TagBlock.Source
	relayedUDP := strings.HasPrefix(rx.Source, "station:") && (strings.HasPrefix(tag, "udp:") || strings.HasPrefix(tag, "mmsi:"))
	var relayedFrom string
	if relayedUDP {
		relayedFrom = peerSource + ":" + strings.TrimPrefix(rx.Source, "station:")
		station = relayedFrom
		if rx.Stations {
			station += "/" + tag
		}
	}
	// The station before any relabel below: a feed's receiver path, a volunteer's receiver, a UDP sender's address.
	// Own-ship allowances follow it, since a relabel would give a sender a fresh one per MMSI.
	sender := station
	// A UDP sender that transmits !AIVDO (own ship) has told us who it is: key it by MMSI from then on.
	// Self-reported and spoofable, so this is an identity label, never a trust upgrade.
	source := rx.Source
	if relayedUDP {
		source = relayedFrom
	}
	if strings.HasPrefix(source, "udp:") {
		p.mu.Lock()
		if vdm.Type == "VDO" {
			if id := pkt.Packet.GetHeader().UserID; vesselMMSI(id) { // a default or the test MMSI would give unrelated senders one label
				p.ownOf[source] = fmt.Sprintf("mmsi:%d", id)
			}
		}
		if own := p.ownOf[source]; own != "" {
			source, station = own, own
		}
		p.mu.Unlock()
	}
	// TAG s:self on an own-ship sentence is signalk-aiscast building reports from GPS on a boat with no
	// transponder: not a VHF reception. VDO-only, so the tag cannot mislabel received traffic as synthesized.
	p.emitMeasured(&Event{Time: t, RecvTime: rx.RecvTime, Source: source, Station: station, Channel: ch, Payload: pkt.Payload, Packet: pkt.Packet, Sentences: sentences, Synthesized: rx.Synthesized || vdm.Type == "VDO" && vdm.TagBlock.Source == "self", rebuilt: rx.Synthesized, Own: vdm.Type == "VDO", Sender: sender}, message, vdm.Channel)
	return false
}

// ingestPacket takes an already-decoded message from a non-NMEA source (Digitraffic JSON, a peer's structs).
// The packet is re-encoded so dedupe, the event id, and the /v1 `nmea` field work exactly as for VHF receptions,
// and decoded again so the struct is what a receiver would have produced (quantized lat/lon, sentinels).
func (p *Pipeline) ingestPacket(source, station string, t, recv time.Time, pkt ais.Packet) {
	// Source times are trusted arbitrarily far back (satellite passes and AISHub snapshots deliver late;
	// the stale check keeps old reports off the live stream) but never into the future: a future stamp
	// would fold into the vessel's clock, mark every later genuine report stale until wall time caught
	// up, and survive snapshot restarts. No skew allowance — a rebuilt source's legitimate stamps are
	// always in the past, and an upstream clock running consistently fast would otherwise keep vessel
	// clocks ahead of wall time and suppress genuine raw reports.
	if t.IsZero() || t.After(recv) {
		t = recv // receive time is the ceiling, not the wall clock, so replayed history caps identically
	}
	payload := p.codec.EncodePacket(pkt)
	if payload == nil {
		p.stats.decodeFail.Add(1)
		return
	}
	decoded := p.codec.DecodePacket(payload)
	if decoded == nil {
		p.stats.decodeFail.Add(1)
		return
	}
	p.mu.Lock()
	sentences := p.encoder.EncodeSentence(aisnmeaPacket('A', payload))
	p.mu.Unlock()
	p.emit(&Event{Time: t, RecvTime: recv, Source: source, Station: station, Payload: payload, Packet: decoded, Sentences: sentences, Synthesized: true, rebuilt: true})
}

// aisnmeaPacket builds a VdmPacket for EncodeSentence, which wants the channel as 1/2, not 'A'/'B'.
func aisnmeaPacket(channel byte, payload []byte) aisnmea.VdmPacket {
	ch := byte(1)
	if channel == 'B' || channel == 2 {
		ch = 2
	}
	return aisnmea.VdmPacket{Channel: ch, TalkerID: "AI", MessageType: "VDM", Payload: payload}
}

// corruptBaseReport reports a base station report (type 4) no station sent. One fills a single slot, 168 bits, so a
// longer payload is a corrupt reception the receiver assembled from two sentences; a rebuilt copy is always re-encoded
// to 168 bits, so only the year can tell on one. And its UTC year is 0, "not
// available", or one AIS could carry: from ITU-R M.1371's 1998 to a year past the event's. A station with a wrong
// clock still has a year like that; noise, such as 8211, mostly does not. Either kind of corruption would make a
// random MMSI a base station at a random place.
func corruptBaseReport(ev *Event) bool {
	m, ok := ev.Packet.(ais.BaseStationReport)
	if !ok || m.MessageID != 4 {
		return false
	}
	y := int(m.UtcYear)
	return len(ev.Payload) > 168 || y != 0 && (y < 1998 || y > ev.Time.Year()+1)
}

// longRangeYields reports a long-range report (type 27) of a vessel that has an ordinary position newer than
// vesselTTL. It adds nothing to one: its position is to a tenth of a minute, 185 m, and it comes from the same
// transponder minutes apart. Dropped here, before dedupe, so its copies heard while it yields go the same way.
func (p *Pipeline) longRangeYields(ev *Event) bool {
	if !isLongRange(ev.Packet) {
		return false
	}
	p.vmu.Lock()
	defer p.vmu.Unlock()
	v := p.vessels[ev.Packet.GetHeader().UserID]
	return v != nil && v.HasPos && !v.long && ev.Time.Sub(v.PosAt) < vesselTTL
}

// emit is the common tail: dedupe on (payload, channel) within the window, then id, vessel cache, fan-out.
func (p *Pipeline) emit(ev *Event) {
	p.emitMeasured(ev, nil, "")
}

func (p *Pipeline) emitMeasured(ev *Event, message *catcherObservation, channel string) {
	// Kept out of the cache, the record, history, the stream, and the delay stats, as is a corrupt base station
	// report; the raw archive already holds the reception.
	if !validMMSI(ev.Packet.GetHeader().UserID) {
		p.stats.invalidMMSI.Add(1)
		return
	}
	if corruptBaseReport(ev) {
		p.stats.decodeFail.Add(1)
		return
	}
	if p.blocked[ev.Station] || ev.Sender != "" && p.blocked[ev.Sender] {
		p.stats.blocked.Add(1) // the raw archive holds the reception; nothing else does
		return
	}
	if ev.Packet.GetHeader().UserID == testMMSI {
		p.echoTest(ev)
		return
	}
	// Count a completed reception once per publisher before network deduplication.
	// The codec normalizes aliases but guesses when the channel is missing.
	if message != nil && p.receivers != nil && ev.Source == ev.Station {
		switch channel {
		case "1", "2", "a", "b", "A", "B", "+", "-", "H", "h", "L", "l":
			p.receivers.record(ev.Source, string(ev.Channel), ev.RecvTime, message)
		}
	}
	if p.longRangeYields(ev) {
		p.stats.longRangeYielded.Add(1) // likewise
		return
	}
	p.noteStatic(ev) // every copy, each under its source, whatever dedupe and the fold make of it
	p.delays.observe(ev, time.Now())
	key := string(ev.Payload) + string(ev.Channel)
	p.mu.Lock()
	prev, ok := p.seen[key]
	dup := ok && absDur(ev.Time.Sub(prev)) < dedupeWindow
	// A received sentence carrying a payload a feed's rebuilt report already delivered is a copy of that report,
	// most often the report itself, returned by a client of the stream. The check above mostly misses it: a
	// rebuilt report is keyed by the channel it was built with, often none, and stamped by its feed, a minute or
	// more before it arrived, where the returned sentence is stamped as it arrives. So this one goes by payload
	// alone and by arrival. A hub's report returned at once on its own channel matches above too, and counts as
	// an echo all the same.
	if !ev.rebuilt {
		if r, ok := p.fed[string(ev.Payload)]; ok && !ev.RecvTime.Before(r.recv) && ev.RecvTime.Sub(r.recv) < echoWindow {
			if !dup {
				key, prev, dup = string(ev.Payload)+string(r.channel), r.at, true
			}
			p.stats.echoes.Add(1)
		}
	}
	if dup {
		verdict := p.bad[key]
		bad := verdict.at.Equal(prev)
		// Until the fold has judged the accepted copy, its verdict is unknown, so this copy waits on the key
		// and settleFold writes it with the verdict. Both happen under mu, so no copy is written unjudged.
		held := false
		if waiting, folding := p.folding[key]; folding && p.chOn.Load() {
			if pt, ok := copyPoint(ev, key, prev); ok {
				p.folding[key] = append(waiting, pt)
			}
			held = true
		}
		p.mu.Unlock()
		if p.chOn.Load() && !held {
			p.noteCopy(ev, key, prev, bad, verdict)
		}
		p.stats.dup.Add(1)
		p.usage.dups.add(time.Now())
		p.stations.dup(ev)
		if ev.Own {
			p.noteOwn(ev) // a station's own ship is its own whichever copy dedupe kept
		}
		return
	}
	p.seen[key] = ev.Time
	if ev.rebuilt {
		p.fed[string(ev.Payload)] = fedReport{recv: ev.RecvTime, at: ev.Time, channel: ev.Channel}
		if ev.RecvTime.After(p.fedHW) {
			p.fedHW = ev.RecvTime
		}
	}
	if p.chOn.Load() {
		p.folding[key] = nil
	}
	if ev.Time.After(p.seenHW) {
		p.seenHW = ev.Time
	}
	p.nSeen++
	if p.nSeen%4096 == 0 {
		cutoff := p.seenHW.Add(-6 * dedupeWindow) // event-time high water, so replayed history prunes identically
		for k, v := range p.seen {
			if v.Before(cutoff) {
				delete(p.seen, k)
			}
		}
		for k, v := range p.bad {
			if v.at.Before(cutoff) {
				delete(p.bad, k)
			}
		}
		// Twice the window behind the newest arrival, so no report a sentence could still match is gone whenever
		// the prune runs, and a replay matches what live did.
		cutoff = p.fedHW.Add(-2 * echoWindow)
		for k, r := range p.fed {
			if r.recv.Before(cutoff) {
				delete(p.fed, k)
			}
		}
	}
	p.mu.Unlock()

	ev.ID = eventID(key)
	ev.Type = typeName(ev.Packet)
	ev.MMSI = ev.Packet.GetHeader().UserID
	p.updateVessel(ev)
	if p.chOn.Load() || ev.Implausible { // without ClickHouse, nothing waits on the verdict
		p.settleFold(key, ev)
	}
	// Own-ship evidence holds whatever the fold made of the report: a stamp a newer copy beat is still the station
	// saying which boat it is on.
	if ev.Own {
		p.noteOwn(ev)
	}
	if ev.Implausible {
		p.stats.implausible.Add(1)
		p.stations.rejected(ev)
		return
	}
	// Per-vessel monotonic stream: a late copy of an already-superseded report (AISHub lags minutes)
	// is archived and its static fields are folded, but it never reaches subscribers.
	if ev.Stale {
		p.stats.stale.Add(1)
		p.touch(ev.Source) // still proof the source is delivering
		return
	}
	p.stations.event(ev)
	p.stats.events.Add(1)
	p.usage.events.add(time.Now())
	p.last.Store(time.Now().UnixNano())
	p.touch(ev.Source)
	if ev.Source == "aishub" && p.aishubPace != nil { // aishubPace is set before any source starts
		p.aishubBatch = append(p.aishubBatch, ev) // delivered paced once the snapshot is ingested
		return
	}
	p.broadcast(ev)
}

// stripTrailingFields drops USCG-style fields after the checksum (`…,0*5B,s36310,d-081,T59.0`), which
// go-nmea would otherwise reject as a checksum mismatch.
func stripTrailingFields(line string) string {
	i := strings.LastIndexAny(line, "!$")
	if i < 0 {
		return line
	}
	if j := strings.IndexByte(line[i:], '*'); j >= 0 && len(line) > i+j+3 && line[i+j+3] == ',' {
		return line[:i+j+3]
	}
	return line
}

const (
	maxSkew      = 30 * time.Second
	dedupeWindow = 10 * time.Second
	// echoWindow is how long after a rebuilt report arrived a received sentence with its payload is a copy of it:
	// AISHub's 45 s of paced delivery, and a client that batches what it sends back. Under three minutes, the
	// interval at which an aid to navigation or a moored vessel sends the same bits again.
	echoWindow = 2 * time.Minute
	replayAge  = 60 * time.Second // buffered receptions older than this go to the archive only
)

// settleFold records the fold's verdict on an accepted transmission: one kept out of history, implausible to
// the stream or a stale report the ClickHouse writer does not believe, has later copies that carry its
// position, so they are written implausible too, and so are the copies that arrived while it folded.
func (p *Pipeline) settleFold(key string, ev *Event) {
	bad := ev.Implausible || ev.unserved
	late := ev.unserved && !ev.Implausible
	p.mu.Lock()
	waiting, folding := p.folding[key]
	delete(p.folding, key)
	if bad {
		p.bad[key] = badTx{at: ev.Time, against: ev.against, late: late}
	}
	p.mu.Unlock()
	if !folding {
		return
	}
	for _, pt := range waiting {
		if bad {
			pt.implausible, pt.against, pt.stale = true, disputed(ev.against, pt.station), late
		}
		p.fromTransmission(&pt)
		p.noteReception(pt)
	}
}

// badTx is the fold's verdict on a transmission it kept out of history: when its accepted copy was stamped, the
// other station whose position it jumped from, and whether it was instead a late report the fold did not believe.
// Each copy takes the verdict: a jump's names the station unless it is the copy's own, and a late report's is late
// too, so no reader takes it for a jump. A station's own jump names none, and neither do its copies: the stations
// that sent them agree with it.
type badTx struct {
	at      time.Time
	against string
	late    bool
}

// disputed is the station a report from station disagreed with, given the one that delivered the vessel's position:
// none when they are the same station, which is a station's own jump and no dispute between two.
func disputed(held, station string) string {
	if held == station {
		return ""
	}
	return held
}

// fedReport is a rebuilt report dedupe accepted: when it arrived, and the stamp and channel its transmission is
// keyed by.
type fedReport struct {
	recv, at time.Time
	channel  byte
}

// eventID is an event's id: a hash of its payload and channel, the dedupe key, so every copy of a transmission
// computes the same one.
func eventID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func absDur(d time.Duration) time.Duration {
	return d.Abs()
}

// tagTime interprets a TAG block c: value; the unit is unspecified in practice (s, ms, µs all seen).
func tagTime(v int64) time.Time {
	switch {
	case v <= 0:
		return time.Time{}
	case v < 1e12:
		return time.Unix(v, 0)
	case v < 1e15:
		return time.UnixMilli(v)
	default:
		return time.UnixMicro(v)
	}
}

// typeName is the aisstream MessageType: go-ais struct names, except where aisstream's documented enum
// spells a name differently from go-ais (unverified against live aisstream output; see golden tests).
func typeName(p ais.Packet) string {
	t := reflect.TypeOf(p)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if n, ok := typeNameOverride[t.Name()]; ok {
		return n
	}
	return t.Name()
}

var typeNameOverride = map[string]string{"AddessedSafetyMessage": "AddressedSafetyMessage"}

// subBuffer is the per-subscriber queue depth; a var so tests can shrink it. broadcast enqueues every
// event before any per-subscription filtering, so this is depth measured in global events, not in the
// ones a subscription actually matches.
var subBuffer = 1024

func (p *Pipeline) subscribe() *subscriber {
	p.usage.streams.add(time.Now())
	return p.listen()
}

// tap is a fan-out subscriber that is not a client, such as a peer link: kept out of the usage figures.
func (p *Pipeline) tap() *subscriber {
	p.taps.Add(1)
	return p.listen()
}

func (p *Pipeline) untap(s *subscriber) {
	p.unsubscribe(s)
	p.taps.Add(-1)
}

func (p *Pipeline) listen() *subscriber {
	s := &subscriber{ch: make(chan *Event, subBuffer)}
	p.smu.Lock()
	p.subs[s] = struct{}{}
	p.smu.Unlock()
	return s
}

func (p *Pipeline) unsubscribe(s *subscriber) {
	p.smu.Lock()
	delete(p.subs, s)
	p.smu.Unlock()
}

func (p *Pipeline) broadcast(ev *Event) {
	if p.feeder != nil {
		p.feeder.send(p, ev)
	}
	p.smu.RLock()
	for s := range p.subs {
		p.queue(s, ev)
	}
	p.smu.RUnlock()
}

// queue hands s one event, with p.smu held.
func (p *Pipeline) queue(s *subscriber, ev *Event) {
	select {
	case s.ch <- ev:
	default:
		s.overflow.Store(true) // slow client: its writer disconnects it
		p.stats.clientDrops.Add(1)
	}
}

// echoTest returns a report under testMMSI to the streams of the account whose token sent it, and to nothing else.
// It runs before dedupe, so two developers sending the same example sentence each get theirs back.
func (p *Pipeline) echoTest(ev *Event) {
	p.stats.testMMSI.Add(1)
	sender, ok := strings.CutPrefix(ev.Source, "station:")
	if !ok { // no token vouches for the sender, so there is no account to return it to
		return
	}
	ev.ID, ev.Type, ev.MMSI = eventID(string(ev.Payload)+string(ev.Channel)), typeName(ev.Packet), testMMSI
	if u, hasPos, _ := foldOf(ev.Packet); hasPos {
		ev.Lat, ev.Lon, ev.HasPos, ev.PosAt = u.Lat, u.Lon, true, ev.Time
	}
	same := p.sameOwner(time.Now())
	p.smu.RLock()
	defer p.smu.RUnlock()
	for s := range p.subs {
		if tok := s.token.Load(); tok != nil && same(*tok, sender) {
			p.queue(s, ev)
		}
	}
}

// sameOwner returns a test of whether two token subjects are one, or are keys of one account. It answers from the
// feed held now: read again per subject, a feed replaced in between could match keys that never shared an account.
func (p *Pipeline) sameOwner(now time.Time) func(a, b string) bool {
	var owners map[string]*account
	if p.auth != nil {
		if s := p.auth.entitlements.fresh(now); s != nil {
			owners = s.owners
		}
	}
	return func(a, b string) bool { return a == b || owners[a] != nil && owners[a] == owners[b] }
}

func (p *Pipeline) logStats() {
	for range time.Tick(30 * time.Second) {
		nv := p.vesselCount() // updateVessel sweeps, on the reception clock
		p.stations.sweep(time.Now().Add(-stationVesselTTL))
		p.pruneAishubStatics(time.Now())
		p.sampleRate(time.Now())
		p.smu.RLock()
		ns := len(p.subs) - int(p.taps.Load())
		p.smu.RUnlock()
		log.Printf("events=%d dup=%d parse_err=%d decode_fail=%d vessels=%d subs=%d",
			p.stats.events.Load(), p.stats.dup.Load(), p.stats.parseErr.Load(), p.stats.decodeFail.Load(), nv, ns)
	}
}
