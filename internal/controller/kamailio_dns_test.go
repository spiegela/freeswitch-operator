package controller

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDNS answers A and AAAA queries for the names in records, NXDOMAIN for others, on a local UDP port.
func fakeDNS(t *testing.T, records map[string][]netip.Addr, ttl uint32) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf[:n]) != nil || len(q.Questions) != 1 {
				continue
			}
			question := q.Questions[0]
			addrs, ok := records[question.Name.String()]
			resp := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true}, Questions: q.Questions}
			if !ok {
				resp.RCode = dnsmessage.RCodeNameError
			}
			for _, a := range addrs {
				h := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: ttl}
				switch {
				case a.Is4() && question.Type == dnsmessage.TypeA:
					resp.Answers = append(resp.Answers, dnsmessage.Resource{Header: h, Body: &dnsmessage.AResource{A: a.As4()}})
				case a.Is6() && question.Type == dnsmessage.TypeAAAA:
					resp.Answers = append(resp.Answers, dnsmessage.Resource{Header: h, Body: &dnsmessage.AAAAResource{AAAA: a.As16()}})
				}
			}
			out, _ := resp.Pack()
			_, _ = conn.WriteTo(out, from)
		}
	}()
	return conn.LocalAddr().String()
}

func TestLookupAddrs(t *testing.T) {
	v4, v6 := netip.MustParseAddr("192.0.2.7"), netip.MustParseAddr("2001:db8::7")
	server := fakeDNS(t, map[string][]netip.Addr{"sip.example.com.": {v4, v6}, "v6only.example.com.": {v6}}, 42)
	addrs, ttl, err := lookupAddrs(context.Background(), server, "sip.example.com")
	if err != nil || !slices.Equal(addrs, []netip.Addr{v4, v6}) || ttl != 42*time.Second {
		t.Fatalf("got %v %s %v", addrs, ttl, err)
	}
	if addrs, _, err := lookupAddrs(context.Background(), server, "v6only.example.com."); err != nil || !slices.Equal(addrs, []netip.Addr{v6}) {
		t.Fatalf("v6 only: got %v %v", addrs, err)
	}
	if _, _, err := lookupAddrs(context.Background(), server, "gone.example.com"); !errors.Is(err, errNXDomain) {
		t.Fatalf("missing name: %v", err)
	}
}

type stubResolver struct {
	addrs map[string][]netip.Addr
	ttl   time.Duration
	err   error
	calls int
}

func (s *stubResolver) Resolve(_ context.Context, name string) ([]netip.Addr, time.Duration, error) {
	s.calls++
	return s.addrs[name], s.ttl, s.err
}

func TestNameCache(t *testing.T) {
	ctx := context.Background()
	a1, a2 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	res := &stubResolver{addrs: map[string][]netip.Addr{"a.example.com": {a1}}, ttl: time.Second}
	var c nameCache
	now := time.Unix(1000, 0)
	got, errs, next := c.resolve(ctx, res, now, []string{"a.example.com"}, nil)
	if !slices.Equal(got["a.example.com"], []netip.Addr{a1}) || len(errs) != 0 || next != minNameTTL {
		t.Fatalf("first: %v %v %s (a 1 s TTL is held for the floor)", got, errs, next)
	}
	// Within the TTL the cache answers; after it, the resolver again, with the name's new address.
	res.addrs["a.example.com"] = []netip.Addr{a2}
	if got, _, next := c.resolve(ctx, res, now.Add(2*time.Second), []string{"a.example.com"}, nil); res.calls != 1 || got["a.example.com"][0] != a1 || next != 3*time.Second {
		t.Fatalf("cached: %v next %s calls %d", got, next, res.calls)
	}
	if got, _, _ := c.resolve(ctx, res, now.Add(minNameTTL), []string{"a.example.com"}, nil); got["a.example.com"][0] != a2 {
		t.Fatalf("expired: %v", got)
	}
	// A failure keeps the last addresses and says why; a name never resolved falls back on the Peer's status.
	res.err = errors.New("servfail")
	got, errs, next = c.resolve(ctx, res, now.Add(time.Hour), []string{"a.example.com", "b.example.com"}, map[string][]netip.Addr{"b.example.com": {a1}})
	if got["a.example.com"][0] != a2 || got["b.example.com"][0] != a1 || len(errs) != 2 || next != nameRetry {
		t.Fatalf("failed: %v %v %s", got, errs, next)
	}
	// The TTL's ceiling.
	res.err, res.ttl = nil, 24*time.Hour
	if _, _, next := c.resolve(ctx, res, now.Add(2*time.Hour), []string{"a.example.com"}, nil); next != maxNameTTL {
		t.Fatalf("ceiling: %s", next)
	}
}
