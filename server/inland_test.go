package main

import (
	"testing"

	"github.com/BertoldVdb/go-ais"
	"github.com/BertoldVdb/go-ais/aisnmea"
)

// inlandSentence is line 433 of the GPSD sample corpus: MMSI 244650946, a message 8 of DAC 200, FI 10.
const inlandSentence = "!AIVDM,1,1,,B,83aDChPj2d<dL<uM=hhhI?a@6HP0,0*40"

func inlandFixture(t *testing.T) ais.BinaryBroadcastMessage {
	t.Helper()
	nc := aisnmea.NMEACodecNew(ais.CodecNewFast(false, false, true))
	vdm, err := nc.ParseSentence(inlandSentence)
	if err != nil || vdm == nil {
		t.Fatalf("parse: %v", err)
	}
	m, ok := vdm.Packet.(ais.BinaryBroadcastMessage)
	if !ok {
		t.Fatalf("decoded %T, want BinaryBroadcastMessage", vdm.Packet)
	}
	return m
}

func TestInlandStaticDecodesTheGPSDSentence(t *testing.T) {
	m := inlandFixture(t)
	if m.UserID != 244650946 {
		t.Fatalf("mmsi %d", m.UserID)
	}
	got, ok := inlandStaticOf(m)
	want := inlandStatic{ENI: "02103547", Length10: 390, Beam10: 50, ERIType: 8010, Hazard: 0, Draught100: 204, Loaded: 1}
	if !ok || got != want {
		t.Errorf("got %+v %v, want %+v true", got, ok, want)
	}
}

func TestInlandStaticIgnoresOtherMessages(t *testing.T) {
	base := inlandFixture(t)
	with := func(f func(m *ais.BinaryBroadcastMessage)) ais.BinaryBroadcastMessage {
		m := base
		f(&m)
		return m
	}
	for name, m := range map[string]ais.BinaryBroadcastMessage{
		"other FI":   with(func(m *ais.BinaryBroadcastMessage) { m.ApplicationID.FunctionIdentifier = 55 }),
		"other DAC":  with(func(m *ais.BinaryBroadcastMessage) { m.ApplicationID.DesignatedAreaCode = 1 }),
		"not valid":  with(func(m *ais.BinaryBroadcastMessage) { m.Valid = false }),
		"empty":      with(func(m *ais.BinaryBroadcastMessage) { m.BinaryData = nil }),
		"forty bits": with(func(m *ais.BinaryBroadcastMessage) { m.BinaryData = m.BinaryData[:40] }),
	} {
		if got, ok := inlandStaticOf(m); ok {
			t.Errorf("%s: got %+v true, want false", name, got)
		}
	}
}

// oversizedInlandSentences is the two-sentence message 8 of DAC 200, FI 10, 368 payload bits long, that follows the valid one in the
// GPSD corpus, which GPSD declines to decode as Inland AIS.
var oversizedInlandSentences = []string{
	"!AIVDM,2,1,4,A,83aDChPj2d<dL<uM=hhhI?a@6HP0e9QvUEEEOPPrE4t880>p2JqA6wimt:Ow,0*22",
	"!AIVDM,2,2,4,A,UPP8k;JvOeD,2*7F",
}

func oversizedInlandFixture(t *testing.T) ais.BinaryBroadcastMessage {
	t.Helper()
	nc := aisnmea.NMEACodecNew(ais.CodecNewFast(false, false, true))
	var vdm *aisnmea.VdmPacket
	for _, s := range oversizedInlandSentences {
		var err error
		if vdm, err = nc.ParseSentence(s); err != nil {
			t.Fatalf("parse: %v", err)
		}
	}
	if vdm == nil {
		t.Fatal("the second sentence completed no message")
	}
	m, ok := vdm.Packet.(ais.BinaryBroadcastMessage)
	if !ok {
		t.Fatalf("decoded %T, want BinaryBroadcastMessage", vdm.Packet)
	}
	return m
}

func TestInlandStaticRequiresTheStandardLength(t *testing.T) {
	base := inlandFixture(t)
	cut := base
	cut.BinaryData = base.BinaryData[:100]
	padded := base
	padded.BinaryData = append(append([]byte{}, base.BinaryData...), make([]byte, 16)...)
	oversized := oversizedInlandFixture(t)
	if len(oversized.BinaryData) != 368 {
		t.Fatalf("corpus message holds %d payload bits", len(oversized.BinaryData))
	}
	for name, m := range map[string]ais.BinaryBroadcastMessage{"cut": cut, "padded": padded, "corpus 368 bits": oversized} {
		if got, ok := inlandStaticOf(m); ok {
			t.Errorf("%s: got %+v true, want false", name, got)
		}
	}
}

func TestInlandStaticStoresNoENIWhenInvalid(t *testing.T) {
	m := inlandFixture(t)
	m.BinaryData = append([]byte{}, m.BinaryData...)
	for i := 0; i < 48; i++ {
		m.BinaryData[i] = 0 // eight '@' characters: not available
	}
	got, ok := inlandStaticOf(m)
	if !ok || got.ENI != "" || got.Length10 != 390 {
		t.Errorf("got %+v %v, want empty ENI, true, other fields kept", got, ok)
	}
}

func TestValidENI(t *testing.T) {
	for s, want := range map[string]bool{
		"02103547": true, "00000000": false, "2103547": false, "021035470": false, "0210354A": false,
		"@@@@@@@@": false, "": false, "０２１０３５４７": false,
	} {
		if got := validENI(s); got != want {
			t.Errorf("validENI(%q) = %v, want %v", s, got, want)
		}
	}
}
