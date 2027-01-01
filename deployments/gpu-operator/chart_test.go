/**
# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
**/

package gpuoperator

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

func TestOperatorRejectsInvalidReplicaCount(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, replicas := range []int{0, -1} {
		t.Run(fmt.Sprint(replicas), func(t *testing.T) {
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--values", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("operator:\n  replicaCount: %d\n", replicas))
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), "operator.replicaCount must be at least 1")
		})
	}
}

// renderChart returns the operator Deployment and, if rendered, its PodDisruptionBudget.
func renderChart(t *testing.T, values string) (*appsv1.Deployment, *policyv1.PodDisruptionBudget) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator", "--values", "-")
	cmd.Stdin = strings.NewReader(values)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())

	var deployment *appsv1.Deployment
	var pdb *policyv1.PodDisruptionBudget
	for doc := range strings.SplitSeq(string(out), "\n---\n") {
		var meta metav1.PartialObjectMetadata
		require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
		if meta.Name != "gpu-operator" {
			continue
		}
		switch meta.Kind {
		case "Deployment":
			deployment = &appsv1.Deployment{}
			require.NoError(t, yaml.Unmarshal([]byte(doc), deployment))
		case "PodDisruptionBudget":
			pdb = &policyv1.PodDisruptionBudget{}
			require.NoError(t, yaml.Unmarshal([]byte(doc), pdb))
		}
	}
	require.NotNil(t, deployment)
	return deployment, pdb
}

func requireSoftPodAntiAffinity(t *testing.T, deployment *appsv1.Deployment) {
	t.Helper()
	podAntiAffinity := deployment.Spec.Template.Spec.Affinity.PodAntiAffinity
	require.NotNil(t, podAntiAffinity)
	require.Empty(t, podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
	require.Len(t, podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
	term := podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm
	require.Equal(t, "kubernetes.io/hostname", term.TopologyKey)
	require.Equal(t, deployment.Spec.Selector, term.LabelSelector)
}

func TestOperatorHighAvailability(t *testing.T) {
	testCases := map[string]struct {
		values string
		check  func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget)
	}{
		"defaults render one replica, no anti-affinity and no PDB": {
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.Equal(t, int32(1), *deployment.Spec.Replicas)
				require.Nil(t, deployment.Spec.Template.Spec.Affinity.PodAntiAffinity)
				require.Nil(t, pdb)
			},
		},
		"two replicas render soft anti-affinity and a PDB": {
			values: "operator: {replicaCount: 2}",
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				requireSoftPodAntiAffinity(t, deployment)
				require.NotNil(t, pdb)
				require.Equal(t, intstr.FromInt32(1), *pdb.Spec.MinAvailable)
				require.NotNil(t, pdb.Spec.UnhealthyPodEvictionPolicy)
				require.Equal(t, policyv1.AlwaysAllow, *pdb.Spec.UnhealthyPodEvictionPolicy)
				require.Equal(t, deployment.Spec.Selector, pdb.Spec.Selector)
			},
		},
		"two replicas with user-provided affinity render both the user's node affinity and HA anti-affinity": {
			// This is the user's intended node affinity
			values: `
operator:
  replicaCount: 2
  affinity:
    nodeAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 1
        preference:
          matchExpressions:
          - {key: example.com/pool, operator: Exists}
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, _ *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				// Check if the rendered helm template includes user's intended node affinity
				terms := deployment.Spec.Template.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
				require.Len(t, terms, 1)
				require.Equal(t, "example.com/pool", terms[0].Preference.MatchExpressions[0].Key)
				// Check if the rendered helm template includes the HA node affinity
				requireSoftPodAntiAffinity(t, deployment)
			},
		},
		"two replicas with HA keys missing (--reuse-values from an older chart) render soft anti-affinity and a PDB": {
			// A null value deletes the key from the merged values. This copies the
			// values that an older release has: the release has no podAntiAffinity
			// or podDisruptionBudget keys.
			values: `
operator:
  replicaCount: 2
  podAntiAffinity: null
  podDisruptionBudget: null
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				requireSoftPodAntiAffinity(t, deployment)
				require.NotNil(t, pdb)
				require.Equal(t, deployment.Spec.Selector, pdb.Spec.Selector)
			},
		},
		"two replicas with HA features disabled render no anti-affinity and no PDB": {
			values: `
operator:
  replicaCount: 2
  podAntiAffinity: {enabled: false}
  podDisruptionBudget: {enabled: false}
`,
			check: func(t *testing.T, deployment *appsv1.Deployment, pdb *policyv1.PodDisruptionBudget) {
				require.NotNil(t, deployment.Spec.Replicas)
				require.Equal(t, int32(2), *deployment.Spec.Replicas)
				require.Nil(t, deployment.Spec.Template.Spec.Affinity.PodAntiAffinity)
				require.Nil(t, pdb)
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			deployment, pdb := renderChart(t, tc.values)
			tc.check(t, deployment, pdb)
		})
	}
}

