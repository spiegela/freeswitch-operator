package runner

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"testing"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// TestEndpointTLS connects to each endpoint with a certificate from the runner's CA, as the edge does: each bad
// certificate is refused for its own fault, so the good one taken shows it is the only one.
func TestEndpointTLS(t *testing.T) {
	ca, err := newRunnerCA()
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{ca: ca}
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(ca.pem)
	connect := func(endpoint, sni string, roots *x509.CertPool) error {
		conf := &tls.Config{}
		if err := r.endpointTLS(endpoint, conf); err != nil {
			t.Fatal(err)
		}
		l, err := tls.Listen("tcp", "127.0.0.1:0", conf)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		go func() {
			if c, err := l.Accept(); err == nil {
				_ = c.(*tls.Conn).Handshake()
				_ = c.Close()
			}
		}()
		c, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{ServerName: sni, RootCAs: roots})
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := connect(scenario.PeerEndpointTLSRunnerCA, peerName, trusted); err != nil {
		t.Errorf("the good certificate: %v", err)
	}
	var invalid x509.CertificateInvalidError
	if err := connect(scenario.PeerEndpointTLSExpired, peerName, trusted); !errors.As(err, &invalid) || invalid.Reason != x509.Expired {
		t.Errorf("the expired certificate: %v", err)
	}
	var host x509.HostnameError
	if err := connect(scenario.PeerEndpointTLSWrongName, peerName, trusted); !errors.As(err, &host) {
		t.Errorf("the certificate for another name: %v", err)
	}
	var unknown x509.UnknownAuthorityError
	if err := connect(scenario.PeerEndpointTLSUnknownCA, peerName, x509.NewCertPool()); !errors.As(err, &unknown) {
		t.Errorf("the certificate from an unknown CA: %v", err)
	}
	if err := connect(scenario.PeerEndpointTLSRunnerCA, "elsewhere.example.test", trusted); !tlsRefused(err) {
		t.Errorf("a connection naming another host: %v", err)
	}
}
