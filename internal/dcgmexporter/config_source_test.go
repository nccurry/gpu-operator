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

package dcgmexporter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestExporterConfigSourceErrors checks invalid inputs before template rendering.
func TestExporterConfigSourceErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		data   string
		want   string
	}{
		"scalar":        {"true", "", "must contain a YAML mapping"},
		"two sources":   {"configMap: {name: team-v2, key: exporter.yaml}\nserver: {}", "", "either direct exporter options or configMap"},
		"missing name":  {"configMap: {key: exporter.yaml}", "", ".configMap.name"},
		"missing key":   {"configMap: {name: team-v2}", "", ".configMap.key"},
		"missing map":   {"configMap: {name: missing, key: exporter.yaml}", "", "was not found in the Operator namespace"},
		"missing data":  {"configMap: {name: team-v2, key: unknown.yaml}", "{}", "key \"unknown.yaml\" was not found"},
		"bad YAML":      {"configMap: {name: team-v2, key: exporter.yaml}", "server: [", "must contain a YAML mapping"},
		"two documents": {"configMap: {name: team-v2, key: exporter.yaml}", "{}\n---\n{}", "must contain a single YAML mapping"},
		"duplicate key": {"configMap: {name: team-v2, key: exporter.yaml}", "server: {}\nserver: {}", "must contain a YAML mapping"},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "team-v2", Namespace: "operator"},
				Immutable:  new(true),
				Data:       map[string]string{"exporter.yaml": tc.data},
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap).Build()
			spec := &gpuv1.DCGMExporterSpec{Config: configOptionsJSON(t, tc.config)}
			_, err := ResolveExporterConfig(t.Context(), reader, "operator", currentExporterImage, spec, "", false)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// TestExporterConfigBoundsInput checks that short, readable aliases work and oversized input fails early.
func TestExporterConfigBoundsInput(t *testing.T) {
	assert.NoError(t, checkConfigInput([]byte("server: &listen {listen_health: ':9401'}\nother: *listen")))

	deep := "server: " + strings.Repeat("{section: ", maxConfigDepth) + "true" + strings.Repeat("}", maxConfigDepth)
	assert.ErrorContains(t, checkConfigInput([]byte(deep)), "too large or deeply nested")

	reused := "source: &text " + strings.Repeat("a", 20*1024) + "\nrefs: [" + strings.Repeat("*text, ", 60) + "]"
	assert.ErrorContains(t, checkConfigInput([]byte(reused)), "too large or deeply nested")
}

// TestExporterConfigPassesThroughLegacyMetrics checks that rendering can run before the CSV exists.
func TestExporterConfigPassesThroughLegacyMetrics(t *testing.T) {
	for _, image := range []string{"dcgm-exporter:4.9.0", currentExporterImage} {
		t.Run(image, func(t *testing.T) {
			reader := fake.NewClientBuilder().Build()
			t.Run("mounted CSV", func(t *testing.T) {
				spec := &gpuv1.DCGMExporterSpec{Config: configOptionsJSON(t, "name: custom-counters")}

				resolved, err := ResolveExporterConfig(t.Context(), reader, "operator", image, spec, "", false)
				require.NoError(t, err)

				volume, mount := resolved.MetricsConfigVolume()
				require.NotNil(t, volume)
				require.NotNil(t, mount)
				assert.Equal(t, "custom-counters", volume.ConfigMap.Name)
				assert.Equal(t, []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}}, volume.ConfigMap.Items)
				assert.Equal(t, "/etc/dcgm-exporter/operator/metrics", mount.MountPath)
			})

			t.Run("API-backed CSV", func(t *testing.T) {
				spec := &gpuv1.DCGMExporterSpec{Args: []string{"-m", "operator:custom-counters"}}

				resolved, err := ResolveExporterConfig(t.Context(), reader, "operator", image, spec, "", false)
				require.NoError(t, err)

				assert.True(t, resolved.ConfigMapData)
				assert.Equal(t, spec.Args, resolved.Args)
			})
		})
	}
}

// TestExporterConfigRejectsInvalidLegacySelectors checks the reference syntax without reading a ConfigMap.
func TestExporterConfigRejectsInvalidLegacySelectors(t *testing.T) {
	for name, tc := range map[string]struct {
		spec gpuv1.DCGMExporterSpec
		want string
	}{
		"CSV name": {
			spec: gpuv1.DCGMExporterSpec{Config: configOptionsJSON(t, "name: Invalid/name")},
			want: "valid ConfigMap name",
		},
		"API selector": {
			spec: gpuv1.DCGMExporterSpec{Args: []string{"-m", "operator:api-data:extra"}},
			want: "valid namespace:name",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveExporterConfig(t.Context(), nil, "operator", currentExporterImage, &tc.spec, "", false)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "Invalid/name")
		})
	}
}
