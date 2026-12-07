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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// The edge's certificate (#53): a kubernetes.io/tls Secret, checked before it is copied to the fleet's own Secret
// (so a bad one is never served), and, when the cluster names a cert-manager issuer in its annotations, the
// Certificate that writes that Secret, as cert-manager's ingress-shim does for an Ingress (docs/tls-srtp.md).

// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;create;update;patch;delete

const (
	conditionCertificateReady       = "CertificateReady"
	conditionCertificateAnnotations = "CertificateAnnotations"
	conditionCertificateConflict    = "CertificateConflict"

	// tlsCertKey and tlsKeyKey are the served certificate in the fleet's Secret, as in a kubernetes.io/tls Secret.
	tlsCertKey = corev1.TLSCertKey
	tlsKeyKey  = corev1.TLSPrivateKeyKey
	tlsCAKey   = "ca.crt"

	certManagerPrefix = "cert-manager.io/"
	// certificateEvery is how often the certificate Secret is read again when it isn't the operator's to watch (a
	// Secret written by hand isn't in the cache), and how often a Certificate that isn't Ready is looked at.
	certificateEvery = time.Minute
)

// certManagerGroup is cert-manager's API group, its Certificates' and its issuers'.
const certManagerGroup = "cert-manager.io"

var certificateGVK = schema.GroupVersionKind{Group: certManagerGroup, Version: "v1", Kind: "Certificate"}

// The cert-manager.io/* annotations the operator honours, as cert-manager's shims read them.
const (
	annIssuer        = certManagerPrefix + "issuer"
	annClusterIssuer = certManagerPrefix + "cluster-issuer"
	annIssuerKind    = certManagerPrefix + "issuer-kind"
	annIssuerGroup   = certManagerPrefix + "issuer-group"
	annDuration      = certManagerPrefix + "duration"
	annRenewBefore   = certManagerPrefix + "renew-before"
	annCommonName    = certManagerPrefix + "common-name"
)

var honouredAnnotations = []string{annIssuer, annClusterIssuer, annIssuerKind, annIssuerGroup, annDuration, annRenewBefore, annCommonName}

// certificateDefaultDuration is cert-manager's, for checking renew-before when duration isn't set.
const certificateDefaultDuration = 90 * 24 * time.Hour

var kindName = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)

// issuerSpec is what the annotations ask of the Certificate.
type issuerSpec struct {
	name, kind, group                 string
	duration, renewBefore, commonName string
}

// issuerAnnotations reads the cluster's cert-manager.io/* annotations. has says whether one names an issuer.
// unsupported lists the cert-manager.io/* keys the operator doesn't honour (a misspelling, or a shim key such as
// usages), sorted. invalid says why a value fails its check, in key order; with any, the spec isn't to be used.
func issuerAnnotations(ann map[string]string, names []string) (spec issuerSpec, has bool, unsupported, invalid []string) {
	for k := range ann {
		if strings.HasPrefix(k, certManagerPrefix) && !slices.Contains(honouredAnnotations, k) {
			unsupported = append(unsupported, k)
		}
	}
	slices.Sort(unsupported)
	bad := func(key, why string) { invalid = append(invalid, fmt.Sprintf("%s=%q: %s", key, ann[key], why)) }

	issuer, isIssuer := ann[annIssuer]
	clusterIssuer, isCluster := ann[annClusterIssuer]
	switch {
	case isIssuer && isCluster:
		bad(annClusterIssuer, "set only one of "+annIssuer+" and "+annClusterIssuer)
	case isIssuer:
		spec.name, spec.kind, spec.group = issuer, "Issuer", certManagerGroup
	case isCluster:
		spec.name, spec.kind, spec.group = clusterIssuer, "ClusterIssuer", certManagerGroup
	}
	has = isIssuer || isCluster
	for _, k := range []string{annIssuer, annClusterIssuer} {
		if v, ok := ann[k]; ok && len(validation.IsDNS1123Subdomain(v)) > 0 {
			bad(k, "not a DNS subdomain")
		}
	}
	if v, ok := ann[annIssuerKind]; ok {
		switch {
		case !isIssuer:
			bad(annIssuerKind, "needs "+annIssuer)
		case !kindName.MatchString(v):
			bad(annIssuerKind, "not a Kind name")
		default:
			spec.kind = v
		}
	}
	if v, ok := ann[annIssuerGroup]; ok {
		switch {
		case !isIssuer:
			bad(annIssuerGroup, "needs "+annIssuer)
		case len(validation.IsDNS1123Subdomain(v)) > 0:
			bad(annIssuerGroup, "not a DNS subdomain")
		default:
			spec.group = v
		}
	}
	duration := certificateDefaultDuration
	if v, ok := ann[annDuration]; ok {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			bad(annDuration, "not a Go duration")
		case d < time.Hour:
			bad(annDuration, "shorter than 1h")
		default:
			spec.duration, duration = v, d
		}
	}
	if v, ok := ann[annRenewBefore]; ok {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			bad(annRenewBefore, "not a Go duration")
		case d <= 0 || d >= duration:
			bad(annRenewBefore, "not between 0 and the duration ("+duration.String()+")")
		default:
			spec.renewBefore = v
		}
	}
	if v, ok := ann[annCommonName]; ok {
		switch {
		case len(v) > 64:
			bad(annCommonName, "longer than 64 characters")
		case !slices.Contains(names, v):
			bad(annCommonName, "not one of the certificate's names ("+strings.Join(names, ", ")+")")
		default:
			spec.commonName = v
		}
	}
	slices.Sort(invalid)
	return spec, has, unsupported, invalid
}

