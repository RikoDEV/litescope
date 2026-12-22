package beacon

import (
	"encoding/binary"
	"encoding/hex"
	"strings"

	"github.com/litescope/backend/internal/decoder"
)

// frame is a packet split at its on-air field boundaries. The app highlights
// raw byte ranges from the parsed payload's field lengths, so payloads are
// parsed from these bytes rather than from the stored decoded JSON (which drops
// signatures and re-encodes some fields).
type frame struct {
	header    byte
	transport []byte // 4 bytes for transport routes, else nil
	pathByte  byte
	path      []byte
	payload   []byte
}

func splitFrame(rawHex string) (frame, bool) {
	b, err := hex.DecodeString(rawHex)
	if err != nil || len(b) < 2 {
		return frame{}, false
	}
	f := frame{header: b[0]}
	b = b[1:]
	if rt := int(f.header & 0x03); rt == decoder.RouteTransportFlood || rt == decoder.RouteTransportDirect {
		if len(b) < 5 {
			return frame{}, false
		}
		f.transport, b = b[:4], b[4:]
	}
	f.pathByte, b = b[0], b[1:]
	n := (int(f.pathByte>>6) + 1) * int(f.pathByte&0x3F)
	if n > len(b) {
		return frame{}, false
	}
	f.path, f.payload = b[:n], b[n:]
	return f, true
}

func (f frame) payloadType() int { return int(f.header>>2) & 0x0F }

// Payload type names inside parsedPayload.type (they differ from the
// payloadTypeName used everywhere else in the API).
var envelopeNames = map[int]string{
	decoder.PayloadREQ:      "REQUEST",
	decoder.PayloadRESPONSE: "RESPONSE",
	decoder.PayloadTXTMSG:   "TEXT_MESSAGE",
	decoder.PayloadPATH:     "PATH",
}

// parsePayload builds the parsedPayload object. decoded is liteScope's stored
// decode, used only for decrypted channel text.
func parsePayload(f frame, decoded map[string]any) map[string]any {
	b, pt := f.payload, f.payloadType()
	h := hex.EncodeToString
	switch pt {
	case decoder.PayloadREQ, decoder.PayloadRESPONSE, decoder.PayloadTXTMSG, decoder.PayloadPATH:
		if len(b) < 4 {
			break
		}
		return map[string]any{
			"type": envelopeNames[pt], "raw": h(b),
			"destinationHash": h(b[:1]), "sourceHash": h(b[1:2]), "cipherMac": h(b[2:4]),
			"ciphertext": h(b[4:]), "ciphertextLength": len(b) - 4, "decrypted": nil,
		}
	case decoder.PayloadACK:
		if len(b) < 4 {
			break
		}
		return map[string]any{"type": "ACK", "raw": h(b), "checksum": h(b[:4])}
	case decoder.PayloadADVERT:
		if len(b) < 100 {
			break
		}
		return map[string]any{
			"type": "ADVERT", "raw": h(b), "publicKey": h(b[:32]),
			"timestamp": binary.LittleEndian.Uint32(b[32:36]), "signature": h(b[36:100]),
			"appData": advertAppData(b[100:], decoded),
		}
	case decoder.PayloadGRPTXT, decoder.PayloadGRPDATA:
		if len(b) < 3 {
			break
		}
		name := "GROUP_TEXT"
		if pt == decoder.PayloadGRPDATA {
			name = "GROUP_DATA"
		}
		return map[string]any{
			"type": name, "raw": h(b), "channelHash": h(b[:1]), "cipherMac": h(b[1:3]),
			"ciphertext": h(b[3:]), "ciphertextLength": len(b) - 3, "decrypted": groupText(decoded),
		}
	case decoder.PayloadANONREQ:
		if len(b) < 35 {
			break
		}
		return map[string]any{
			"type": "ANON_REQUEST", "raw": h(b), "destination": b[0], "ephemeralPubKey": h(b[1:33]),
		}
	case decoder.PayloadTRACE:
		if len(b) < 9 {
			break
		}
		size := 1 << (b[8] & 0x03)
		hashes := []string{}
		for rest := b[9:]; len(rest) >= size; rest = rest[size:] {
			hashes = append(hashes, h(rest[:size]))
		}
		return map[string]any{
			"type": "TRACE", "raw": h(b), "traceTag": h(b[:4]), "authCode": binary.LittleEndian.Uint32(b[4:8]),
			"flags": b[8], "pathHashes": hashes, "snrValues": traceSNRs(f),
		}
	}
	return map[string]any{"type": decoder.PayloadName(pt), "raw": h(b)}
}

// traceSNRs decodes the per-hop SNRs a TRACE collects in its path field.
func traceSNRs(f frame) []float64 {
	out := make([]float64, 0, len(f.path))
	for _, b := range f.path {
		out = append(out, float64(int8(b))/4)
	}
	return out
}

func advertAppData(b []byte, decoded map[string]any) map[string]any {
	if len(b) == 0 {
		return nil
	}
	flags := b[0]
	out := map[string]any{
		"raw": hex.EncodeToString(b),
		"flags": map[string]any{
			"raw": hex.EncodeToString(b[:1]), "deviceRole": flags & 0x0F,
			"hasLocation": flags&0x10 != 0, "hasFeature1": flags&0x20 != 0,
			"hasFeature2": flags&0x40 != 0, "hasName": flags&0x80 != 0,
		},
	}
	rest := b[1:]
	if flags&0x10 != 0 && len(rest) >= 8 {
		out["latitude"] = float64(int32(binary.LittleEndian.Uint32(rest[:4]))) / 1e6
		out["longitude"] = float64(int32(binary.LittleEndian.Uint32(rest[4:8]))) / 1e6
		rest = rest[8:]
	}
	for i, name := range []string{"feature1", "feature2"} {
		if flags&(0x20<<i) != 0 && len(rest) >= 2 {
			out[name] = binary.LittleEndian.Uint16(rest[:2])
			rest = rest[2:]
		}
	}
	if name, _ := decoded["name"].(string); name != "" { // sanitized by the decoder
		out["name"] = name
	}
	return out
}

// groupText returns the decrypted channel message, or nil when it isn't.
func groupText(decoded map[string]any) map[string]any {
	if s, _ := decoded["decryptionStatus"].(string); s != "decrypted" {
		return nil
	}
	sender, _ := decoded["sender"].(string)
	text, _ := decoded["text"].(string)
	out := map[string]any{"sender": sender, "content": strings.TrimPrefix(text, sender+": ")}
	if ts, ok := decoded["sender_timestamp"].(float64); ok && ts > 0 {
		out["sentAt"] = int64(ts) * 1000
	}
	return out
}
