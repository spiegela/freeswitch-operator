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
	"context"
	"path/filepath"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// Ordered: the first spec runs before cert-manager's CRD is installed, the rest after.
var _ = Describe("KamailioCluster TLS certificate", Ordered, func() {
	ctx := context.Background()
	var ns string
	r := func() *KamailioClusterReconciler {
		return &KamailioClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return testNow }}
	}
	reconcileTLS := func() *sipv1alpha1.KamailioCluster {
		_, err := r().Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "proxy"}})
		Expect(err).NotTo(HaveOccurred())
		var kc sipv1alpha1.KamailioCluster
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy"}, &kc)).To(Succeed())
		return &kc
	}
	annotate := func(ann map[string]string) {
		var kc sipv1alpha1.KamailioCluster
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy"}, &kc)).To(Succeed())
		kc.Annotations = ann
		Expect(k8sClient.Update(ctx, &kc)).To(Succeed())
	}
	certificate := func(name string) (*unstructured.Unstructured, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(certificateGVK)
		return u, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, u)
	}
	cond := func(kc *sipv1alpha1.KamailioCluster, t string) metav1.Condition {
		c := meta.FindStatusCondition(kc.Status.Conditions, t)
		Expect(c).NotTo(BeNil(), t)
		return *c
	}

	BeforeAll(func() {
		ns = newNamespace(ctx)
		kc := newProxy(ns, func(kc *sipv1alpha1.KamailioCluster) {
			kc.Annotations = map[string]string{annClusterIssuer: "public-ca"}
			kc.Spec.TLS = &sipv1alpha1.KamailioTLSSpec{Port: 5061, ServerName: "sbc.example.com", DNSNames: []string{"east.example.com"}}
		})
		Expect(k8sClient.Create(ctx, kc)).To(Succeed())
	})

	It("says cert-manager is missing when an issuer is named and the CRD isn't installed", func() {
		kc := reconcileTLS()
		Expect(cond(kc, conditionCertificateReady).Reason).To(Equal("CertManagerMissing"))
		Expect(kc.Status.TLS).To(BeNil())
	})

	It("makes a Certificate the cluster owns, from the spec and the annotations", func() {
		_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{filepath.Join("testdata", "cert-manager")}})
		Expect(err).NotTo(HaveOccurred())

		kc := reconcileTLS()
		Expect(cond(kc, conditionCertificateReady).Reason).To(Equal("CertificateNotReady"))
		Expect(cond(kc, conditionCertificateAnnotations).Status).To(Equal(metav1.ConditionTrue))
		c, err := certificate("proxy-kamailio-tls")
		Expect(err).NotTo(HaveOccurred())
		Expect(metav1.IsControlledBy(c, kc)).To(BeTrue())
		Expect(c.Object["spec"]).To(HaveKeyWithValue("secretName", "proxy-kamailio-tls"))
		Expect(c.Object["spec"]).To(HaveKeyWithValue("dnsNames", ConsistOf("sbc.example.com", "east.example.com")))
		Expect(c.Object["spec"]).To(HaveKeyWithValue("issuerRef", map[string]any{"name": "public-ca", "kind": "ClusterIssuer", "group": "cert-manager.io"}))
		labels, _, _ := unstructured.NestedStringMap(c.Object, "spec", "secretTemplate", "labels")
		Expect(labels).To(Equal(kamailioLabels(kc)))

		By("a changed annotation updates it")
		annotate(map[string]string{annClusterIssuer: "public-ca", annDuration: "720h", "cert-manager.io/usages": "server auth"})
		kc = reconcileTLS()
		c, _ = certificate("proxy-kamailio-tls")
		Expect(c.Object["spec"]).To(HaveKeyWithValue("duration", "720h"))
		Expect(cond(kc, conditionCertificateAnnotations).Reason).To(Equal("UnsupportedAnnotation"))

		By("an invalid annotation leaves it as it was")
		annotate(map[string]string{annClusterIssuer: "public-ca", annDuration: "720h", annRenewBefore: "1000h"})
		kc = reconcileTLS()
		Expect(cond(kc, conditionCertificateReady).Reason).To(Equal("InvalidAnnotation"))
		c, _ = certificate("proxy-kamailio-tls")
		Expect(c.Object["spec"]).NotTo(HaveKey("renewBefore"))
	})

	It("serves cert-manager's Secret once it's checked, and keeps it while a renewal is bad", func() {
		annotate(map[string]string{annClusterIssuer: "public-ca"})
		later := testNow.Add(90 * 24 * time.Hour)
		root, _ := newTestCert(GinkgoT(), "root", nil, true, nil, later)
		leaf, leafKey := newTestCert(GinkgoT(), "sbc", root, false, []string{"sbc.example.com", "east.example.com"}, later)
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "proxy-kamailio-tls", Namespace: ns},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{tlsCertKey: leaf.pem, tlsKeyKey: leafKey, tlsCAKey: root.pem},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		c, _ := certificate("proxy-kamailio-tls")
		Expect(unstructured.SetNestedSlice(c.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())

		kc := reconcileTLS()
		Expect(cond(kc, conditionCertificateReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(kc.Status.TLS).NotTo(BeNil())
		Expect(kc.Status.TLS.DNSNames).To(ConsistOf("sbc.example.com", "east.example.com"))
		var creds corev1.Secret
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: kamailioCredentialsName(kc)}, &creds)).To(Succeed())
		Expect(creds.Data[tlsCertKey]).To(Equal(leaf.pem))

		By("a certificate without the server name isn't served")
		bad, badKey := newTestCert(GinkgoT(), "sbc", root, false, []string{"other.example.com"}, later)
		s.Data = map[string][]byte{tlsCertKey: bad.pem, tlsKeyKey: badKey, tlsCAKey: root.pem}
		Expect(k8sClient.Update(ctx, s)).To(Succeed())
		kc = reconcileTLS()
		Expect(cond(kc, conditionCertificateReady).Reason).To(Equal("CertificateInvalid"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: kamailioCredentialsName(kc)}, &creds)).To(Succeed())
		Expect(creds.Data[tlsCertKey]).To(Equal(leaf.pem))
		Expect(kc.Status.TLS.DNSNames).To(ConsistOf("sbc.example.com", "east.example.com"))
	})

	It("leaves a Certificate it doesn't own alone, and says so", func() {
		foreign := &unstructured.Unstructured{}
		foreign.SetGroupVersionKind(certificateGVK)
		foreign.SetNamespace(ns)
		foreign.SetName("someone-elses")
		foreign.Object["spec"] = map[string]any{"secretName": "proxy-kamailio-tls", "issuerRef": map[string]any{"name": "x"}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

		kc := reconcileTLS()
		Expect(cond(kc, conditionCertificateConflict).Status).To(Equal(metav1.ConditionTrue))
		Expect(cond(kc, conditionCertificateConflict).Message).To(ContainSubstring("someone-elses"))
		Expect(k8sClient.Delete(ctx, foreign)).To(Succeed())
	})

	It("deletes its Certificate when the issuer annotation goes", func() {
		annotate(nil)
		kc := reconcileTLS()
		_, err := certificate("proxy-kamailio-tls")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(cond(kc, conditionCertificateReady).Reason).To(Equal("NoCertificate"))
		Expect(slices.ContainsFunc(kc.Status.Conditions, func(c metav1.Condition) bool {
			return c.Type == conditionCertificateConflict && c.Status == metav1.ConditionTrue
		})).To(BeFalse())
	})
})