// certificateNames are the names the edge's certificate holds: serverName, then dnsNames.
func certificateNames(t *sipv1alpha1.KamailioTLSSpec) []string {
	out := []string{t.ServerName}
	for _, n := range t.DNSNames {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// kamailioCertificateName is the Certificate the operator owns for a cluster with an issuer, and the default name
// of the Secret it writes.
func kamailioCertificateName(kc *sipv1alpha1.KamailioCluster) string {
	return kc.Name + "-kamailio-tls"
}

// certificateSecretName is the Secret the edge's certificate is read from, or "" for none.
func certificateSecretName(kc *sipv1alpha1.KamailioCluster, hasIssuer bool) string {
	switch {
	case kc.Spec.TLS.CertificateSecretRef != nil:
		return kc.Spec.TLS.CertificateSecretRef.Name
	case hasIssuer:
		return kamailioCertificateName(kc)
	}
	return ""
}

// buildCertificate is the cert-manager Certificate for the cluster: its names, the Secret the edge reads, the
// issuer and timings from the annotations, an RSA key (RSA key exchange suites, AES256-SHA among them, need one)
// rotated on every renewal, and labels that put the Secret in the operator's cache and name the cluster.
func buildCertificate(kc *sipv1alpha1.KamailioCluster, spec issuerSpec, secretName string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(certificateGVK)
	u.SetName(kamailioCertificateName(kc))
	u.SetNamespace(kc.Namespace)
	u.SetLabels(kamailioLabels(kc))
	certNames := certificateNames(kc.Spec.TLS)
	names := make([]any, 0, len(certNames))
	for _, n := range certNames {
		names = append(names, n)
	}
	secretLabels := map[string]any{}
	for k, v := range kamailioLabels(kc) {
		secretLabels[k] = v
	}
	s := map[string]any{
		"secretName": secretName,
		"dnsNames":   names,
		"issuerRef":  map[string]any{nameLabel: spec.name, kindLabel: spec.kind, "group": spec.group},
		"privateKey": map[string]any{"algorithm": "RSA", "size": int64(2048), "rotationPolicy": "Always"},
		"secretTemplate": map[string]any{
			"labels": secretLabels,
		},
	}
	if spec.duration != "" {
		s["duration"] = spec.duration
	}
	if spec.renewBefore != "" {
		s["renewBefore"] = spec.renewBefore
	}
	if spec.commonName != "" {
		s["commonName"] = spec.commonName
	}
	u.Object["spec"] = s
	return u
}

// certificateState is what syncCertificate found, for the cluster's conditions.
type certificateState struct {
	missing  bool   // cert-manager's CRDs aren't installed
	conflict string // a Certificate the operator doesn't own writes the Secret
	notReady string // the operator's Certificate isn't Ready, and why
}

// syncCertificate keeps the operator's Certificate as the annotations ask: created or updated with an issuer, deleted
// without one. It reads Certificates straight from the API server and never watches them, so the operator runs where
// cert-manager isn't installed. A Certificate it doesn't own is never touched.
func (r *KamailioClusterReconciler) syncCertificate(ctx context.Context, kc *sipv1alpha1.KamailioCluster, spec issuerSpec, has bool, secretName string) (certificateState, error) {
	var st certificateState
	key := types.NamespacedName{Namespace: kc.Namespace, Name: kamailioCertificateName(kc)}
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(certificateGVK)
	err := r.apiReader().Get(ctx, key, existing)
	switch {
	case meta.IsNoMatchError(err):
		st.missing = has
		return st, nil
	case apierrors.IsNotFound(err):
		existing = nil
	case err != nil:
		return st, err
	}
	owned := existing != nil && metav1.IsControlledBy(existing, kc)
	if !has {
		if owned {
			return st, client.IgnoreNotFound(r.Delete(ctx, existing))
		}
		return st, nil
	}
	if existing != nil && !owned {
		st.conflict = existing.GetName()
		return st, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(certificateGVK.GroupVersion().WithKind("CertificateList"))
	if err := r.apiReader().List(ctx, list, client.InNamespace(kc.Namespace)); err != nil {
		return st, err
	}
	for i := range list.Items {
		c := &list.Items[i]
		if name, _, _ := unstructured.NestedString(c.Object, "spec", "secretName"); name == secretName && !metav1.IsControlledBy(c, kc) {
			st.conflict = c.GetName()
			return st, nil
		}
	}

	want := buildCertificate(kc, spec, secretName)
	if err := controllerutil.SetControllerReference(kc, want, r.Scheme); err != nil {
		return st, err
	}
	if existing == nil {
		if err := r.Create(ctx, want); err != nil {
			return st, err
		}
		st.notReady = "Certificate " + want.GetName() + " created; waiting for cert-manager to issue it"
		return st, nil
	}
	if !equalJSON(existing.Object["spec"], want.Object["spec"]) || !maps.Equal(existing.GetLabels(), want.GetLabels()) {
		existing.Object["spec"] = want.Object["spec"]
		existing.SetLabels(want.GetLabels())
		if err := r.Update(ctx, existing); err != nil {
			return st, err
		}
	}
	conds, _, _ := unstructured.NestedSlice(existing.Object, "status", "conditions")
	st.notReady = "Certificate " + existing.GetName() + " has no Ready condition yet"
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] != "Ready" {
			continue
		}
		st.notReady = ""
		if m["status"] != "True" {
			st.notReady = fmt.Sprintf("Certificate %s is not Ready: %v: %v", existing.GetName(), m["reason"], m["message"])
		}
	}
	return st, nil
}

// servedCertificate is the certificate the edge serves: PEM for the fleet's Secret, and what status shows of it.
type servedCertificate struct {
	cert, key []byte
	chain     []*x509.Certificate
}

// checkServingCertificate checks a kubernetes.io/tls Secret's certificate before it is served: the key matches the
// leaf, the leaf holds every name, each certificate is in date, and the chain is complete. That is, each certificate
// signs the one before it, and the last is a root or is issued by one in ca or the public roots, so a client that
// doesn't fetch intermediates still gets the whole chain.
func checkServingCertificate(certPEM, keyPEM, caPEM []byte, names []string, now time.Time, roots *x509.CertPool) ([]*x509.Certificate, error) {
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return nil, errors.New("no " + tlsCertKey + " or " + tlsKeyKey)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, fmt.Errorf("the key doesn't match the certificate, or either doesn't parse: %w", err)
	}
	chain, err := parseCertificates(certPEM)
	if err != nil {
		return nil, err
	}
	leaf := chain[0]
	for _, n := range names {
		if err := leaf.VerifyHostname(n); err != nil {
			return nil, fmt.Errorf("the certificate doesn't hold %s (it holds %s)", n, strings.Join(leaf.DNSNames, ", "))
		}
	}
	for _, c := range chain {
		if now.Before(c.NotBefore) || now.After(c.NotAfter) {
			return nil, fmt.Errorf("%s is valid from %s to %s", c.Subject, c.NotBefore.UTC().Format(time.RFC3339), c.NotAfter.UTC().Format(time.RFC3339))
		}
	}
	for i := 1; i < len(chain); i++ {
		if err := chain[i-1].CheckSignatureFrom(chain[i]); err != nil {
			return nil, fmt.Errorf("%s doesn't sign %s, which comes before it in %s", chain[i].Subject, chain[i-1].Subject, tlsCertKey)
		}
	}
	last := chain[len(chain)-1]
	if bytes.Equal(last.RawIssuer, last.RawSubject) && last.CheckSignatureFrom(last) == nil {
		return chain, nil
	}
	pool := x509.NewCertPool()
	if roots != nil {
		pool = roots.Clone()
	}
	if len(caPEM) > 0 {
		pool.AppendCertsFromPEM(caPEM)
	}
	opts := x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
	if _, err := last.Verify(opts); err != nil {
		return nil, fmt.Errorf("the chain is incomplete: %s is issued by %s, which is neither in %s, nor in %s, nor a public root", last.Subject, last.Issuer, tlsCertKey, tlsCAKey)
	}
	return chain, nil
}

