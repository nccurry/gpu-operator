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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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

// TestExporterConfigValues checks how both chart modes pass new and legacy settings to the Operator.
func TestExporterConfigValues(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	const csvName = "true"
	const csvData = "DCGM_FI_DEV_SM_CLOCK_HERTZ, gauge, SM clock frequency (in Hz)."
	tests := map[string]struct {
		values  string
		want    map[string]any
		wantCSV bool
	}{
		"defaults": {},
		"missing and empty maps in saved values": {
			values: "dcgmExporter: {config: {}, rbac: null, webConfig: null}",
		},
		"direct YAML": {
			values: `
dcgmExporter:
  rbac: {readPods: true}
  config:
    metrics:
    - name: gpu
      every: 10s
      entities: [gpu, mig]
    sources:
      kubernetes:
        pod_uid: true
        pod_labels: {enabled: false, allow: ["^app$"]}
    observability: {logs: {format: json, level: "true"}}
`,
			want: map[string]any{
				"rbac": map[string]any{"readPods": true},
				"config": map[string]any{
					"metrics": []any{map[string]any{
						"name": "gpu", "every": "10s", "entities": []any{"gpu", "mig"},
					}},
					"sources": map[string]any{
						"kubernetes": map[string]any{
							"pod_uid": true, "pod_labels": map[string]any{"enabled": false, "allow": []any{"^app$"}},
						},
					},
					"observability": map[string]any{"logs": map[string]any{"format": "json", "level": "true"}},
				},
			},
		},
		"ConfigMap and web references": {
			values: `
dcgmExporter:
  rbac: {readPods: false}
  config:
    configMap: {name: exporter-config, key: "true"}
  webConfig: {name: exporter-web, key: "false"}
`,
			want: map[string]any{
				"rbac":      map[string]any{"readPods": false},
				"config":    map[string]any{"configMap": map[string]any{"name": "exporter-config", "key": "true"}},
				"webConfig": map[string]any{"name": "exporter-web", "key": "false"},
			},
		},
		"legacy CSV with YAML overrides": {
			values: fmt.Sprintf(`
dcgmExporter:
  enablePodLabels: true
  enablePodUID: true
  podLabelAllowlistRegex: ["^app$"]
  config:
    name: %q
    create: true
    data: |-
      %s
    observability: {logs: {format: json}}
`, csvName, csvData),
			want: map[string]any{
				"enablePodLabels":        true,
				"enablePodUID":           true,
				"podLabelAllowlistRegex": []any{"^app$"},
				"config": map[string]any{
					"name":          csvName,
					"observability": map[string]any{"logs": map[string]any{"format": "json"}},
				},
			},
			wantCSV: true,
		},
		"existing legacy CSV with explicit false and empty switches": {
			values: `
dcgmExporter:
  enablePodLabels: false
  enablePodUID: false
  podLabelAllowlistRegex: []
  config: {name: "true", create: false, data: ""}
`,
			want: map[string]any{
				"enablePodLabels":        false,
				"enablePodUID":           false,
				"podLabelAllowlistRegex": []any{},
				"config":                 map[string]any{"name": csvName},
			},
		},
	}
	for kind, gpuClusterEnabled := range map[string]bool{"ClusterPolicy": false, "GPUCluster": true} {
		t.Run(kind, func(t *testing.T) {
			for name, test := range tests {
				t.Run(name, func(t *testing.T) {
					values := fmt.Sprintf(`
clusterPolicy: {deployCR: %t}
gpuCluster: {deployCR: %t}
driver: {nvidiaDriverCRD: {enabled: true}}
%s
`, !gpuClusterEnabled, gpuClusterEnabled, test.values)
					cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator",
						"--api-versions", "resource.k8s.io/v1/DeviceClass", "--values", "-")
					cmd.Stdin = strings.NewReader(values)
					output, err := cmd.CombinedOutput()
					require.NoError(t, err, string(output))

					exporter, csv := readExporterChartObjects(t, string(output), kind, csvName)
					require.Equal(t, true, exporter["enabled"])
					require.Equal(t, "dcgm-exporter", exporter["image"])
					for _, key := range []string{"config", "rbac", "enablePodLabels", "enablePodUID", "podLabelAllowlistRegex", "webConfig"} {
						if want, present := test.want[key]; present {
							require.Equal(t, want, exporter[key], key)
						} else {
							require.NotContains(t, exporter, key)
						}
					}
					if test.wantCSV {
						require.NotNil(t, csv)
						require.Equal(t, "gpu-operator", csv.Namespace)
						require.Equal(t, map[string]string{"dcgm-metrics.csv": csvData + "\n"}, csv.Data)
					} else {
						require.Nil(t, csv)
					}
				})
			}
		})
	}
}

