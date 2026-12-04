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

// TestExporterConfigValuesCanBeMissingFromOlderRelease checks that saved Helm values still render
// when they omit the new selectors.
func TestExporterConfigValuesCanBeMissingFromOlderRelease(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, test := range []struct {
		name    string
		values  string
		wantCR  string
		otherCR string
	}{
		{
			name: "ClusterPolicy",
			values: `
clusterPolicy:
  deployCR: true
gpuCluster:
  deployCR: false
driver:
  nvidiaDriverCRD: {enabled: true}
dcgmExporter:
  nativeConfig: null
  webConfig: null
`,
			wantCR:  "kind: ClusterPolicy",
			otherCR: "kind: GPUCluster",
		},
		{
			name: "GPUCluster",
			values: `
clusterPolicy:
  deployCR: false
gpuCluster:
  deployCR: true
driver:
  nvidiaDriverCRD: {enabled: true}
dcgmExporter:
  nativeConfig: null
  webConfig: null
`,
			wantCR:  "kind: GPUCluster",
			otherCR: "kind: ClusterPolicy",
		},
		{
			name: "ClusterPolicy empty selectors",
			values: `clusterPolicy: {deployCR: true}
gpuCluster: {deployCR: false}
dcgmExporter: {nativeConfig: {}, webConfig: {}}
`,
			wantCR:  "kind: ClusterPolicy",
			otherCR: "kind: GPUCluster",
		},
		{
			name: "GPUCluster empty selectors",
			values: `clusterPolicy: {deployCR: false}
gpuCluster: {deployCR: true}
driver: {nvidiaDriverCRD: {enabled: true}}
dcgmExporter: {nativeConfig: {}, webConfig: {}}
`,
			wantCR:  "kind: GPUCluster",
			otherCR: "kind: ClusterPolicy",
		},
		{
			name: "ClusterPolicy selectors missing from older release values",
			values: `clusterPolicy: {deployCR: true}
gpuCluster: {deployCR: false}
`,
			wantCR:  "kind: ClusterPolicy",
			otherCR: "kind: GPUCluster",
		},
		{
			name: "GPUCluster selectors missing from older release values",
			values: `clusterPolicy: {deployCR: false}
gpuCluster: {deployCR: true}
driver: {nvidiaDriverCRD: {enabled: true}}
`,
			wantCR:  "kind: GPUCluster",
			otherCR: "kind: ClusterPolicy",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator", "--api-versions", "resource.k8s.io/v1/DeviceClass", "--values", "-")
			cmd.Stdin = strings.NewReader(test.values)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			require.Contains(t, string(output), test.wantCR)
			require.NotContains(t, string(output), test.otherCR)
		})
	}
}

