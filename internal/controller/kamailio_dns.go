package controller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A Peer's DNS names are resolved again at their records' TTL, kept within these bounds: a TTL of 0 would have
// every reconcile resolve, and a day-long one would miss a move for a day. A name that fails is tried again after
// nameRetry, with its last addresses in use meanwhile.
const (
	minNameTTL = 5 * time.Second
	maxNameTTL = 5 * time.Minute
	nameRetry  = 30 * time.Second
)

// NameResolver looks up a DNS name's addresses (A and AAAA) and how long they may be kept.
type NameResolver interface {
	Resolve(ctx context.Context, name string) ([]netip.Addr, time.Duration, error)
}

// nameCache holds each name's last answer until it expires, for every fleet the reconciler runs.
type nameCache struct {
	mu    sync.Mutex
	names map[string]cachedName
}

type cachedName struct {
	addrs   []netip.Addr
	err     error
	expires time.Time
}

// resolve gives each name's addresses, from the cache until they expire, then from the resolver. A name that fails
// keeps the addresses it had (the cache's, else last, from the Peers' status), and errs says why. next is how long
// until the soonest name is due again.
func (c *nameCache) resolve(ctx context.Context, res NameResolver, now time.Time, names []string, last map[string][]netip.Addr) (addrs map[string][]netip.Addr, errs map[string]error, next time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names == nil {
		c.names = map[string]cachedName{}
	}
	addrs, errs = map[string][]netip.Addr{}, map[string]error{}
	for _, n := range names {
		e, ok := c.names[n]
		if !ok || !now.Before(e.expires) {
			got, ttl, err := res.Resolve(ctx, n)
			switch {
			case err != nil:
				prev := e.addrs
				if !ok {
					prev = last[n]
				}
				e = cachedName{addrs: prev, err: err, expires: now.Add(nameRetry)}
			default:
				e = cachedName{addrs: got, expires: now.Add(min(max(ttl, minNameTTL), maxNameTTL))}
			}
			c.names[n] = e
		}
		addrs[n] = e.addrs
		if e.err != nil {
			errs[n] = e.err
		}
		next = minPositive(next, e.expires.Sub(now))
	}
	return addrs, errs, next
}

// dnsResolver asks the first nameserver in /etc/resolv.conf (the cluster's DNS, in a pod) over UDP. Names are
// taken as fully qualified: no search domains.
// shortcut: no TCP retry of a truncated answer; a name with more addresses than fit in 1232 bytes would need one.
type dnsResolver struct {
	once   sync.Once
	server string
	err    error
}

func (d *dnsResolver) Resolve(ctx context.Context, name string) ([]netip.Addr, time.Duration, error) {
	d.once.Do(func() { d.server, d.err = resolvConfServer("/etc/resolv.conf") })
	if d.err != nil {
		return nil, 0, d.err
	}
	return lookupAddrs(ctx, d.server, name)
}

// resolvConfServer is the first nameserver a resolv.conf names, with port 53.
func resolvConfServer(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "nameserver" {
			return net.JoinHostPort(fields[1], "53"), nil
		}
	}
	return "", fmt.Errorf("%s names no nameserver", path)
}

// lookupAddrs asks server for name's A and AAAA records. The TTL is the shortest among them (CNAMEs followed by
// the server included).
func lookupAddrs(ctx context.Context, server, name string) ([]netip.Addr, time.Duration, error) {
	fqdn, err := dnsmessage.NewName(strings.TrimSuffix(name, ".") + ".")
	if err != nil {
		return nil, 0, err
	}
	var addrs []netip.Addr
	ttl := maxNameTTL
	for _, t := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		answers, err := queryDNS(ctx, server, fqdn, t)
		if err != nil {
			return nil, 0, fmt.Errorf("resolving %s: %w", name, err)
		}
		for _, a := range answers {
			ttl = min(ttl, time.Duration(a.Header.TTL)*time.Second)
			switch b := a.Body.(type) {
			case *dnsmessage.AResource:
				addrs = append(addrs, netip.AddrFrom4(b.A))
			case *dnsmessage.AAAAResource:
				addrs = append(addrs, netip.AddrFrom16(b.AAAA))
			}
		}
	}
	if len(addrs) == 0 {
		return nil, 0, fmt.Errorf("%s has no A or AAAA records", name)
	}
	return addrs, ttl, nil
}

var errNXDomain = errors.New("no such name")

func queryDNS(ctx context.Context, server string, name dnsmessage.Name, t dnsmessage.Type) ([]dnsmessage.Resource, error) {
	id := uint16(rand.UintN(1 << 16))
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: name, Type: t, Class: dnsmessage.ClassINET}); err != nil {
		return nil, err
	}
	q, err := b.Finish()
	if err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(qctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := qctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 1232)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		var m dnsmessage.Message
		if err := m.Unpack(buf[:n]); err != nil || m.ID != id || !m.Response {
			continue // not our answer
		}
		switch m.RCode {
		case dnsmessage.RCodeSuccess:
			return m.Answers, nil
		case dnsmessage.RCodeNameError:
			return nil, errNXDomain
		default:
			return nil, fmt.Errorf("server answered %s", m.RCode)
		}
	}
}
