package runner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/netem"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// peerName is the runner's name as a TLS peer: its certificate's, and its Peers' tls.serverName.
const peerName = "pbx.example.test"

// deadPort is where a TLS caller's Contact says it listens. Nothing does: a request of the edge's in the call reaches
// it over the connection it opened, or not at all.
const deadPort = 1

// keepaliveWait is how long a TLS caller waits for the answer to a keepalive before it gives its connection up.
const keepaliveWait = 5 * time.Second

// peerTLS is the runner's side of TLS with the edge, from tls.crt, tls.key and ca.crt in dir: its certificate, and
// the edge's checked against that CA and the name the edge is called at.
func peerTLS(edge, dir string) (*tls.Config, error) {
	name, _, err := net.SplitHostPort(edge)
	if err != nil {
		return nil, fmt.Errorf("the edge's TLS address: %w", err)
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("the runner's TLS certificate: %w", err)
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in " + filepath.Join(dir, "ca.crt"))
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12}, nil
}

// legacyCipher has conf negotiate TLS 1.2 with AES256-SHA, and nothing else.
func legacyCipher(conf *tls.Config) {
	conf.MaxVersion = tls.VersionTLS12
	conf.CipherSuites = []uint16{tls.TLS_RSA_WITH_AES_256_CBC_SHA}
}

// runnerCA is a certificate authority of the runner's own, for certificates cert-manager won't issue.
type runnerCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newRunnerCA() (*runnerCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "sipbench runner CA"},
		NotBefore: time.Now().Add(-72 * time.Hour), NotAfter: time.Now().Add(72 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &runnerCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}, nil
}

// issue is a certificate for name that expires at notAfter.
func (ca *runnerCA) issue(name string, notAfter time.Time) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

// endpointTLS makes conf the named endpoint's (scenario.TLSEndpoints): its certificate and ciphers, for an edge that
// names it (SNI).
func (r *Runner) endpointTLS(name string, conf *tls.Config) error {
	certName, notAfter := peerName, time.Now().Add(48*time.Hour)
	switch name {
	case scenario.PeerEndpointTLSLegacy:
		legacyCipher(conf)
	case scenario.PeerEndpointTLSExpired:
		notAfter = time.Now().Add(-24 * time.Hour)
	case scenario.PeerEndpointTLSWrongName:
		certName = "other.example.test"
	}
	switch name {
	case scenario.PeerEndpointTLSRunnerCA, scenario.PeerEndpointTLSExpired, scenario.PeerEndpointTLSWrongName, scenario.PeerEndpointTLSUnknownCA:
		cert, err := r.ca.issue(certName, notAfter)
		if err != nil {
			return err
		}
		conf.Certificates = []tls.Certificate{cert}
	}
	conf.GetConfigForClient = func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		if h.ServerName != peerName {
			return nil, fmt.Errorf("the edge named %q (SNI), want %s", h.ServerName, peerName)
		}
		return nil, nil // conf itself
	}
	return nil
}

// tlsTarget is the transfer target as the named TLS peer endpoint, at host and port.
func (r *Runner) tlsTarget(name, host string, port int) (*diago.Diago, error) {
	conf, err := peerTLS(r.cfg.TLSEdge, r.cfg.TLSDir)
	if err != nil {
		return nil, err
	}
	if err := r.endpointTLS(name, conf); err != nil {
		return nil, err
	}
	codecs := []media.Codec{media.CodecAudioUlaw, media.CodecAudioAlaw, media.CodecTelephoneEvent8000}
	tr := diago.Transport{BindHost: host, BindPort: port, TLSConf: conf}
	dg, _, err := tlsDiago(tr, name == scenario.PeerEndpointSRTP, codecs, r.log.With("end", "target", "endpoint", name))
	return dg, err
}

// tlsDiago is a SIP end over TLS on tr, offering and answering SRTP or plain RTP.
func tlsDiago(tr diago.Transport, srtp bool, codecs []media.Codec, log *slog.Logger) (*diago.Diago, *sipgo.UserAgent, error) {
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("sipbench"), sipgo.WithUserAgenTLSConfig(tr.TLSConf))
	if err != nil {
		return nil, nil, err
	}
	tr.Transport, tr.TLSURINoSIPS = scenario.TransportTLS, true
	if srtp {
		tr.MediaSRTP = 1 // SDES
	}
	return diago.NewDiago(ua, diago.WithTransport(tr), diago.WithMediaConfig(diago.MediaConfig{Codecs: codecs}), diago.WithLogger(log)), ua, nil
}