// TestExporterConfigValuesRejectPartialSelectors checks that Helm asks for both a resource name
// and a key when either is set.
func TestExporterConfigValuesRejectPartialSelectors(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}

	for _, test := range []struct {
		name   string
		values string
		want   string
	}{
		{
			name: "ClusterPolicy native selector",
			values: `clusterPolicy: {deployCR: true}
gpuCluster: {deployCR: false}
dcgmExporter: {nativeConfig: {name: config-v1}, webConfig: {}}
`,
			want: "dcgmExporter.nativeConfig.key is required",
		},
		{
			name: "ClusterPolicy web selector",
			values: `clusterPolicy: {deployCR: true}
gpuCluster: {deployCR: false}
dcgmExporter: {nativeConfig: {}, webConfig: {name: web-v1}}
`,
			want: "dcgmExporter.webConfig.key is required",
		},
		{
			name: "GPUCluster native selector",
			values: `clusterPolicy: {deployCR: false}
gpuCluster: {deployCR: true}
driver: {nvidiaDriverCRD: {enabled: true}}
dcgmExporter: {nativeConfig: {name: config-v1}, webConfig: {}}
`,
			want: "dcgmExporter.nativeConfig.key is required",
		},
		{
			name: "GPUCluster web selector",
			values: `clusterPolicy: {deployCR: false}
gpuCluster: {deployCR: true}
driver: {nvidiaDriverCRD: {enabled: true}}
dcgmExporter: {nativeConfig: {}, webConfig: {name: web-v1}}
`,
			want: "dcgmExporter.webConfig.key is required",
		},
		{
			name: "ClusterPolicy web key without name",
			values: `clusterPolicy: {deployCR: true}
gpuCluster: {deployCR: false}
dcgmExporter: {nativeConfig: {}, webConfig: {key: web-config.yaml}}
`,
			want: "dcgmExporter.webConfig.name is required",
		},
		{
			name: "GPUCluster web key without name",
			values: `clusterPolicy: {deployCR: false}
gpuCluster: {deployCR: true}
driver: {nvidiaDriverCRD: {enabled: true}}
dcgmExporter: {nativeConfig: {}, webConfig: {key: web-config.yaml}}
`,
			want: "dcgmExporter.webConfig.name is required",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("helm", "template", "gpu-operator", ".", "--namespace", "gpu-operator", "--api-versions", "resource.k8s.io/v1/DeviceClass", "--values", "-")
			cmd.Stdin = strings.NewReader(test.values)
			output, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(output), test.want)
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

// TestDCGMExporterSecurityContextRenderedInBothCRs checks that Helm passes the container settings
// to both Operator APIs.
func TestDCGMExporterSecurityContextRenderedInBothCRs(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}
	crTemplates := []struct {
		name       string
		template   string
		crEnabling string
	}{
		{
			name:       "ClusterPolicy",
			template:   "templates/clusterpolicy.yaml",
			crEnabling: "clusterPolicy:\n  deployCR: true\ngpuCluster:\n  deployCR: false\n",
		},
		{
			name:       "GPUCluster",
			template:   "templates/gpucluster.yaml",
			crEnabling: "clusterPolicy:\n  deployCR: false\ngpuCluster:\n  deployCR: true\ndriver:\n  nvidiaDriverCRD:\n    enabled: true\n",
		},
	}
	securityContexts := []struct {
		name        string
		yaml        string
		want        map[string]any
		wantPresent bool
	}{
		{name: "unset"},
		{
			name:        "full context",
			yaml:        "  securityContext:\n    privileged: false\n    runAsNonRoot: true\n",
			want:        map[string]any{"privileged": false, "runAsNonRoot": true},
			wantPresent: true,
		},
		{
			name:        "empty context",
			yaml:        "  securityContext: {}\n",
			want:        map[string]any{},
			wantPresent: true,
		},
	}

	for _, crTemplate := range crTemplates {
		for _, securityContext := range securityContexts {
			t.Run(crTemplate.name+"/"+securityContext.name, func(t *testing.T) {
				values := crTemplate.crEnabling
				if securityContext.yaml != "" {
					values += "dcgmExporter:\n" + securityContext.yaml
				}
				cmd := exec.Command("helm", // #nosec G204 -- template paths are literals in the test table.
					"template", "gpu-operator", ".", "--namespace", "gpu-operator",
					"--values", "-", "--show-only", crTemplate.template,
					"--api-versions", "resource.k8s.io/v1/DeviceClass",
				)
				cmd.Stdin = strings.NewReader(values)
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				require.NoError(t, err, stderr.String())

				var object map[string]any
				require.NoError(t, yaml.Unmarshal(out, &object))
				spec, ok := object["spec"].(map[string]any)
				require.True(t, ok)
				exporter, ok := spec["dcgmExporter"].(map[string]any)
				require.True(t, ok)
				if securityContext.wantPresent {
					require.Equal(t, securityContext.want, exporter["securityContext"])
				} else {
					require.NotContains(t, exporter, "securityContext")
				}
			})
		}
	}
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

// TestGPUClusterRollingUpdateLimitRendersAsString checks that numeric Helm values match the
// GPUCluster field type.
func TestGPUClusterRollingUpdateLimitRendersAsString(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not found in PATH")
	}
	cmd := exec.Command("helm", "template", "gpu-operator", ".", "--api-versions", "resource.k8s.io/v1/DeviceClass",
		"--set", "clusterPolicy.deployCR=false,gpuCluster.deployCR=true,driver.nvidiaDriverCRD.enabled=true,daemonsets.rollingUpdate.maxUnavailable=2",
		"--show-only", "templates/gpucluster.yaml")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), `maxUnavailable: "2"`)
}