// TestDCGMExporterWebConfig checks that dcgmExporter.webConfig reaches the CR only when a
// Secret name is set, and that the chart asks for its key.
func TestDCGMExporterWebConfig(t *testing.T) {
	testCases := map[string]struct {
		webConfig     string
		wantWebConfig any
	}{
		"not set": {webConfig: "{name: \"\", key: \"\"}"},
		"string values that resemble YAML scalars": {
			webConfig:     `{name: "true", key: "0123"}`,
			wantWebConfig: map[string]any{"name": "true", "key": "0123"},
		},
		"set": {
			webConfig:     "{name: exporter-tls, key: web.yaml}",
			wantWebConfig: map[string]any{"name": "exporter-tls", "key": "web.yaml"},
		},
	}

	for _, kind := range []string{"ClusterPolicy", "GPUCluster"} {
		for name, tc := range testCases {
			t.Run(kind+"/"+name, func(t *testing.T) {
				values := "clusterPolicy: {deployCR: true}\n"
				if kind == "GPUCluster" {
					values = "clusterPolicy: {deployCR: false}\ngpuCluster: {deployCR: true}\ndriver: {nvidiaDriverCRD: {enabled: true}}\n"
				}
				values += "dcgmExporter: {webConfig: " + tc.webConfig + ", serviceMonitor: {scheme: https}}\n"

				var exporter map[string]any
				for _, doc := range helmTemplate(t, values) {
					var object struct {
						metav1.TypeMeta
						Spec struct {
							DCGMExporter map[string]any `json:"dcgmExporter"`
						} `json:"spec"`
					}
					require.NoError(t, yaml.Unmarshal([]byte(doc), &object))
					if object.Kind == kind {
						exporter = object.Spec.DCGMExporter
					}
				}
				require.NotNil(t, exporter)
				require.Equal(t, tc.wantWebConfig, exporter["webConfig"])
			})
		}
	}

	for name, monitor := range map[string]string{
		"uppercase HTTP":                          "scheme: HTTP",
		"uppercase HTTPS with basic auth":         "scheme: HTTPS, basicAuth: {username: {name: client, key: user}, password: {name: client, key: password}}",
		"uppercase HTTPS with client certificate": "scheme: HTTPS, tlsConfig: {cert: {secret: {name: client, key: tls.crt}}, keySecret: {name: client, key: tls.key}}",
	} {
		t.Run(name, func(t *testing.T) {
			helmTemplate(t, "dcgmExporter: {webConfig: {name: server, key: web.yaml}, serviceMonitor: {"+monitor+"}}")
		})
	}

	for name, tc := range map[string]struct{ values, want string }{
		"missing key":             {"webConfig: {name: exporter-tls}", "dcgmExporter.webConfig.key is required"},
		"missing name":            {"webConfig: {key: web.yaml}", "dcgmExporter.webConfig.name is required"},
		"missing scheme":          {"webConfig: {name: exporter-tls, key: web.yaml}", "dcgmExporter.serviceMonitor.scheme"},
		"mixed case scheme":       {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: Https}", "dcgmExporter.serviceMonitor.scheme"},
		"invalid scheme":          {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: ftp}", "dcgmExporter.serviceMonitor.scheme"},
		"cleartext credentials":   {"serviceMonitor: {scheme: http, basicAuth: {password: {name: client, key: password}}}", "requires HTTPS"},
		"shared password":         {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: https, basicAuth: {password: {name: server, key: password}}}", "basicAuth.password must use a separate Secret"},
		"HTTP client certificate": {"serviceMonitor: {scheme: HTTP, tlsConfig: {cert: {secret: {name: client, key: tls.crt}}, keySecret: {name: client, key: tls.key}}}", "requires HTTPS"},
		"shared client key":       {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: https, tlsConfig: {keySecret: {name: server, key: client.key}}}", "tlsConfig.keySecret must use a separate Secret"},
		"standalone user":         {"serviceMonitor: {basicAuthUser: reader}", "Secret selectors"},
		"standalone users":        {"basicAuth: {users: {}}", "Secret selectors"},
		"standalone TLS":          {"tlsServerConfig: {enabled: true}", "dcgmExporter.webConfig"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := exec.LookPath("helm"); err != nil {
				t.Skip("helm binary not found in PATH")
			}
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--values", "-")
			cmd.Stdin = strings.NewReader("dcgmExporter: {" + tc.values + "}\n")
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), tc.want)
		})
	}
}

// helmTemplate renders the chart with values and returns its YAML documents.
func helmTemplate(t *testing.T, values string) []string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator",
		"--api-versions", "resource.k8s.io/v1/DeviceClass", "--values", "-")
	cmd.Stdin = strings.NewReader(values)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())
	return strings.Split(string(out), "\n---\n")
}