func parseCertificates(certPEM []byte) ([]*x509.Certificate, error) {
	var chain []*x509.Certificate
	for rest := certPEM; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s doesn't parse: %w", tlsCertKey, err)
		}
		chain = append(chain, c)
	}
	if len(chain) == 0 {
		return nil, errors.New(tlsCertKey + " holds no certificate")
	}
	return chain, nil
}

// tlsStatus is what status.tls shows of a served chain.
func tlsStatus(chain []*x509.Certificate) *sipv1alpha1.KamailioTLSStatus {
	if len(chain) == 0 {
		return nil
	}
	notAfter := metav1.NewTime(chain[0].NotAfter.UTC())
	st := &sipv1alpha1.KamailioTLSStatus{NotAfter: &notAfter, DNSNames: slices.Clone(chain[0].DNSNames)}
	for _, c := range chain {
		sum := sha256.Sum256(c.Raw)
		st.Chain = append(st.Chain, sipv1alpha1.CertificateInfo{
			Subject: c.Subject.String(), Issuer: c.Issuer.String(), NotAfter: metav1.NewTime(c.NotAfter.UTC()),
			SHA256: hex.EncodeToString(sum[:]),
		})
	}
	return st
}

// chainTop is who a chain ends with, for telling peers that pin a root that it changed: the issuer of its last
// certificate.
func chainTop(st *sipv1alpha1.KamailioTLSStatus) string {
	if st == nil || len(st.Chain) == 0 {
		return ""
	}
	return st.Chain[len(st.Chain)-1].Issuer
}

