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
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// TestExporterConfigReadsLegacyMetricSources checks source availability before rendering.
func TestExporterConfigReadsLegacyMetricSources(t *testing.T) {
	binaryCSV := csvConfigMap("binary-csv")
	binaryCSV.BinaryData = map[string][]byte{"dcgm-metrics.csv": []byte(binaryCSV.Data["dcgm-metrics.csv"])}
	binaryCSV.Data = nil
	api := csvConfigMap("api-data")
	api.Data = map[string]string{"metrics": api.Data["dcgm-metrics.csv"]}
	wrongKey := csvConfigMap("wrong-key")
	wrongKey.Data = nil
	wrongKey.BinaryData = map[string][]byte{"metrics": []byte("binary")}
	reader := exporterConfigReader(t, binaryCSV, api, wrongKey)

	for name, tc := range map[string]struct {
		csv, selector, image, want string
	}{
		"valid binary CSV":             {csv: "binary-csv"},
		"invalid CSV name":             {csv: "Invalid/name", want: "valid ConfigMap name"},
		"missing CSV":                  {csv: "missing", want: "was not found"},
		"missing CSV key":              {csv: "wrong-key", want: "dcgm-metrics.csv"},
		"legacy late CSV mount":        {csv: "missing", image: "dcgm-exporter:4.9.0"},
		"own-namespace API":            {selector: "operator: api-data"},
		"missing API map":              {selector: "operator:missing", want: "was not found"},
		"API does not use binary data": {selector: "operator:wrong-key", want: `missing the "metrics" key`},
		"invalid API selector":         {selector: "operator:api-data:extra", want: "valid namespace:name"},
		"cross-namespace API":          {selector: "external-namespace:valid-config"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{}
			if tc.csv != "" {
				spec.Config = configOptionsJSON(t, "name: "+tc.csv)
			}
			if tc.selector != "" {
				spec.Args = []string{"-m", tc.selector}
			}
			image := currentExporterImage
			if tc.image != "" {
				image = tc.image
			}
			resolved, err := ResolveExporterConfig(t.Context(), reader, "operator", image, spec, "", false)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				assert.NotContains(t, err.Error(), "Invalid/name")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.selector != "", resolved.ConfigMapData)
		})
	}
}

// exporterConfigReader seeds only the explicitly selected named sources used in a test.
func exporterConfigReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

// csvConfigMap creates the expected key for a mounted CSV fixture.
func csvConfigMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "operator"},
		Data:       map[string]string{"dcgm-metrics.csv": "DCGM_FI_DEV_GPU_TEMP,gauge,GPU temperature"},
	}
}
