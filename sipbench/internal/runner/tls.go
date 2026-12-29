package runner

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/netem"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// tlsTargets are the ports the transfer target answers on as a TLS peer, by peer endpoint.
var tlsTargets = map[string]int{
	scenario.PeerEndpointSRTP: scenario.SRTPPort,
	scenario.PeerEndpointTLS:  scenario.TLSPort,
}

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

// tlsDiago is a SIP end over TLS at host and port (0: any), offering and answering SRTP or plain RTP.
func (r *Runner) tlsDiago(host string, port int, srtp bool, codecs []media.Codec, log *slog.Logger) (*diago.Diago, *sipgo.UserAgent, error) {
	conf, err := peerTLS(r.cfg.TLSEdge, r.cfg.TLSDir)
	if err != nil {
		return nil, nil, err
	}
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("sipbench"), sipgo.WithUserAgenTLSConfig(conf))
	if err != nil {
		return nil, nil, err
	}
	tr := diago.Transport{Transport: scenario.TransportTLS, BindHost: host, BindPort: port, TLSConf: conf, TLSURINoSIPS: true}
	if srtp {
		tr.MediaSRTP = 1 // SDES
	}
	return diago.NewDiago(ua, diago.WithTransport(tr), diago.WithMediaConfig(diago.MediaConfig{Codecs: codecs}), diago.WithLogger(log)), ua, nil
}

// tlsCaller is a call's SIP over TLS, on connections of its own, until ctx ends.
func (r *Runner) tlsCaller(ctx context.Context, srtp bool, codecs []media.Codec, log *slog.Logger, serve diago.ServeDialogFunc) (*diago.Diago, error) {
	ip, err := netem.LocalIPToward(r.cfg.Edge)
	if err != nil {
		return nil, err
	}
	dg, ua, err := r.tlsDiago(ip.String(), 0, srtp, codecs, log)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { _ = ua.Close() })
	return dg, dg.ServeBackground(ctx, serve)
}
