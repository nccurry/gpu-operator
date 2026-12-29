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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestRenderConfig(t *testing.T) {
	tests := map[string]struct {
		spec    gpuv1.DCGMExporterSpec
		options Options
		// exporterConfig is the user's exporter YAML.
		exporterConfig string
		// update changes the default config into the expected one.
		update func(config map[string]any)
	}{
		"defaults": {
			update: func(map[string]any) {},
		},
		"4.11 accepts the previous schema explicitly": {
			options:        Options{Image: "dcgm-exporter:4.11.0"},
			exporterConfig: "{outputs: {prometheus: {schema: dcgm/v1}}}",
			update:         func(map[string]any) {},
		},
		"a custom image can opt into the 4.11 schema": {
			options:        Options{Image: "dcgm-exporter:custom"},
			exporterConfig: "{outputs: {prometheus: {schema: dcgm/1.0.0}}}",
			update: func(config map[string]any) {
				config["outputs"].(map[string]any)["prometheus"].(map[string]any)["schema"] = "dcgm/1.0.0"
			},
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
		"exporter YAML adds keys and replaces lists": {
			exporterConfig: `{observability: {logs: {format: json}}, metrics: [{name: gpu, file: /custom.csv}]}`,
			update: func(config map[string]any) {
				config["observability"] = map[string]any{"logs": map[string]any{"format": "json"}}
				config["metrics"] = []any{map[string]any{"name": "gpu", "file": "/custom.csv"}}
			},
		},
		"exporter YAML merges into generated maps": {
			spec:           gpuv1.DCGMExporterSpec{EnablePodLabels: new(true)},
			options:        Options{RemoteHostEngine: "nvidia-dcgm:5555"},
			exporterConfig: `{sources: {dcgm: {hostengine: "localhost:5555"}, kubernetes: {pod_labels: {allow: ["^app$"]}}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{
					"dcgm": map[string]any{"hostengine": "localhost:5555"},
					"kubernetes": map[string]any{
						"pod_uid":    false,
						"pod_labels": map[string]any{"enabled": true, "allow": []any{"^app$"}},
					},
				}
			},
		},
		"exporter YAML null leaves the generated value": {
			options:        Options{RemoteHostEngine: "nvidia-dcgm:5555"},
			exporterConfig: `{sources: null, observability: {logs: null, metrics: {enabled: true}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"dcgm": map[string]any{"hostengine": "nvidia-dcgm:5555"}}
				config["observability"] = map[string]any{"metrics": map[string]any{"enabled": true}}
			},
		},
		"exporter YAML can't change the Operator's keys": {
			options: Options{HostNetwork: true},
			exporterConfig: `{version: 3, server: {listen_health: ":9999", read_timeout: 5s},
				outputs: {prometheus: {listen: ":9500", schema: custom}}}`,
			update: func(config map[string]any) {
				config["server"] = map[string]any{"listen_health": "127.0.0.1:9401", "read_timeout": "5s"}
				config["outputs"].(map[string]any)["prometheus"].(map[string]any)["schema"] = "custom"
			},
		},
		"web config": {
			spec: gpuv1.DCGMExporterSpec{WebConfig: webConfig},
			update: func(config map[string]any) {
				config["server"] = map[string]any{"listen_health": ":9401", "web_config_file": "/etc/dcgm-exporter/operator/web-config/web.yaml"}
			},
		},
		"exporter YAML can't move the web config file": {
			spec:           gpuv1.DCGMExporterSpec{WebConfig: webConfig},
			exporterConfig: `{server: {web_config_file: /tmp/web.yaml}}`,
			update: func(config map[string]any) {
				config["server"] = map[string]any{"listen_health": ":9401", "web_config_file": "/etc/dcgm-exporter/operator/web-config/web.yaml"}
			},
		},
		"exporter YAML can't move the mounted HPC job mapping directory": {
			spec:           gpuv1.DCGMExporterSpec{HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)}},
			exporterConfig: `{sources: {hpc_jobs: {mapping_dir: /other}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"hpc_jobs": map[string]any{"mapping_dir": "/var/lib/dcgm-exporter/job-mapping"}}
				enrichment(config)["hpc_jobs"] = "auto"
			},
		},
		"exporter YAML pod labels without an allowlist allow every label": {
			exporterConfig: `{sources: {kubernetes: {pod_labels: {enabled: true}}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_labels": map[string]any{"enabled": true, "allow": []any{".*"}},
				}}
			},
		},
		"exporter YAML pod UID without an allowlist allows every label": {
			exporterConfig: `{sources: {kubernetes: {pod_uid: true}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_uid":    true,
					"pod_labels": map[string]any{"allow": []any{".*"}},
				}}
			},
		},
		"exporter YAML pod labels keep their allowlist": {
			exporterConfig: `{sources: {kubernetes: {pod_labels: {enabled: true, allow: ["^app$"]}}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"kubernetes": map[string]any{
					"pod_labels": map[string]any{"enabled": true, "allow": []any{"^app$"}},
				}}
			},
		},
		"exporter YAML that replaces the Operator's maps": {
			exporterConfig: `{server: ":9999", outputs: {prometheus: "off"}}`,
			update: func(config map[string]any) {
				config["outputs"] = map[string]any{"prometheus": map[string]any{"type": "prometheus", "listen": ":9400"}}
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.spec.ExporterConfig = exporterConfig(t, test.exporterConfig)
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

// The table above compares parsed YAML, which turns numbers into floats, so check the
// rendered text for a number that a float can't hold.
func TestRenderConfigKeepsLargeNumbers(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{ExporterConfig: exporterConfig(t, `{observability: {trace_id: 12345678901234567891}}`)}
	data, err := RenderConfig(spec, Options{})
	require.NoError(t, err)
	require.Contains(t, string(data), "trace_id: 12345678901234567891\n")
}

func TestExporterConfigChecks(t *testing.T) {
	tests := map[string]struct {
		exporterConfig  string
		webConfig       *gpuv1.DCGMExporterWebConfig
		wantErr         string
		wantLegacyErr   bool
		wantPodMetadata bool
	}{
		"not set": {},
		"empty":   {exporterConfig: "{}"},
		"logs only": {
			exporterConfig: "{observability: {logs: {format: json}}}",
			wantLegacyErr:  true,
		},
		"pod UID": {
			exporterConfig:  "{sources: {kubernetes: {pod_uid: true}}}",
			wantLegacyErr:   true,
			wantPodMetadata: true,
		},
		"pod labels": {
			exporterConfig:  "{sources: {kubernetes: {pod_labels: {enabled: true}}}}",
			wantLegacyErr:   true,
			wantPodMetadata: true,
		},
		"pod metadata turned off": {
			exporterConfig: "{sources: {kubernetes: {pod_uid: false, pod_labels: {enabled: false}}}}",
			wantLegacyErr:  true,
		},
		"web config": {
			webConfig:     webConfig,
			wantLegacyErr: true,
		},
		"not a mapping": {
			exporterConfig: "[a, b]",
			wantErr:        "failed to read spec.dcgmExporter.exporterConfig: json: cannot unmarshal array",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{ExporterConfig: exporterConfig(t, test.exporterConfig), WebConfig: test.webConfig}

			_, err := RenderConfig(spec, Options{})
			legacyErr := CheckLegacyImageConfig(spec)
			switch {
			case test.wantErr != "":
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, legacyErr, test.wantErr)
			case test.wantLegacyErr:
				require.NoError(t, err)
				field := "spec.dcgmExporter.exporterConfig"
				if test.webConfig != nil {
					field = "spec.dcgmExporter.webConfig"
				}
				require.EqualError(t, legacyErr, field+" needs DCGM Exporter 4.10 or later; "+
					"remove it or use a newer exporter image")
			default:
				require.NoError(t, err)
				require.NoError(t, legacyErr)
			}
			access := Resolve(spec, Options{}).APIAccess(spec)
			require.Equal(t, test.wantPodMetadata, access.ReadsPods)
		})
	}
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

// exporterConfig converts YAML to the exporterConfig field, or returns nil for "".
func exporterConfig(t *testing.T, yamlText string) *apiextensionsv1.JSON {
	t.Helper()
	if yamlText == "" {
		return nil
	}
	data, err := yaml.YAMLToJSON([]byte(yamlText))
	require.NoError(t, err)
	return &apiextensionsv1.JSON{Raw: data}
}

func TestNativePodAccess(t *testing.T) {
	const virtual = "sources: {kubernetes: {virtual_gpus: true}}"
	const disabled = "sources: {kubernetes: {pod_uid: true}}\nmetrics: [{enrichment: {kubernetes: false}}]"
	for name, tc := range map[string]struct {
		config string
		env    []gpuv1.EnvVar
		args   []string
		pods   bool
	}{
		"best effort virtual GPUs":               {config: "sources: {kubernetes: {virtual_gpus: auto}}", pods: true},
		"quoted virtual GPU switch":              {config: "sources: {kubernetes: {virtual_gpus: 'true'}}", pods: true},
		"quoted disabled virtual GPUs":           {config: "sources: {kubernetes: {virtual_gpus: 'false'}}"},
		"unknown mode grants no access":          {config: "sources: {kubernetes: {virtual_gpus: invalid}}"},
		"flag disables best effort virtual GPUs": {config: "sources: {kubernetes: {virtual_gpus: auto}}", args: []string{"--kubernetes-virtual-gpus=false"}},
		"virtual GPUs":                           {config: virtual, pods: true},
		"environment disables virtual GPUs":      {config: virtual, env: []gpuv1.EnvVar{{Name: "KUBERNETES_VIRTUAL_GPUS", Value: "false"}}},
		"flag disables Kubernetes":               {config: virtual, args: []string{"--kubernetes=false"}},
		"disabled enrichment":                    {config: disabled},
		"quoted switch":                          {config: virtual + "\nmetrics: [{enrichment: {kubernetes: ' False '}}]"},
		"environment enables Kubernetes":         {config: disabled, env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}}, pods: true},
		"flag enables Kubernetes":                {config: disabled, args: []string{"-k"}, pods: true},
		"auto enrichment":                        {config: virtual + "\nmetrics: [{enrichment: {kubernetes: auto}}]", pods: true},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Image: "dcgm-exporter", Version: "4.11.0", ExporterConfig: exporterConfig(t, tc.config), Env: tc.env, Args: tc.args}
			access := Resolve(spec, Options{}).APIAccess(spec)
			require.Equal(t, tc.pods, access.ReadsPods)
			require.False(t, access.ReadsConfigMap)
		})
	}
}