// readExporterChartObjects finds the exporter settings and its optional legacy metrics ConfigMap.
func readExporterChartObjects(t *testing.T, output, kind, csvName string) (map[string]any, *corev1.ConfigMap) {
	t.Helper()

	var exporter map[string]any
	var csv *corev1.ConfigMap
	for doc := range strings.SplitSeq(output, "\n---\n") {
		var meta metav1.PartialObjectMetadata
		require.NoError(t, yaml.Unmarshal([]byte(doc), &meta))
		switch meta.Kind {
		case "ClusterPolicy", "GPUCluster":
			require.Equal(t, kind, meta.Kind)
			require.Nil(t, exporter)
			var resource struct {
				Spec struct {
					DCGMExporter map[string]any
				}
			}
			require.NoError(t, yaml.Unmarshal([]byte(doc), &resource))
			exporter = resource.Spec.DCGMExporter
		case "ConfigMap":
			if meta.Name != csvName {
				continue
			}
			csv = &corev1.ConfigMap{}
			require.NoError(t, yaml.Unmarshal([]byte(doc), csv))
		}
	}
	return exporter, csv
}

// TestLegacyExporterCSVRejectsInvalidName checks invalid names before the chart creates a ConfigMap.
func TestLegacyExporterCSVRejectsInvalidName(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, name := range []string{"Invalid/name", "123"} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--values", "-")
			cmd.Stdin = strings.NewReader(fmt.Sprintf("dcgmExporter: {config: {name: %s}}", name))
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), "dcgmExporter.config.name must be a valid ConfigMap name")
		})
	}
}

// TestExporterWebConfigRejectsInvalidSelector requires a name, a key, and a non-optional Secret.
func TestExporterWebConfigRejectsInvalidSelector(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for kind, gpuClusterEnabled := range map[string]bool{"ClusterPolicy": false, "GPUCluster": true} {
		t.Run(kind, func(t *testing.T) {
			for selector, want := range map[string]string{
				"name: web-v1":         "dcgmExporter.webConfig.key is required",
				"key: web-config.yaml": "dcgmExporter.webConfig.name is required",
				"name: web-v1, key: web-config.yaml, optional: true": "dcgmExporter.webConfig cannot be optional",
			} {
				t.Run(selector, func(t *testing.T) {
					values := fmt.Sprintf(`
clusterPolicy: {deployCR: %t}
gpuCluster: {deployCR: %t}
driver: {nvidiaDriverCRD: {enabled: true}}
dcgmExporter: {webConfig: {%s}}
`, !gpuClusterEnabled, gpuClusterEnabled, selector)
					cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator",
						"--api-versions", "resource.k8s.io/v1/DeviceClass", "--values", "-")
					cmd.Stdin = strings.NewReader(values)
					output, err := cmd.CombinedOutput()
					require.Error(t, err)
					require.Contains(t, string(output), want)
				})
			}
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

// TestExporterConfigPreservesNestedKeys checks that the packaged CRDs keep exporter YAML.
func TestExporterConfigPreservesNestedKeys(t *testing.T) {
	for _, name := range []string{"nvidia.com_clusterpolicies.yaml", "nvidia.com_gpuclusters.yaml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("crds", name))
			require.NoError(t, err)

			var crd apiextensionsv1.CustomResourceDefinition
			require.NoError(t, yaml.Unmarshal(data, &crd))
			require.NotEmpty(t, crd.Spec.Versions)

			for _, version := range crd.Spec.Versions {
				spec := version.Schema.OpenAPIV3Schema.Properties["spec"]
				exporter := spec.Properties["dcgmExporter"]
				config := exporter.Properties["config"]

				require.Equal(t, "object", config.Type)
				require.NotNil(t, config.XPreserveUnknownFields)
				require.True(t, *config.XPreserveUnknownFields)
				require.NotContains(t, exporter.Properties, "nativeConfig")
			}
		})
	}
}

// TestGPUClusterRollingUpdateLimitRendersAsString checks that numeric Helm values match the
// GPUCluster field type.
func TestGPUClusterRollingUpdateLimitRendersAsString(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}
	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--api-versions", "resource.k8s.io/v1/DeviceClass",
		"--set", "clusterPolicy.deployCR=false,gpuCluster.deployCR=true",
		"--set", "driver.nvidiaDriverCRD.enabled=true",
		"--set", "daemonsets.rollingUpdate.maxUnavailable=2",
		"--show-only", "templates/gpucluster.yaml")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	var resource struct {
		Spec struct {
			Daemonsets struct {
				RollingUpdate struct {
					MaxUnavailable any
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(out, &resource))
	require.Equal(t, "2", resource.Spec.Daemonsets.RollingUpdate.MaxUnavailable)
}
