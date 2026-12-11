/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

// testCA is a certificate that can sign others, with its PEM.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var testNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

// fataler is what newTestCert needs of a test: testing.T and Ginkgo's GinkgoT both have it.
type fataler interface {
	Helper()
	Fatal(args ...any)
}

func newTestCert(t fataler, cn string, parent *testCA, isCA bool, names []string, notAfter time.Time) (*testCA, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: testNow.Add(-time.Hour), NotAfter: notAfter, DNSNames: names,
		IsCA: isCA, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	signer, signerKey := tmpl, key
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	keyDER, _ := x509.MarshalECPrivateKey(key)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})},
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestCheckServingCertificate(t *testing.T) {
	later := testNow.Add(90 * 24 * time.Hour)
	root, _ := newTestCert(t, "root", nil, true, nil, later)
	inter, _ := newTestCert(t, "intermediate", root, true, nil, later)
	leaf, leafKey := newTestCert(t, "sbc", inter, false, []string{"sbc.example.com"}, later)
	other, _ := newTestCert(t, "other", inter, false, []string{"sbc.example.com"}, later)
	expired, expiredKey := newTestCert(t, "sbc", inter, false, []string{"sbc.example.com"}, testNow.Add(-time.Minute))
	full := slices.Concat(leaf.pem, inter.pem)

	cases := []struct {
		name       string
		cert, key  []byte
		ca         []byte
		names      []string
		wantErr    string
		wantLength int
	}{
		{name: "leaf and intermediate, root in ca.crt", cert: full, key: leafKey, ca: root.pem, names: []string{"sbc.example.com"}, wantLength: 2},
		{name: "the root in tls.crt too", cert: slices.Concat(full, root.pem), key: leafKey, names: []string{"sbc.example.com"}, wantLength: 3},
		{name: "leaf alone", cert: leaf.pem, key: leafKey, ca: root.pem, names: []string{"sbc.example.com"}, wantErr: "chain is incomplete"},
		{name: "no root anywhere", cert: full, key: leafKey, names: []string{"sbc.example.com"}, wantErr: "chain is incomplete"},
		{name: "wrong name", cert: full, key: leafKey, ca: root.pem, names: []string{"sbc.example.org"}, wantErr: "doesn't hold sbc.example.org"},
		{name: "an extra name missing", cert: full, key: leafKey, ca: root.pem, names: []string{"sbc.example.com", "east.example.com"}, wantErr: "doesn't hold east.example.com"},
		{name: "expired", cert: slices.Concat(expired.pem, inter.pem), key: expiredKey, ca: root.pem, names: []string{"sbc.example.com"}, wantErr: "is valid from"},
		{name: "another certificate's key", cert: slices.Concat(other.pem, inter.pem), key: leafKey, ca: root.pem, names: []string{"sbc.example.com"}, wantErr: "key doesn't match"},
		{name: "out of order", cert: slices.Concat(leaf.pem, root.pem, inter.pem), key: leafKey, names: []string{"sbc.example.com"}, wantErr: "doesn't sign"},
		{name: "empty", wantErr: "no tls.crt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chain, err := checkServingCertificate(c.cert, c.key, c.ca, c.names, testNow, x509.NewCertPool())
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(chain) != c.wantLength {
				t.Fatalf("chain has %d certificates, want %d", len(chain), c.wantLength)
			}
		})
	}

	st := tlsStatus(mustChain(t, full))
	if st.NotAfter == nil || len(st.Chain) != 2 || st.Chain[0].Subject != "CN=sbc" || chainTop(st) != "CN=root" || len(st.Chain[0].SHA256) != 64 {
		t.Fatalf("status = %+v", st)
	}
}

func mustChain(t *testing.T, p []byte) []*x509.Certificate {
	t.Helper()
	c, err := parseCertificates(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIssuerAnnotations(t *testing.T) {
	names := []string{"sbc.example.com", "east.example.com"}
	cases := []struct {
		name            string
		ann             map[string]string
		want            issuerSpec
		has             bool
		unsupported     []string
		invalidContains []string
	}{
		{name: "none", ann: map[string]string{"other.io/x": "y"}},
		{name: "cluster issuer with timings", ann: map[string]string{annClusterIssuer: "public-ca", annDuration: "2160h", annRenewBefore: "720h", annCommonName: "sbc.example.com"},
			has: true, want: issuerSpec{name: "public-ca", kind: "ClusterIssuer", group: "cert-manager.io", duration: "2160h", renewBefore: "720h", commonName: "sbc.example.com"}},
		{name: "external issuer", ann: map[string]string{annIssuer: "vault", annIssuerKind: "VaultIssuer", annIssuerGroup: "issuers.example.com"},
			has: true, want: issuerSpec{name: "vault", kind: "VaultIssuer", group: "issuers.example.com"}},
		{name: "misspelt issuer key", ann: map[string]string{"cert-manager.io/cluster-isuer": "public-ca"},
			unsupported: []string{"cert-manager.io/cluster-isuer"}},
		{name: "unsupported shim keys beside a good issuer", ann: map[string]string{annIssuer: "ca", "cert-manager.io/usages": "server auth", "cert-manager.io/private-key-algorithm": "ECDSA"},
			has: true, want: issuerSpec{name: "ca", kind: "Issuer", group: "cert-manager.io"}, unsupported: []string{"cert-manager.io/private-key-algorithm", "cert-manager.io/usages"}},
		{name: "both issuers", ann: map[string]string{annIssuer: "a", annClusterIssuer: "b"}, has: true, invalidContains: []string{"set only one"}},
		{name: "bad values", ann: map[string]string{annClusterIssuer: "Not_A_Name", annDuration: "90d", annRenewBefore: "-1h", annCommonName: "other.example.com", annIssuerKind: "x"}, has: true,
			invalidContains: []string{"cluster-issuer=\"Not_A_Name\": not a DNS subdomain", "duration=\"90d\": not a Go duration", "renew-before=\"-1h\"", "common-name=\"other.example.com\"", "issuer-kind=\"x\": needs"}},
		{name: "renew before past the duration", ann: map[string]string{annIssuer: "ca", annDuration: "24h", annRenewBefore: "48h"}, has: true, invalidContains: []string{"renew-before"}},
		{name: "a duration under an hour", ann: map[string]string{annIssuer: "ca", annDuration: "30m"}, has: true, invalidContains: []string{"shorter than 1h"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec, has, unsupported, invalid := issuerAnnotations(c.ann, names)
			if has != c.has {
				t.Fatalf("has = %v, want %v", has, c.has)
			}
			if !slices.Equal(unsupported, c.unsupported) {
				t.Fatalf("unsupported = %v, want %v", unsupported, c.unsupported)
			}
			joined := strings.Join(invalid, "\n")
			for _, w := range c.invalidContains {
				if !strings.Contains(joined, w) {
					t.Fatalf("invalid = %q, want it to contain %q", joined, w)
				}
			}
			if len(c.invalidContains) == 0 && len(invalid) > 0 {
				t.Fatalf("invalid = %q, want none", joined)
			}
			if len(invalid) == 0 && spec != c.want {
				t.Fatalf("spec = %+v, want %+v", spec, c.want)
			}
		})
	}
}
