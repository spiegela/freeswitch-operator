package netem

import (
	"encoding/binary"
	"net"
	"net/netip"
	"time"
)

// HEPCaptureID is the capture ID the runner's HEP copies carry.
const HEPCaptureID = 9

// HEP sends HEPv3 copies of SIP messages to a call tracer, as an edge component capturing its traffic does
// (internal/calltrace reads them). It is safe for concurrent use.
type HEP struct{ conn net.Conn }

// DialHEP sends copies to addr (host:port, UDP).
func DialHEP(addr string) (*HEP, error) {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return nil, err
	}
	return &HEP{conn: c}, nil
}

// Close stops sending.
func (h *HEP) Close() error { return h.conn.Close() }

// send copies one message from src to dst; it drops the copy if either address isn't UDP.
func (h *HEP) send(b []byte, src, dst net.Addr) {
	s, ok1 := src.(*net.UDPAddr)
	d, ok2 := dst.(*net.UDPAddr)
	if h == nil || !ok1 || !ok2 {
		return
	}
	_, _ = h.conn.Write(encodeHEP(time.Now(), s.AddrPort(), d.AddrPort(), b))
}

// encodeHEP is internal/calltrace's EncodeHEP, for SIP over UDP from this capture point.
func encodeHEP(at time.Time, src, dst netip.AddrPort, payload []byte) []byte {
	b := []byte("HEP3\x00\x00")
	chunk := func(typ uint16, v []byte) {
		b = binary.BigEndian.AppendUint16(b, 0)
		b = binary.BigEndian.AppendUint16(b, typ)
		b = binary.BigEndian.AppendUint16(b, uint16(6+len(v))) //nolint:gosec // a UDP datagram's worth
		b = append(b, v...)
	}
	s, d := src.Addr().Unmap(), dst.Addr().Unmap()
	if s.Is4() && d.Is4() {
		chunk(1, []byte{2})
		chunk(3, s.AsSlice())
		chunk(4, d.AsSlice())
	} else {
		chunk(1, []byte{10})
		s16, d16 := src.Addr().As16(), dst.Addr().As16()
		chunk(5, s16[:])
		chunk(6, d16[:])
	}
	chunk(2, []byte{17}) // UDP
	chunk(7, binary.BigEndian.AppendUint16(nil, src.Port()))
	chunk(8, binary.BigEndian.AppendUint16(nil, dst.Port()))
	chunk(9, binary.BigEndian.AppendUint32(nil, uint32(at.Unix())))             //nolint:gosec // HEP's own width
	chunk(10, binary.BigEndian.AppendUint32(nil, uint32(at.Nanosecond()/1000))) //nolint:gosec // under 1e6
	chunk(11, []byte{1})                                                        // SIP
	chunk(12, binary.BigEndian.AppendUint32(nil, HEPCaptureID))
	chunk(15, payload)
	binary.BigEndian.PutUint16(b[4:], uint16(len(b))) //nolint:gosec // a UDP datagram's worth
	return b
}
