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
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestRenderConfig(t *testing.T) {
	tests := map[string]struct {
		spec    gpuv1.DCGMExporterSpec
		options Options
		// update changes the default config into the expected one.
		update func(config map[string]any)
	}{
		"defaults": {
			update: func(map[string]any) {},
		},
		"custom metrics CSV": {
			spec: gpuv1.DCGMExporterSpec{MetricsConfig: &gpuv1.DCGMExporterMetricsConfig{Name: "custom"}},
			update: func(config map[string]any) {
				metric(config)["file"] = "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv"
			},
		},
		"standalone host engine": {
			options: Options{RemoteHostEngine: "nvidia-dcgm:5555"},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"dcgm": map[string]any{"hostengine": "nvidia-dcgm:5555"}}
			},
		},
		"host networking binds health to loopback": {
			options: Options{HostNetwork: true},
			update: func(config map[string]any) {
				config["server"] = map[string]any{"listen_health": "127.0.0.1:9401"}
			},
		},
		"pod UID only": {
			spec: gpuv1.DCGMExporterSpec{EnablePodUID: new(true)},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_uid":    true,
					"pod_labels": map[string]any{"enabled": false, "allow": []any{".*"}},
				}}
			},
		},
		"pod labels on in env get an allowlist": {
			spec: gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{{Name: PodLabelsEnvName, Value: "true"}}},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_uid":    false,
					"pod_labels": map[string]any{"enabled": false, "allow": []any{".*"}},
				}}
			},
		},
		"pod labels with an allowlist": {
			spec: gpuv1.DCGMExporterSpec{EnablePodLabels: new(true), PodLabelAllowlistRegex: []string{"^app$", "^team$"}},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_uid":    false,
					"pod_labels": map[string]any{"enabled": true, "allow": []any{"^app$", "^team$"}},
				}}
			},
		},
		"DRA": {
			options: Options{EnableDRA: true},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{
					"dra":  map[string]any{"mode": "kubernetes"},
					"dcgm": map[string]any{"detect_bind_unbind": map[string]any{"enabled": true}},
				}
				enrichment(config)["dra"] = "auto"
			},
		},
		"HPC job mapping with the default directory": {
			spec: gpuv1.DCGMExporterSpec{HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)}},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"hpc_jobs": map[string]any{"mapping_dir": "/var/lib/dcgm-exporter/job-mapping"}}
				enrichment(config)["hpc_jobs"] = "auto"
			},
		},
		"HPC job mapping with a custom directory": {
			spec: gpuv1.DCGMExporterSpec{HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{
				Enabled: new(true), Directory: "/run/jobs",
			}},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"hpc_jobs": map[string]any{"mapping_dir": "/run/jobs"}}
				enrichment(config)["hpc_jobs"] = "auto"
			},
		},
		"web config": {
			spec: gpuv1.DCGMExporterSpec{WebConfig: webConfig},
			update: func(config map[string]any) {
				config["server"] = map[string]any{"listen_health": ":9401", "web_config_file": "/etc/dcgm-exporter/operator/web-config/web.yaml"}
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := RenderConfig(&test.spec, test.options)
			require.NoError(t, err)

			var actual map[string]any
			require.NoError(t, yaml.Unmarshal(data, &actual))

			expected := map[string]any{
				"version": float64(2),
				"metrics": []any{map[string]any{
					"name":  "default",
					"file":  "/etc/dcgm-exporter/default-counters.csv",
					"every": "30s",
					"enrichment": map[string]any{
						"kubernetes": "auto",
						"container":  false,
						"dra":        false,
						"hpc_jobs":   false,
					},
				}},
				"outputs": map[string]any{"prometheus": map[string]any{
					"type":   "prometheus",
					"schema": "dcgm/v1",
					"listen": ":9400",
				}},
				"server": map[string]any{"listen_health": ":9401"},
			}
			test.update(expected)
			require.Equal(t, expected, actual)
		})
	}
}

func TestCheckLegacyImageConfig(t *testing.T) {
	require.NoError(t, CheckLegacyImageConfig(&gpuv1.DCGMExporterSpec{}))
	require.ErrorContains(t, CheckLegacyImageConfig(&gpuv1.DCGMExporterSpec{WebConfig: webConfig}),
		"spec.dcgmExporter.webConfig needs DCGM Exporter 4.10 or later")
}

func TestGeneratedPrometheusSchema(t *testing.T) {
	const repo = "nvcr.io/nvidia/k8s/dcgm-exporter"
	const digest = "@sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed"
	for tag, want := range map[string]string{
		":4.10.0":                    "dcgm/v1",
		":4.8.0-4.10.0-distroless":   "dcgm/v1",
		":4.11.0":                    "dcgm/1.0.0",
		":v4.8.0-4.11.0-ubuntu22.04": "dcgm/1.0.0",
		":4.11.1" + digest:           "dcgm/1.0.0",
		":5.0.0":                     "dcgm/1.0.0",
		":latest":                    "dcgm/v1",
		digest:                       "dcgm/v1",
	} {
		t.Run(tag, func(t *testing.T) {
			data, err := RenderConfig(&gpuv1.DCGMExporterSpec{}, Options{Image: repo + tag})
			require.NoError(t, err)
			var config map[string]any
			require.NoError(t, yaml.Unmarshal(data, &config))
			prometheus := config["outputs"].(map[string]any)["prometheus"].(map[string]any)
			require.Equal(t, want, prometheus["schema"])
		})
	}
}

func metric(config map[string]any) map[string]any {
	return config["metrics"].([]any)[0].(map[string]any)
}

func enrichment(config map[string]any) map[string]any {
	return metric(config)["enrichment"].(map[string]any)
}
