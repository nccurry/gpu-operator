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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

func TestRenderConfig(t *testing.T) {
	tests := map[string]struct {
		spec    gpuv1.DCGMExporterSpec
		options RenderOptions
		// exporterConfig is the user's exporter YAML.
		exporterConfig string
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
			options: RenderOptions{HostEngine: "nvidia-dcgm:5555"},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"dcgm": map[string]any{"hostengine": "nvidia-dcgm:5555"}}
			},
		},
		"host networking binds health to loopback": {
			options: RenderOptions{HostNetwork: true},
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
			options: RenderOptions{DRA: true},
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"dra": map[string]any{"mode": "kubernetes"}}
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
			options:        RenderOptions{HostEngine: "nvidia-dcgm:5555"},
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
			options:        RenderOptions{HostEngine: "nvidia-dcgm:5555"},
			exporterConfig: `{sources: null, observability: {logs: null, metrics: {enabled: true}}}`,
			update: func(config map[string]any) {
				config["sources"] = map[string]any{"dcgm": map[string]any{"hostengine": "nvidia-dcgm:5555"}}
				config["observability"] = map[string]any{"metrics": map[string]any{"enabled": true}}
			},
		},
		"exporter YAML can't change the Operator's keys": {
			options: RenderOptions{HostNetwork: true},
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

			_, err := RenderConfig(spec, RenderOptions{})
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
			require.Equal(t, test.wantPodMetadata, ExporterConfigEnablesPodMetadata(spec))
		})
	}
}

var webConfig = &gpuv1.DCGMExporterWebConfig{
	Name: "exporter-tls", Key: "web.yaml",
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

func TestDropManagedEnv(t *testing.T) {
	interval := gpuv1.EnvVar{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"}
	webConfigFile := gpuv1.EnvVar{Name: "DCGM_EXPORTER_WEB_CONFIG_FILE", Value: "/custom-web.yaml"}
	env := []gpuv1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
		interval,
		{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom.yaml"},
		webConfigFile,
	}

	tests := map[string]struct {
		webConfig   *gpuv1.DCGMExporterWebConfig
		wantKept    []gpuv1.EnvVar
		wantDropped []string
	}{
		"without webConfig": {
			wantKept:    []gpuv1.EnvVar{interval, webConfigFile},
			wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_CONFIG_FILE"},
		},
		"with webConfig": {
			webConfig:   &gpuv1.DCGMExporterWebConfig{Name: "exporter-tls", Key: "web.yaml"},
			wantKept:    []gpuv1.EnvVar{interval},
			wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_CONFIG_FILE", "DCGM_EXPORTER_WEB_CONFIG_FILE"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Env: slices.Clone(env), WebConfig: test.webConfig}
			kept, dropped := DropManagedEnv(spec)
			require.Equal(t, test.wantKept, kept)
			require.Equal(t, test.wantDropped, dropped)
			require.Equal(t, env, spec.Env, "the input must not change")
		})
	}
}

func TestCheckArgs(t *testing.T) {
	tests := map[string]struct {
		args      []string
		webConfig bool
		wantErr   string
	}{
		"no args":            {},
		"other flags":        {args: []string{"-f", "/etc/custom.csv", "--collect-interval=10000"}},
		"address value only": {args: []string{"--web-config-file", "address"}},
		"long address":       {args: []string{"--address", ":9600"}, wantErr: `"--address"`},
		"long address equals": {
			args: []string{"--address=:9600"}, wantErr: `"--address=:9600"`,
		},
		"single dash address": {args: []string{"-address=:9600"}, wantErr: `"-address=:9600"`},
		"short address":       {args: []string{"-a", ":9600"}, wantErr: `"-a"`},
		"short address equals": {
			args: []string{"-a=:9600"}, wantErr: `"-a=:9600"`,
		},
		"double dash short address": {args: []string{"--a", ":9600"}, wantErr: `"--a"`},
		"config file":               {args: []string{"--config-file", "/custom.yaml"}, wantErr: `"--config-file"`},
		"config file equals": {
			args: []string{"-config-file=/custom.yaml"}, wantErr: `"-config-file=/custom.yaml"`,
		},
		"web config file with webConfig": {
			args: []string{"--web-config-file", "/web.yaml"}, webConfig: true, wantErr: `"--web-config-file"`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: test.args}
			if test.webConfig {
				spec.WebConfig = &gpuv1.DCGMExporterWebConfig{Name: "web", Key: "web.yaml"}
			}
			err := CheckArgs(spec)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "remove the dcgm-exporter arg "+test.wantErr)
		})
	}
}
