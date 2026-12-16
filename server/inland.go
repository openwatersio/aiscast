package main

// The Inland AIS static message: an application-specific message 8 that inland vessels broadcast with their ENI,
// the European hull number, and their dimensions and cargo state. go-ais leaves it as an undecoded
// BinaryBroadcastMessage, so this file reads the bits. Transponders pad and truncate the payload, so a message
// that holds the ENI is decoded as far as it reaches rather than rejected for its length.

import "github.com/BertoldVdb/go-ais"

// The application identifier of the Inland AIS static and voyage related message, per the CCNR's Inland AIS
// standard (ES-RIS, the European Standard for River Information Services).
const (
	inlandDAC = 200
	inlandFI  = 10
)

// inlandStatic holds the fields of the message a vessel record can use, in the units the message broadcasts.
type inlandStatic struct {
	ENI        string // empty unless it passes validENI
	Length10   uint16 // 0.1 m
	Beam10     uint16 // 0.1 m
	ERIType    uint16
	Hazard     uint8  // blue cones
	Draught100 uint16 // 0.01 m
	Loaded     uint8
}

// eniBits is the width of the ENI, eight six-bit characters, which is the least a payload must hold to decode.
const eniBits = 48

// inlandStaticOf decodes m when it is a valid Inland AIS static message whose payload holds the ENI. go-ais
// hands BinaryData over as one bit per byte, so a field is read bit by bit. A field wholly past the end of a
// short payload reads as zero; a field the payload cuts off part-way holds only the bits that arrived, so its
// value is not reliable.
func inlandStaticOf(m ais.BinaryBroadcastMessage) (inlandStatic, bool) {
	if !m.Valid || m.ApplicationID.DesignatedAreaCode != inlandDAC || m.ApplicationID.FunctionIdentifier != inlandFI ||
		len(m.BinaryData) < eniBits {
		return inlandStatic{}, false
	}
	bits := m.BinaryData
	off := 0
	num := func(width int) uint16 {
		var v uint16
		for i := 0; i < width; i++ {
			v <<= 1
			if off+i < len(bits) {
				v |= uint16(bits[off+i] & 1)
			}
		}
		off += width
		return v
	}
	eni := make([]byte, 8)
	for i := range eni {
		c := num(6)
		if c < 32 {
			c += 64
		}
		eni[i] = byte(c)
	}
	var s inlandStatic
	if validENI(string(eni)) {
		s.ENI = string(eni)
	}
	s.Length10 = num(13)
	s.Beam10 = num(10)
	s.ERIType = num(14)
	s.Hazard = uint8(num(3))
	s.Draught100 = num(11)
	s.Loaded = uint8(num(2))
	return s, true
}

// validENI reports whether s is an ENI as broadcast: eight ASCII digits, and not all zeros, which is the value
// for "not available". Letters, @ padding, and a seven-digit IMO typed into the field all fail.
func validENI(s string) bool {
	if len(s) != 8 {
		return false
	}
	zeros := true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if s[i] != '0' {
			zeros = false
		}
	}
	return !zeros
}
