package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// peerAvailableWait is how long waitPeerAvailable waits by default: two missed probes 10 s apart, the operator's next
// look, and slack.
const peerAvailableWait = 90 * time.Second

// endpoint is a peer destination the runner serves: it answers OPTIONS with 200, an INVITE with 200 and an offer of
// silence, and anything else with 200, and records the calls that reach it, until it is taken down. It counts the
// OPTIONS it receives, down or not.
type endpoint struct {
	name    string
	probed  bool // the Peer asked for health checks
	conn    *net.UDPConn
	down    atomic.Bool
	options atomic.Int64
	mu      sync.Mutex
	calls   []string // X-Sipbench-Call of each INVITE
}

// endpoints are a scenario's peer endpoints, by name.
type endpoints map[string]*endpoint

// startEndpoints listens for each of the scenario's Peers' destinations, on the address the edge reaches the runner
// at, and returns them with the URI each Peer's destination gets.
func (r *Runner) startEndpoints(s *scenario.Scenario) (endpoints, map[string]string, error) {
	eps := endpoints{}
	uris := map[string]string{}
	var host string
	for _, p := range s.Peers {
		for _, d := range p.Destinations {
			if d.Endpoint == scenario.PeerEndpointMock {
				uri, err := mockURI(r.cfg.MockSIP)
				if err != nil {
					eps.stop()
					return nil, nil, err
				}
				uris[d.Endpoint] = uri
				continue
			}
			if host == "" {
				h, err := localHostToward(r.cfg.Edge)
				if err != nil {
					eps.stop()
					return nil, nil, err
				}
				host = h
			}
			if d.Endpoint == scenario.PeerEndpointTarget {
				_, tport, err := net.SplitHostPort(r.cfg.TargetListen)
				if err != nil {
					eps.stop()
					return nil, nil, fmt.Errorf("peer endpoint %s: no transfer target: %w", d.Endpoint, err)
				}
				uris[d.Endpoint] = "sip:" + net.JoinHostPort(host, tport)
				continue
			}
			if port, ok := scenario.TLSEndpoints[d.Endpoint]; ok {
				uris[d.Endpoint] = "sip:" + net.JoinHostPort(host, strconv.Itoa(port))
				continue
			}
			port := scenario.PeerEndpointPort + int(d.Endpoint[0]-'a')
			conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
			if err != nil {
				eps.stop()
				return nil, nil, fmt.Errorf("peer endpoint %s: %w", d.Endpoint, err)
			}
			ep := &endpoint{name: d.Endpoint, probed: d.HealthCheck == nil || *d.HealthCheck, conn: conn}
			eps[d.Endpoint] = ep
			uris[d.Endpoint] = "sip:" + net.JoinHostPort(host, strconv.Itoa(port))
			go ep.serve(host)
		}
	}
	return eps, uris, nil
}

// mockURI is the mock backend's SIP address (host:port) as a destination's URI, with the host resolved here:
// Kamailio would resolve a short name in its own namespace, not the runner's.
func mockURI(mockSIP string) (string, error) {
	addr, port, err := mockAddr(mockSIP)
	if err != nil {
		return "", err
	}
	return "sip:" + net.JoinHostPort(addr, port), nil
}

// mockAddr is the mock backend's address and port: its name resolved (a headless Service: the pod's own address,
// which the edge sees its requests come from).
func mockAddr(mockSIP string) (addr, port string, err error) {
	host, port, err := net.SplitHostPort(mockSIP)
	if err != nil {
		return "", "", fmt.Errorf("mock backend SIP address %q: %w", mockSIP, err)
	}
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return "", "", fmt.Errorf("resolving the mock backend %s: %w", host, err)
	}
	return addrs[0], port, nil
}

