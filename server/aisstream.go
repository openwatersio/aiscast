package main

import (
	"encoding/json"
	"reflect"
	"time"

	"github.com/BertoldVdb/go-ais"
)

// Decodes the archived messages of aisstream.io, an upstream that closed at the end of 2026, so replay can
// rebuild history from them. Its /v0 envelopes are decoded go-ais structs, so they map straight back:
// unmarshal `Message[MessageType]` into the struct, re-encode, emit as synthesized. Anything another source
// delivered first dedupes on the re-encoded payload.

var v0Types = func() map[string]reflect.Type {
	m := map[string]reflect.Type{}
	for _, p := range []ais.Packet{
		ais.PositionReport{}, ais.BaseStationReport{}, ais.ShipStaticData{}, ais.AddressedBinaryMessage{}, ais.BinaryAcknowledge{},
		ais.BinaryBroadcastMessage{}, ais.StandardSearchAndRescueAircraftReport{}, ais.CoordinatedUTCInquiry{}, ais.AddessedSafetyMessage{},
		ais.SafetyBroadcastMessage{}, ais.Interrogation{}, ais.AssignedModeCommand{}, ais.GnssBroadcastBinaryMessage{},
		ais.StandardClassBPositionReport{}, ais.ExtendedClassBPositionReport{}, ais.DataLinkManagementMessage{}, ais.AidsToNavigationReport{},
		ais.ChannelManagement{}, ais.GroupAssignmentCommand{}, ais.StaticDataReport{}, ais.SingleSlotBinaryMessage{},
		ais.MultiSlotBinaryMessage{}, ais.LongRangeAisBroadcastMessage{},
	} {
		m[typeName(p)] = reflect.TypeOf(p)
	}
	return m
}()

type v0Envelope struct {
	MessageType string
	MetaData    struct {
		TimeUTC string `json:"time_utc"`
	}
	Message map[string]json.RawMessage
}

// Go's time.Time.String() layout, which is what aisstream emits.
const goTimeLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

func (p *Pipeline) aisstreamMessage(body []byte, now time.Time) {
	now, ok := p.admit(now)
	if !ok {
		return
	}
	defer p.release()
	p.arch.write(Reception{Source: "aisstream", Station: "aisstream", RecvTime: now, Body: string(body)})
	var env v0Envelope
	if json.Unmarshal(body, &env) != nil {
		p.stats.parseErr.Add(1)
		return
	}
	rt, ok := v0Types[env.MessageType]
	raw, ok2 := env.Message[env.MessageType]
	if !ok {
		if !controlTypes["aisstream/"+env.MessageType] {
			countUnmappedType("aisstream", env.MessageType)
		}
		return
	}
	if !ok2 {
		return
	}
	if shadowSample("aisstream") {
		shadowCheck("aisstream", body, v0EnvKnown)
		var md struct{ MetaData json.RawMessage }
		if json.Unmarshal(body, &md) == nil && len(md.MetaData) > 0 {
			shadowCheck("aisstream/meta", md.MetaData, v0MetaKnown)
		}
		shadowCheck("aisstream/"+env.MessageType, raw, aisstreamKnown(env.MessageType))
	}
	pv := reflect.New(rt)
	if json.Unmarshal(raw, pv.Interface()) != nil {
		p.stats.parseErr.Add(1)
		return
	}
	t := now
	if st, err := time.Parse(goTimeLayout, env.MetaData.TimeUTC); err == nil && absDur(st.Sub(now)) <= maxSkew {
		t = st
	}
	p.ingestPacket("aisstream", "aisstream", t, now, pv.Elem().Interface().(ais.Packet))
}
