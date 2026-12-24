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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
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

// helmTemplate renders the chart in the gpu-operator namespace and returns its YAML documents.
// It reports DRA as served, which only the GPUCluster checks read.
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

// renderChart returns the operator Deployment and, if rendered, its PodDisruptionBudget.
func renderChart(t *testing.T, values string) (*appsv1.Deployment, *policyv1.PodDisruptionBudget) {
	t.Helper()
	var deployment *appsv1.Deployment
	var pdb *policyv1.PodDisruptionBudget
	for _, doc := range helmTemplate(t, values) {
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

// TestDCGMExporterConfigValues checks that dcgmExporter.config selects the custom metrics
// CSV and dcgmExporter.exporterConfig reaches the exporterConfig field.
func TestDCGMExporterConfigValues(t *testing.T) {
	csvValues := `config: {name: "0123", create: true, data: "DCGM_FI_DEV_GPU_TEMP, gauge, temperature"}`
	overlayValues := "exporterConfig: {observability: {logs: {format: json}}}"
	// Kubernetes names stay strings even when YAML would parse them as numbers.
	csvConfig := map[string]any{"name": "0123"}
	overlay := map[string]any{"observability": map[string]any{"logs": map[string]any{"format": "json"}}}

	testCases := map[string]struct {
		exporterValues    string
		wantConfig        any
		wantExporterYAML  any
		wantCSVConfigMaps int
	}{
		"no config":    {},
		"CSV only":     {exporterValues: csvValues, wantConfig: csvConfig, wantCSVConfigMaps: 1},
		"overlay only": {exporterValues: overlayValues, wantExporterYAML: overlay},
		"CSV and overlay": {
			exporterValues:    csvValues + ", " + overlayValues,
			wantConfig:        csvConfig,
			wantExporterYAML:  overlay,
			wantCSVConfigMaps: 1,
		},
		"exporter YAML under config is not passed on": {
			exporterValues: `config: {name: "0123", observability: {logs: {format: json}}}`,
			wantConfig:     csvConfig,
		},
	}

	for _, kind := range []string{"ClusterPolicy", "GPUCluster"} {
		for name, tc := range testCases {
			t.Run(kind+"/"+name, func(t *testing.T) {
				values := "clusterPolicy: {deployCR: true}\n"
				if kind == "GPUCluster" {
					values = "clusterPolicy: {deployCR: false}\ngpuCluster: {deployCR: true}\ndriver: {nvidiaDriverCRD: {enabled: true}}\n"
				}
				if tc.exporterValues != "" {
					values += "dcgmExporter: {" + tc.exporterValues + "}\n"
				}

				var exporter map[string]any
				csvConfigMaps := 0
				for _, doc := range helmTemplate(t, values) {
					var object struct {
						metav1.TypeMeta
						Spec struct {
							DCGMExporter map[string]any `json:"dcgmExporter"`
						} `json:"spec"`
						Metadata metav1.ObjectMeta `json:"metadata"`
						Data     map[string]string `json:"data"`
					}
					require.NoError(t, yaml.Unmarshal([]byte(doc), &object))
					switch {
					case object.Kind == kind:
						exporter = object.Spec.DCGMExporter
					case object.Kind == "ConfigMap" && object.Data["dcgm-metrics.csv"] != "":
						require.Equal(t, csvConfig["name"], object.Metadata.Name)
						csvConfigMaps++
					}
				}
				require.NotNil(t, exporter)
				require.Equal(t, tc.wantConfig, exporter["config"])
				require.Equal(t, tc.wantExporterYAML, exporter["exporterConfig"])
				require.Equal(t, tc.wantCSVConfigMaps, csvConfigMaps)
			})
		}
	}
}

// TestDCGMExporterConfigDeprecation checks that the install notes warn about
// dcgmExporter.config only when it names a CSV ConfigMap.
func TestDCGMExporterConfigDeprecation(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}
	testCases := map[string]struct {
		values      string
		wantWarning bool
	}{
		"not set":        {values: "{}"},
		"exporterConfig": {values: "dcgmExporter: {exporterConfig: {observability: {logs: {format: json}}}}"},
		"CSV ConfigMap":  {values: "dcgmExporter: {config: {name: custom-metrics}}", wantWarning: true},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("helm", "install", "gpu-operator", ".", "--dry-run=client", "--values", "-")
			cmd.Stdin = strings.NewReader(tc.values)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			_, notes, found := strings.Cut(string(out), "\nNOTES:\n")
			require.True(t, found, string(out))
			require.Equal(t, tc.wantWarning, strings.Contains(notes, "dcgmExporter.config is deprecated"), notes)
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

	for name, tc := range map[string]struct{ values, want string }{
		"missing key":           {"webConfig: {name: exporter-tls}", "dcgmExporter.webConfig.key is required"},
		"missing name":          {"webConfig: {key: web.yaml}", "dcgmExporter.webConfig.name is required"},
		"missing scheme":        {"webConfig: {name: exporter-tls, key: web.yaml}", "dcgmExporter.serviceMonitor.scheme"},
		"invalid scheme":        {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: ftp}", "dcgmExporter.serviceMonitor.scheme"},
		"cleartext credentials": {"serviceMonitor: {scheme: http, basicAuth: {password: {name: client, key: password}}}", "requires HTTPS"},
		"shared password":       {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: https, basicAuth: {password: {name: server, key: password}}}", "basicAuth.password must use a separate Secret"},
		"shared client key":     {"webConfig: {name: server, key: web.yaml}, serviceMonitor: {scheme: https, tlsConfig: {keySecret: {name: server, key: client.key}}}", "tlsConfig.keySecret must use a separate Secret"},
		"standalone user":       {"serviceMonitor: {basicAuthUser: reader}", "Secret selectors"},
		"standalone users":      {"basicAuth: {users: {}}", "Secret selectors"},
		"standalone TLS":        {"tlsServerConfig: {enabled: true}", "dcgmExporter.webConfig"},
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

// TestDCGMExporterConfigDefaults checks that the commented Operator defaults under
// dcgmExporter.config in values.yaml match the config that the Operator generates.
func TestDCGMExporterConfigDefaults(t *testing.T) {
	data, err := os.ReadFile("values.yaml")
	require.NoError(t, err)
	values := string(data)
	defaults := commentedYAML(t, values, "# Operator defaults:", "# The Operator adds these sources")
	sources := commentedYAML(t, values, "# The Operator adds these sources when the settings named are on:",
		"# End of the Operator defaults.")

	generated, err := dcgmexporter.RenderConfig(&gpuv1.DCGMExporterSpec{}, dcgmexporter.Options{})
	require.NoError(t, err)
	require.Equal(t, unmarshal(t, generated), defaults)

	on := new(true)
	generated, err = dcgmexporter.RenderConfig(&gpuv1.DCGMExporterSpec{
		EnablePodLabels: on,
		EnablePodUID:    on,
		HPCJobMapping:   &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: on},
	}, dcgmexporter.Options{RemoteHostEngine: "nvidia-dcgm:5555", EnableDRA: true})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"sources": unmarshal(t, generated)["sources"]}, sources)
}

// TestDCGMExporterConfigExample checks that the exporterConfig example in values.yaml
// replaces the CSV metrics file with inline fields, as its comment says.
func TestDCGMExporterConfigExample(t *testing.T) {
	data, err := os.ReadFile("values.yaml")
	require.NoError(t, err)
	example := commentedYAML(t, string(data), "metrics; an entry takes either \"file\" or \"fields\":",
		"# End of the example.")
	exporterConfig, err := json.Marshal(example["exporterConfig"])
	require.NoError(t, err)

	generated, err := dcgmexporter.RenderConfig(&gpuv1.DCGMExporterSpec{
		MetricsConfig:  &gpuv1.DCGMExporterMetricsConfig{Name: "custom-metrics"},
		ExporterConfig: &apiextensionsv1.JSON{Raw: exporterConfig},
	}, dcgmexporter.Options{})
	require.NoError(t, err)
	config := unmarshal(t, generated)
	metrics := config["metrics"].([]any)
	require.Len(t, metrics, 1)
	entry := metrics[0].(map[string]any)
	require.NotContains(t, entry, "file")
	require.Len(t, entry["fields"], 2)
	require.Equal(t, example["exporterConfig"].(map[string]any)["observability"], config["observability"])
}

// commentedYAML parses the commented YAML lines between the lines that contain start and end.
func commentedYAML(t *testing.T, text, start, end string) map[string]any {
	t.Helper()
	_, after, found := strings.Cut(text, start+"\n")
	require.True(t, found, "values.yaml has no %q line", start)
	block, _, found := strings.Cut(after, end)
	require.True(t, found, "values.yaml has no %q line", end)
	var lines []string
	for line := range strings.SplitSeq(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		yamlLine, ok := strings.CutPrefix(line, "# ")
		require.True(t, ok, "line %q is not commented YAML", line)
		lines = append(lines, yamlLine)
	}
	return unmarshal(t, []byte(strings.Join(lines, "\n")))
}

func unmarshal(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, yaml.Unmarshal(data, &out))
	return out
}
