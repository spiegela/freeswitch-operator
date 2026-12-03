package netem

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// The tracer gets the far end's view: what the runner sent that got through, and everything it was sent.
func TestTraceMirror(t *testing.T) {
	tracer, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tracer.Close() }()
	h, err := DialHEP(tracer.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	a, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	trace := NewTrace()
	trace.Mirror(h)
	c := NewConn(a, NewSIPRules([]*Impairment{
		mustParse(t, Spec{Link: LinkCarrierEdge, Direction: ToEdge, Traffic: "sip", Drop: "every ACK"}),
	}), trace)
	defer func() { _ = c.Close() }()

	invite := []byte("INVITE sip:a@b SIP/2.0\r\nCSeq: 1 INVITE\r\n\r\n")
	ack := []byte("ACK sip:a@b SIP/2.0\r\nCSeq: 1 ACK\r\n\r\n")
	ok := []byte("SIP/2.0 200 OK\r\nCSeq: 1 INVITE\r\n\r\n")
	for _, m := range [][]byte{invite, ack} {
		if _, err := c.WriteTo(m, b.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.WriteTo(ok, a.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	src, dst := a.LocalAddr().(*net.UDPAddr), b.LocalAddr().(*net.UDPAddr)
	want := []struct {
		payload      []byte
		sport, dport int
	}{{invite, src.Port, dst.Port}, {ok, dst.Port, src.Port}}
	buf := make([]byte, 1500)
	for i, w := range want {
		_ = tracer.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := tracer.ReadFrom(buf)
		if err != nil {
			t.Fatalf("copy %d: %v", i+1, err)
		}
		p := buf[:n]
		if !bytes.HasPrefix(p, []byte("HEP3")) || int(binary.BigEndian.Uint16(p[4:])) != n ||
			!bytes.HasSuffix(p, w.payload) || !bytes.Contains(p, binary.BigEndian.AppendUint16(nil, uint16(w.sport))) {
			t.Errorf("copy %d: % x", i+1, p)
		}
	}
	_ = tracer.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := tracer.ReadFrom(buf); err == nil {
		t.Errorf("a copy of the dropped ACK: % x", buf[:n])
	}
}