// tlsCaller is a call's SIP over TLS, on a connection of its own, until ctx ends. It listens nowhere (deadPort), and
// sends no ;alias.
func (r *Runner) tlsCaller(ctx context.Context, c scenario.Call, codecs []media.Codec, log *slog.Logger) (*diago.Diago, error) {
	ip, err := netem.LocalIPToward(r.cfg.Edge)
	if err != nil {
		return nil, err
	}
	conf, err := peerTLS(r.cfg.TLSEdge, r.cfg.TLSDir)
	if err != nil {
		return nil, err
	}
	if c.LegacyCipher {
		legacyCipher(conf)
	}
	dg, ua, err := tlsDiago(diago.Transport{BindHost: ip.String(), ExternalPort: deadPort, TLSConf: conf}, c.SRTP, codecs, log)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { _ = ua.Close() })
	if c.KeepaliveMs > 0 {
		client, err := sipgo.NewClient(ua)
		if err != nil {
			return nil, err
		}
		go r.keepalive(ctx, ua, client, time.Duration(c.KeepaliveMs)*time.Millisecond, log)
	}
	return dg, nil
}

// keepalive sends the edge an OPTIONS every so often on ua's connection to it, until ctx ends. One with no answer
// closes the connection, and the next opens another, as a peer does when the edge's node is lost.
func (r *Runner) keepalive(ctx context.Context, ua *sipgo.UserAgent, client *sipgo.Client, every time.Duration, log *slog.Logger) {
	addr, err := net.ResolveTCPAddr("tcp", r.cfg.TLSEdge)
	if err != nil {
		log.Warn("keepalive", "error", err)
		return
	}
	var edge sip.Uri
	if err := sip.ParseUri("sip:"+r.cfg.TLSEdge, &edge); err != nil {
		log.Warn("keepalive", "error", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		req := sip.NewRequest(sip.OPTIONS, edge)
		req.SetTransport("TLS")
		octx, cancel := context.WithTimeout(ctx, keepaliveWait)
		_, err := client.Do(octx, req)
		cancel()
		if err == nil || ctx.Err() != nil {
			continue
		}
		log.Info("no answer to a keepalive: closing the connection", "error", err)
		if conn, err := ua.TransportLayer().GetConnection("tls", addr.String()); err == nil {
			_ = conn.Close()
		}
	}
}

// tlsRefused reports whether err is the far end's TLS alert.
func tlsRefused(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "remote error"
}

// edgeCertificate is the serial number of the certificate a new connection to the edge gets.
func (r *Runner) edgeCertificate(ctx context.Context) (string, error) {
	conf, err := peerTLS(r.cfg.TLSEdge, r.cfg.TLSDir)
	if err != nil {
		return "", err
	}
	conn, err := (&tls.Dialer{Config: conf}).DialContext(ctx, "tcp", r.cfg.TLSEdge)
	if err != nil {
		return "", fmt.Errorf("connecting to the edge over TLS: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0].SerialNumber.Text(16), nil
}

// renewCertificate has cert-manager renew the edge's certificate, and waits until a new connection gets the new one,
// failing if a Kamailio restarted or rolled meanwhile.
func (r *Runner) renewCertificate(ctx context.Context, w *scenario.Wait) (string, error) {
	f := r.cfg.Fleet
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return "", err
	}
	old, err := r.edgeCertificate(ctx)
	if err != nil {
		return "", err
	}
	start := time.Now()
	if err := f.RenewCertificate(ctx); err != nil {
		return "", err
	}
	wctx, cancel := context.WithTimeout(ctx, msOr(w.TimeoutMs, 2*time.Minute))
	defer cancel()
	serial := old
	for serial == old {
		select {
		case <-wctx.Done():
			return "", errors.Join(fmt.Errorf("the edge still serves certificate %s, %s after its renewal", old, time.Since(start).Round(time.Second)), err)
		case <-time.After(time.Second):
		}
		var got string
		if got, err = r.edgeCertificate(wctx); err == nil {
			serial = got
		}
	}
	took := time.Since(start).Round(time.Second)
	after, err := f.ProxyPods(ctx)
	if err != nil {
		return "", err
	}
	if !maps.Equal(before, after) {
		return "", fmt.Errorf("a Kamailio pod restarted, rolled or was replaced: before %v, after %v", before, after)
	}
	return fmt.Sprintf("the edge serves certificate %s in place of %s, %s after the renewal, with no restart or roll", serial, old, took), nil
}