// syncTLS settles the edge's certificate: the operator's Certificate (with an issuer annotation), the Secret it
// reads, checked, and what is served (the new certificate if it passes, the one already in the fleet's Secret if
// not). It sets status.tls and the certificate conditions, and returns the certificate to serve (nil for none) and
// when to look again.
func (r *KamailioClusterReconciler) syncTLS(ctx context.Context, kc *sipv1alpha1.KamailioCluster, status *sipv1alpha1.KamailioClusterStatus) (*servedCertificate, time.Duration, error) {
	if kc.Spec.TLS == nil {
		for _, t := range []string{conditionCertificateReady, conditionCertificateAnnotations, conditionCertificateConflict} {
			meta.RemoveStatusCondition(&status.Conditions, t)
		}
		status.TLS = nil
		return nil, 0, nil
	}
	gen := kc.Generation
	setCond := func(t string, s metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg, ObservedGeneration: gen})
	}
	names := certificateNames(kc.Spec.TLS)
	spec, has, unsupported, invalid := issuerAnnotations(kc.Annotations, names)
	if len(unsupported) > 0 {
		msg := "not honoured: " + strings.Join(unsupported, ", ")
		if !has {
			msg += "; no " + annIssuer + " or " + annClusterIssuer + ", so no Certificate is made"
		}
		setCond(conditionCertificateAnnotations, metav1.ConditionFalse, "UnsupportedAnnotation", msg)
		if !conditionIs(kc.Status.Conditions, conditionCertificateAnnotations, msg) {
			r.event(kc, corev1.EventTypeWarning, "UnsupportedAnnotation", "Check", "cert-manager.io annotations %s", msg)
		}
	} else {
		setCond(conditionCertificateAnnotations, metav1.ConditionTrue, "Honoured", "every cert-manager.io annotation is one the operator honours")
	}
	secretName := certificateSecretName(kc, has)

	var problem, reason string
	again := certificateEvery
	if len(invalid) > 0 {
		problem, reason = "invalid annotations, so the Certificate is left as it was: "+strings.Join(invalid, "; "), "InvalidAnnotation"
		if !conditionIs(kc.Status.Conditions, conditionCertificateReady, problem) {
			r.event(kc, corev1.EventTypeWarning, "InvalidAnnotation", "Check", "%s", problem)
		}
	} else {
		cs, err := r.syncCertificate(ctx, kc, spec, has, secretName)
		if err != nil {
			return nil, 0, err
		}
		if cs.conflict != "" {
			setCond(conditionCertificateConflict, metav1.ConditionTrue, "NotOwned", "Certificate "+cs.conflict+" writes Secret "+secretName+" and isn't this cluster's; the operator makes none of its own")
		} else {
			setCond(conditionCertificateConflict, metav1.ConditionFalse, "NoConflict", "no other Certificate writes Secret "+secretName)
		}
		switch {
		case cs.missing:
			problem, reason = "an issuer is named, but cert-manager's CRDs aren't installed", "CertManagerMissing"
		case cs.notReady != "":
			problem, reason = cs.notReady, "CertificateNotReady"
		}
	}

	var fresh *servedCertificate
	if secretName == "" {
		if problem == "" {
			problem, reason = "no spec.tls.certificateSecretRef, and no cert-manager issuer named", "NoCertificate"
		}
	} else {
		var s corev1.Secret
		switch err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: secretName}, &s); {
		case apierrors.IsNotFound(err):
			if problem == "" {
				problem, reason = "Secret "+secretName+" not found", "SecretNotFound"
			}
		case err != nil:
			return nil, 0, err
		default:
			roots, _ := x509.SystemCertPool()
			chain, err := checkServingCertificate(s.Data[tlsCertKey], s.Data[tlsKeyKey], s.Data[tlsCAKey], names, r.now(), roots)
			if err != nil {
				problem, reason = "Secret "+secretName+": "+err.Error()+"; the last good certificate is still served", "CertificateInvalid"
			} else {
				fresh = &servedCertificate{cert: s.Data[tlsCertKey], key: s.Data[tlsKeyKey], chain: chain}
				if problem != "" && reason == "CertificateNotReady" {
					// Renewing: the Secret still holds a good certificate, which is served meanwhile.
					problem = ""
				}
			}
		}
	}

	served := fresh
	if served == nil {
		var err error
		if served, err = r.lastServedCertificate(ctx, kc); err != nil {
			return nil, 0, err
		}
	}
	if fresh != nil {
		next := tlsStatus(fresh.chain)
		if was := chainTop(kc.Status.TLS); was != "" && was != chainTop(next) {
			r.event(kc, corev1.EventTypeWarning, "IssuerChanged", "Serve",
				"the certificate's chain now ends with one issued by %s, not %s: tell peers that pin a root", chainTop(next), was)
		}
	}
	if served != nil {
		status.TLS = tlsStatus(served.chain)
	} else {
		status.TLS = nil
	}
	if problem != "" {
		setCond(conditionCertificateReady, metav1.ConditionFalse, reason, problem)
		return served, again, nil
	}
	setCond(conditionCertificateReady, metav1.ConditionTrue, "Served", "Secret "+secretName+" is checked and served")
	if has {
		// cert-manager's Secret is labelled into the cache, and its renewals arrive as events; the Certificate is
		// looked at again in case it stops being Ready.
		again = 10 * certificateEvery
	}
	return served, again, nil
}

// lastServedCertificate is the certificate already in the fleet's Secret, which stays served while a new one fails
// its checks.
func (r *KamailioClusterReconciler) lastServedCertificate(ctx context.Context, kc *sipv1alpha1.KamailioCluster) (*servedCertificate, error) {
	var s corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: kamailioCredentialsName(kc)}, &s); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if len(s.Data[tlsCertKey]) == 0 {
		return nil, nil
	}
	chain, err := parseCertificates(s.Data[tlsCertKey])
	if err != nil {
		return nil, nil
	}
	return &servedCertificate{cert: s.Data[tlsCertKey], key: s.Data[tlsKeyKey], chain: chain}, nil
}

// conditionIs reports whether conditions already carry this message on that type, so an event isn't repeated on
// every reconcile.
func conditionIs(conditions []metav1.Condition, t, msg string) bool {
	c := meta.FindStatusCondition(conditions, t)
	return c != nil && c.Message == msg
}
