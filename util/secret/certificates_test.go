/*
Copyright 2019 The Kubernetes Authors.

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

package secret_test

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	"sigs.k8s.io/cluster-api/util/certs"
	"sigs.k8s.io/cluster-api/util/secret"
)

func TestNewControlPlaneJoinCertsStacked(t *testing.T) {
	g := NewWithT(t)

	config := &bootstrapv1.ClusterConfiguration{}
	certs := secret.NewControlPlaneJoinCerts(config)
	g.Expect(certs.GetByPurpose(secret.EtcdCA).KeyFile).NotTo(BeEmpty())
}

func TestNewControlPlaneJoinCertsExternal(t *testing.T) {
	g := NewWithT(t)

	config := &bootstrapv1.ClusterConfiguration{
		Etcd: bootstrapv1.Etcd{
			External: bootstrapv1.ExternalEtcd{
				Endpoints: []string{"1.2.3.4"},
			},
		},
	}

	certs := secret.NewControlPlaneJoinCerts(config)
	g.Expect(certs.GetByPurpose(secret.EtcdCA).KeyFile).To(BeEmpty())
}

func TestNewControlPlaneJoinCertsAsFilesNotPanicsWhenEmpty(t *testing.T) {
	g := NewWithT(t)

	config := &bootstrapv1.ClusterConfiguration{}
	certs := secret.NewControlPlaneJoinCerts(config)
	g.Expect(certs.AsFiles()).To(BeEmpty())
}

func TestNewCertificatesForInitialControlPlane(t *testing.T) {
	tests := []struct {
		name                            string
		expectedExpiry                  time.Time
		caCertificateValidityPeriodDays int32
	}{
		{
			name:           "should return default expiry if caCertificateValidityPeriodDays not set",
			expectedExpiry: time.Now().UTC().Add(time.Hour * 24 * 365 * 10), // 10 years.
		},
		{
			name:                            "should return expiry if caCertificateValidityPeriodDays set",
			expectedExpiry:                  time.Now().UTC().Add(time.Hour * 24 * 10), // 10 days.
			caCertificateValidityPeriodDays: 10,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)

			clusterCerts := secret.NewCertificatesForInitialControlPlane(&bootstrapv1.ClusterConfiguration{
				CACertificateValidityPeriodDays: test.caCertificateValidityPeriodDays,
			})
			g.Expect(clusterCerts.Generate()).To(Succeed())
			caCert := clusterCerts.GetByPurpose(secret.ClusterCA)

			g.Expect(caCert.KeyPair).NotTo(BeNil())
			g.Expect(caCert.KeyPair.Cert).NotTo(BeNil())

			// Decode the cert
			decodedCert, err := certs.DecodeCertPEM(caCert.KeyPair.Cert)
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(decodedCert.NotAfter).To(BeTemporally("~", test.expectedExpiry, 1*time.Minute))
		})
	}
}

func TestNewCertificatesForInitialControlPlaneCASerialNumber(t *testing.T) {
	g := NewWithT(t)

	serialNumbers := map[string]bool{}
	for range 5 {
		clusterCerts := secret.NewCertificatesForInitialControlPlane(&bootstrapv1.ClusterConfiguration{})
		g.Expect(clusterCerts.Generate()).To(Succeed())

		caCert := clusterCerts.GetByPurpose(secret.ClusterCA)
		g.Expect(caCert.KeyPair).NotTo(BeNil())

		decodedCert, err := certs.DecodeCertPEM(caCert.KeyPair.Cert)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(decodedCert.SerialNumber.Sign()).To(Equal(1), "serial number must be positive")
		g.Expect(serialNumbers).ToNot(HaveKey(decodedCert.SerialNumber.String()), "serial number must be unique")
		serialNumbers[decodedCert.SerialNumber.String()] = true
	}
}

func TestNewCertificatesForInitialControlPlaneEncryptionAlgorithm(t *testing.T) {
	tests := []struct {
		name      string
		algorithm bootstrapv1.EncryptionAlgorithmType
	}{
		{
			name:      "default (RSA-2048)",
			algorithm: "",
		},
		{
			name:      "RSA-2048",
			algorithm: bootstrapv1.EncryptionAlgorithmRSA2048,
		},
		{
			name:      "RSA-3072",
			algorithm: bootstrapv1.EncryptionAlgorithmRSA3072,
		},
		{
			name:      "RSA-4096",
			algorithm: bootstrapv1.EncryptionAlgorithmRSA4096,
		},
		{
			name:      "ECDSA-P256",
			algorithm: bootstrapv1.EncryptionAlgorithmECDSAP256,
		},
		{
			name:      "ECDSA-P384",
			algorithm: bootstrapv1.EncryptionAlgorithmECDSAP384,
		},
		{
			name:      "ML-DSA-44",
			algorithm: bootstrapv1.EncryptionAlgorithmMLDSA44,
		},
		{
			name:      "ML-DSA-65",
			algorithm: bootstrapv1.EncryptionAlgorithmMLDSA65,
		},
		{
			name:      "ML-DSA-87",
			algorithm: bootstrapv1.EncryptionAlgorithmMLDSA87,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)

			clusterCerts := secret.NewCertificatesForInitialControlPlane(&bootstrapv1.ClusterConfiguration{
				EncryptionAlgorithm: test.algorithm,
			})
			g.Expect(clusterCerts.Generate()).To(Succeed())

			for _, cert := range clusterCerts {
				g.Expect(cert.KeyPair).NotTo(BeNil())
				g.Expect(cert.KeyPair.Cert).NotTo(BeNil())
				g.Expect(cert.KeyPair.Key).NotTo(BeNil())

				decodedKey, err := certs.DecodePrivateKeyPEM(cert.KeyPair.Key)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(decodedKey).ToNot(BeNil())

				if cert.Purpose == secret.ServiceAccount {
					// ServiceAccount only has a public key in Cert (sa.pub)
					block, _ := pem.Decode(cert.KeyPair.Cert)
					g.Expect(block).ToNot(BeNil())
					pubKey, err := x509.ParsePKIXPublicKey(block.Bytes)
					g.Expect(err).ToNot(HaveOccurred())
					g.Expect(pubKey).ToNot(BeNil())
					continue
				}

				decodedCert, err := certs.DecodeCertPEM(cert.KeyPair.Cert)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(decodedCert).ToNot(BeNil())

				g.Expect(decodedCert.KeyUsage & x509.KeyUsageDigitalSignature).ToNot(BeZero())
				g.Expect(decodedCert.KeyUsage & x509.KeyUsageCertSign).ToNot(BeZero())
				if _, isRSA := decodedKey.Public().(*rsa.PublicKey); isRSA {
					g.Expect(decodedCert.KeyUsage & x509.KeyUsageKeyEncipherment).ToNot(BeZero())
				} else {
					g.Expect(decodedCert.KeyUsage & x509.KeyUsageKeyEncipherment).To(BeZero())
				}
			}
		})
	}
}
