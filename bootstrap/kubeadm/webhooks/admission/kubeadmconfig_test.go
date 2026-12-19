/*
Copyright 2021 The Kubernetes Authors.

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

package admission

import (
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilfeature "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	"sigs.k8s.io/cluster-api/pkg/features"
)

var ctx = ctrl.SetupSignalHandler()

func TestKubeadmConfigValidate(t *testing.T) {
	withClusterConfiguration := func(cc bootstrapv1.ClusterConfiguration) *bootstrapv1.KubeadmConfig {
		return &bootstrapv1.KubeadmConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "baz",
				Namespace: metav1.NamespaceDefault,
			},
			Spec: bootstrapv1.KubeadmConfigSpec{
				ClusterConfiguration: cc,
			},
		}
	}

	withJoinConfiguration := func(jc bootstrapv1.JoinConfiguration) *bootstrapv1.KubeadmConfig {
		return &bootstrapv1.KubeadmConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "baz",
				Namespace: metav1.NamespaceDefault,
			},
			Spec: bootstrapv1.KubeadmConfigSpec{
				JoinConfiguration: jc,
			},
		}
	}

	withKubeConfigCluster := func(cluster bootstrapv1.KubeConfigCluster) *bootstrapv1.KubeadmConfig {
		return withJoinConfiguration(bootstrapv1.JoinConfiguration{
			Discovery: bootstrapv1.Discovery{
				File: bootstrapv1.FileDiscovery{
					KubeConfig: bootstrapv1.FileDiscoveryKubeConfig{
						Cluster: cluster,
					},
				},
			},
		})
	}

	withExternalEtcdEndpoints := func(endpoints ...string) *bootstrapv1.KubeadmConfig {
		return withClusterConfiguration(bootstrapv1.ClusterConfiguration{
			Etcd: bootstrapv1.Etcd{External: bootstrapv1.ExternalEtcd{Endpoints: endpoints}},
		})
	}

	cases := map[string]struct {
		in *bootstrapv1.KubeadmConfig
		// old is only set for update-only cases, where validation depends on the previous object.
		old                   *bootstrapv1.KubeadmConfig
		enableIgnitionFeature bool
		expectErr             bool
	}{
		"valid content": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							Content: "foo",
						},
					},
				},
			},
		},
		"valid contentFrom": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							ContentFrom: bootstrapv1.FileSource{
								Secret: bootstrapv1.SecretFileSource{
									Name: "foo",
									Key:  "bar",
								},
							},
						},
					},
				},
			},
		},
		"invalid content and contentFrom": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							ContentFrom: bootstrapv1.FileSource{
								Secret: bootstrapv1.SecretFileSource{
									Name: "secret",
								},
							},
							Content: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"invalid contentFrom without name": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							ContentFrom: bootstrapv1.FileSource{
								Secret: bootstrapv1.SecretFileSource{
									Key: "bar",
								},
							},
							Content: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"invalid contentFrom without key": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							ContentFrom: bootstrapv1.FileSource{
								Secret: bootstrapv1.SecretFileSource{
									Name: "foo",
								},
							},
							Content: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"invalid with duplicate file path": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							Content: "foo",
						},
						{
							Content: "bar",
						},
					},
				},
			},
			expectErr: true,
		},
		"valid template contentFormat": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Files: []bootstrapv1.File{
						{
							Path:          "/x",
							Content:       "{{ .controlPlane.version }}",
							ContentFormat: bootstrapv1.FileContentFormatTemplate,
						},
					},
				},
			},
		},
		"valid passwd": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Users: []bootstrapv1.User{
						{
							Passwd: "foo",
						},
					},
				},
			},
		},
		"valid passwdFrom": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Users: []bootstrapv1.User{
						{
							PasswdFrom: bootstrapv1.PasswdSource{
								Secret: bootstrapv1.SecretPasswdSource{
									Name: "foo",
									Key:  "bar",
								},
							},
						},
					},
				},
			},
		},
		"invalid passwd and passwdFrom": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Users: []bootstrapv1.User{
						{
							PasswdFrom: bootstrapv1.PasswdSource{
								Secret: bootstrapv1.SecretPasswdSource{
									Name: "secret",
								},
							},
							Passwd: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"invalid passwdFrom without name": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Users: []bootstrapv1.User{
						{
							PasswdFrom: bootstrapv1.PasswdSource{
								Secret: bootstrapv1.SecretPasswdSource{
									Key: "bar",
								},
							},
							Passwd: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"invalid passwdFrom without key": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Users: []bootstrapv1.User{
						{
							PasswdFrom: bootstrapv1.PasswdSource{
								Secret: bootstrapv1.SecretPasswdSource{
									Name: "foo",
								},
							},
							Passwd: "foo",
						},
					},
				},
			},
			expectErr: true,
		},
		"Ignition field is set, format is not Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Ignition: bootstrapv1.IgnitionSpec{
						ContainerLinuxConfig: bootstrapv1.ContainerLinuxConfig{
							AdditionalConfig: "config",
						},
					},
				},
			},
			expectErr: true,
		},
		"Ignition field is not set, format is Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
				},
			},
		},
		"format is Ignition, user is inactive": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					Users: []bootstrapv1.User{
						{
							Inactive: new(true),
						},
					},
				},
			},
			expectErr: true,
		},
		"format is Ignition, non-GPT partition configured": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					DiskSetup: bootstrapv1.DiskSetup{
						Partitions: []bootstrapv1.Partition{
							{
								TableType: "MS-DOS",
							},
						},
					},
				},
			},
			expectErr: true,
		},
		"feature gate disabled, format is Ignition": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
				},
			},
			expectErr: true,
		},
		"feature gate disabled, Ignition field is set": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					Ignition: bootstrapv1.IgnitionSpec{
						ContainerLinuxConfig: bootstrapv1.ContainerLinuxConfig{
							AdditionalConfig: "config",
						},
					},
				},
			},
			expectErr: true,
		},
		"replaceFS specified with Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					DiskSetup: bootstrapv1.DiskSetup{
						Filesystems: []bootstrapv1.Filesystem{
							{
								ReplaceFS: "ntfs",
							},
						},
					},
				},
			},
			expectErr: true,
		},
		"filesystem partition specified with Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					DiskSetup: bootstrapv1.DiskSetup{
						Filesystems: []bootstrapv1.Filesystem{
							{
								Partition: "1",
							},
						},
					},
				},
			},
			expectErr: true,
		},
		"file encoding gzip specified with Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					Files: []bootstrapv1.File{
						{
							Encoding: bootstrapv1.Gzip,
						},
					},
				},
			},
			expectErr: true,
		},
		"file encoding gzip+base64 specified with Ignition": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: "default",
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format: bootstrapv1.Ignition,
					Files: []bootstrapv1.File{
						{
							Encoding: bootstrapv1.GzipBase64,
						},
					},
				},
			},
			expectErr: true,
		},
		"bootCommands configured with Ignition format": {
			enableIgnitionFeature: true,
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format:       bootstrapv1.Ignition,
					BootCommands: []string{"echo $(date)", "echo 'hello BootCommands!'"},
				},
			},
			expectErr: true,
		},
		"bootCommands configured with CloudConfig format": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					Format:       bootstrapv1.CloudConfig,
					BootCommands: []string{"echo $(date)", "echo 'hello BootCommands!'"},
				},
			},
		},
		"valid ControlPlaneComponentHealthCheckSeconds (JoinConfiguration not defined)": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					InitConfiguration: bootstrapv1.InitConfiguration{
						Timeouts: bootstrapv1.Timeouts{
							ControlPlaneComponentHealthCheckSeconds: ptr.To[int32](10),
						},
					},
				},
			},
			expectErr: false,
		},
		"valid ControlPlaneComponentHealthCheckSeconds (InitConfiguration not defined)": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					JoinConfiguration: bootstrapv1.JoinConfiguration{
						Timeouts: bootstrapv1.Timeouts{
							ControlPlaneComponentHealthCheckSeconds: ptr.To[int32](10),
						},
					},
				},
			},
			expectErr: false,
		},
		"valid ControlPlaneComponentHealthCheckSeconds": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					InitConfiguration: bootstrapv1.InitConfiguration{
						Timeouts: bootstrapv1.Timeouts{
							ControlPlaneComponentHealthCheckSeconds: ptr.To[int32](10),
						},
					},
					JoinConfiguration: bootstrapv1.JoinConfiguration{
						Timeouts: bootstrapv1.Timeouts{
							ControlPlaneComponentHealthCheckSeconds: ptr.To[int32](10),
						},
					},
				},
			},
		},
		"valid DiskLayout percentages": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					DiskSetup: bootstrapv1.DiskSetup{
						Partitions: []bootstrapv1.Partition{
							{
								Device: "test-device",
								DiskLayout: []bootstrapv1.PartitionSpec{
									{Percentage: 30},
									{Percentage: 70},
								},
							},
						},
					},
				},
			},
		},
		"invalid DiskLayout percentages > 100": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					DiskSetup: bootstrapv1.DiskSetup{
						Partitions: []bootstrapv1.Partition{
							{
								Device: "test-device",
								DiskLayout: []bootstrapv1.PartitionSpec{
									{Percentage: 60},
									{Percentage: 50},
								},
							},
						},
					},
				},
			},
			expectErr: true,
		},
		"valid DiskLayout percentages < 100": {
			in: &bootstrapv1.KubeadmConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "baz",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: bootstrapv1.KubeadmConfigSpec{
					DiskSetup: bootstrapv1.DiskSetup{
						Partitions: []bootstrapv1.Partition{
							{
								Device: "test-device",
								DiskLayout: []bootstrapv1.PartitionSpec{
									{Percentage: 30},
									{Percentage: 20},
								},
							},
						},
					},
				},
			},
		},
		"valid imageRepository": {
			in: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				ImageRepository: "registry.contoso.com/kubernetes",
				DNS:             bootstrapv1.DNS{ImageRepository: "registry.contoso.com/coredns"},
				Etcd:            bootstrapv1.Etcd{Local: bootstrapv1.LocalEtcd{ImageRepository: "registry.contoso.com/etcd"}},
			}),
		},
		"invalid imageRepository": {
			in: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				ImageRepository: "registry.contoso.com/kubernetes\n",
			}),
			expectErr: true,
		},
		"invalid dns.imageRepository": {
			in: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				DNS: bootstrapv1.DNS{ImageRepository: "registry.contoso.com/coredns\n"},
			}),
			expectErr: true,
		},
		"invalid etcd.local.imageRepository": {
			in: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				Etcd: bootstrapv1.Etcd{Local: bootstrapv1.LocalEtcd{ImageRepository: "registry.contoso.com/etcd\n"}},
			}),
			expectErr: true,
		},
		"unchanged invalid imageRepository on update": {
			// Objects created before the validation was added can still be updated as long as the value does not change.
			in: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				ImageRepository: "registry.contoso.com/kubernetes\n",
			}),
			old: withClusterConfiguration(bootstrapv1.ClusterConfiguration{
				ImageRepository: "registry.contoso.com/kubernetes\n",
			}),
		},
		"valid discovery file kubeConfig cluster": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server:   "https://cluster.contoso.com:6443",
				ProxyURL: "socks5://proxy.contoso.com:1080",
			}),
		},
		"invalid discovery file kubeConfig cluster.server": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server: "https://cluster.contoso.com:6443\n",
			}),
			expectErr: true,
		},
		"discovery file kubeConfig cluster.server with a scheme other than https": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server: "http://cluster.contoso.com:6443",
			}),
			expectErr: true,
		},
		"discovery file kubeConfig cluster.server without a scheme": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server: "cluster.contoso.com:6443",
			}),
			expectErr: true,
		},
		"invalid discovery file kubeConfig cluster.proxyURL": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				ProxyURL: "socks5://proxy.contoso.com:1080 ",
			}),
			expectErr: true,
		},
		"discovery file kubeConfig cluster.proxyURL with an unsupported scheme": {
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				ProxyURL: "ftp://proxy.contoso.com:1080",
			}),
			expectErr: true,
		},
		"unchanged invalid discovery file kubeConfig cluster.server on update": {
			// Objects created before the validation was added can still be updated as long as the value does not change.
			in: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server: "https://cluster.contoso.com:6443\n",
			}),
			old: withKubeConfigCluster(bootstrapv1.KubeConfigCluster{
				Server: "https://cluster.contoso.com:6443\n",
			}),
		},
		"valid etcd.external.endpoints": {
			in: withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379", "http://192.168.0.1:2379"),
		},
		"invalid etcd.external.endpoints": {
			in:        withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379", "https://etcd-2.contoso.com:2379\n"),
			expectErr: true,
		},
		"unchanged invalid etcd.external.endpoints on update": {
			// Objects created before the validation was added can still be updated as long as the values do not change.
			in:  withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379\n"),
			old: withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379\n"),
		},
		"added invalid etcd.external.endpoint on update": {
			in:        withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379\n", "https://etcd-2.contoso.com:2379\n"),
			old:       withExternalEtcdEndpoints("https://etcd-1.contoso.com:2379\n"),
			expectErr: true,
		},
	}

	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			if tt.enableIgnitionFeature {
				// NOTE: KubeadmBootstrapFormatIgnition feature flag is disabled by default.
				// Enabling the feature flag temporarily for this test.
				utilfeature.SetFeatureGateDuringTest(t, features.Gates, features.KubeadmBootstrapFormatIgnition, true)
			}
			g := NewWithT(t)

			webhook := &KubeadmConfig{}

			if tt.old != nil {
				warnings, err := webhook.ValidateUpdate(ctx, tt.old, tt.in)
				if tt.expectErr {
					g.Expect(err).To(HaveOccurred())
				} else {
					g.Expect(err).ToNot(HaveOccurred())
				}
				g.Expect(warnings).To(BeEmpty())
				return
			}

			if tt.expectErr {
				warnings, err := webhook.ValidateCreate(ctx, tt.in)
				g.Expect(err).To(HaveOccurred())
				g.Expect(warnings).To(BeEmpty())
				warnings, err = webhook.ValidateUpdate(ctx, nil, tt.in)
				g.Expect(err).To(HaveOccurred())
				g.Expect(warnings).To(BeEmpty())
			} else {
				warnings, err := webhook.ValidateCreate(ctx, tt.in)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(warnings).To(BeEmpty())
				warnings, err = webhook.ValidateUpdate(ctx, nil, tt.in)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(warnings).To(BeEmpty())
			}
		})
	}
}