// localHostToward is the runner's own address on the way to addr (host:port): where the edge reaches it.
func localHostToward(addr string) (string, error) {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return "", fmt.Errorf("finding the runner's address toward %s: %w", addr, err)
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

func (ep *endpoint) serve(host string) {
	buf := make([]byte, 65535)
	for {
		n, from, err := ep.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		msg, err := sip.ParseMessage(buf[:n])
		if err != nil {
			continue
		}
		req, ok := msg.(*sip.Request)
		if !ok || req.Method == sip.ACK {
			continue
		}
		// A probe counts even while the endpoint is down: it was probed, and didn't answer.
		if req.Method == sip.OPTIONS {
			ep.options.Add(1)
		}
		if ep.down.Load() {
			continue
		}
		if res := ep.answer(req, host); res != nil {
			_, _ = ep.conn.WriteToUDP([]byte(res.String()), from)
		}
	}
}

// answer is the endpoint's response to a request.
func (ep *endpoint) answer(req *sip.Request, host string) *sip.Response {
	switch req.Method {
	case sip.INVITE:
		if h := req.GetHeader("X-Sipbench-Call"); h != nil {
			ep.mu.Lock()
			if !slices.Contains(ep.calls, h.Value()) {
				ep.calls = append(ep.calls, h.Value())
			}
			ep.mu.Unlock()
		}
		port := ep.conn.LocalAddr().(*net.UDPAddr).Port
		sdp := fmt.Sprintf("v=0\r\no=sipbench 1 1 IN IP4 %[1]s\r\ns=-\r\nc=IN IP4 %[1]s\r\nt=0 0\r\nm=audio %[2]d RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n", host, 40000+port%1000)
		res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", []byte(sdp))
		if to := res.To(); to != nil {
			if _, ok := to.Params.Get("tag"); !ok {
				to.Params.Add("tag", "ep-"+ep.name)
			}
		}
		res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: req.Recipient.Scheme, User: "peer", Host: host, Port: port}})
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		return res
	}
	return sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
}

// reached names the endpoints a call (its X-Sipbench-Call) reached.
func (eps endpoints) reached(benchCall string) []string {
	var out []string
	for name, ep := range eps {
		ep.mu.Lock()
		if slices.Contains(ep.calls, benchCall) {
			out = append(out, name)
		}
		ep.mu.Unlock()
	}
	slices.Sort(out)
	return out
}

// probeFailures are the endpoints Kamailio probed though their Peer asked for no health checks, or never probed
// though it asked for them.
func (eps endpoints) probeFailures() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(eps)) {
		ep := eps[name]
		switch n := ep.options.Load(); {
		case !ep.probed && n > 0:
			out = append(out, fmt.Sprintf("peer endpoint %s (healthCheck: false) was probed %d times", name, n))
		case ep.probed && n == 0:
			out = append(out, fmt.Sprintf("peer endpoint %s was never probed", name))
		}
	}
	return out
}

func (eps endpoints) stop() {
	for _, ep := range eps {
		_ = ep.conn.Close()
	}
}

// waitPeerAvailable waits until the Peer's Available condition has the message on every KamailioCluster it names.
func (r *Runner) waitPeerAvailable(ctx context.Context, w *scenario.PeerAvailable) (string, error) {
	wctx, cancel := context.WithTimeout(ctx, msOr(w.TimeoutMs, peerAvailableWait))
	defer cancel()
	var last map[string]string
	for {
		got, err := r.cfg.Fleet.PeerAvailable(wctx, w.Peer)
		if err == nil {
			last = got
			if len(got) > 0 && !slices.ContainsFunc(slices.Collect(maps.Values(got)), func(m string) bool { return m != w.Message }) {
				return fmt.Sprintf("Peer %s: Available says %q on %d KamailioCluster(s)", w.Peer, w.Message, len(got)), nil
			}
		}
		select {
		case <-wctx.Done():
			return "", errors.Join(fmt.Errorf("peer %s: Available never said %q: %v", w.Peer, w.Message, last), err)
		case <-time.After(2 * time.Second):
		}
	}
}
