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

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const currentExporterImage = "dcgm-exporter:4.10.0"

// configOptionsJSON makes a CR config from the same YAML a user could supply.
func configOptionsJSON(t *testing.T, source string) *apiextensionsv1.JSON {
	t.Helper()
	data, err := yaml.YAMLToJSON([]byte(source))
	require.NoError(t, err)
	return &apiextensionsv1.JSON{Raw: data}
}

// TestExporterConfigOverlay checks source equivalence, inherited defaults, and list replacement.
func TestExporterConfigOverlay(t *testing.T) {
	const overlay = `
metrics:
  - name: team
    fields:
      - name: DCGM_FI_DEV_GPU_TEMP
        prometheus_type: gauge
        help: GPU temperature
    every: 10s
    enrichment:
      kubernetes: false
sources:
  kubernetes:
    pod_labels:
      enabled: false
      allow: ["^team$"]
    gpu_id_type: device-name
  dcgm:
    hostengine: dcgm.example:5555
observability:
  logs:
    format: json
outputs:
  team: {listen: ":9400"}
`
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "team-v2", Namespace: "operator"},
		Immutable:  new(true),
		BinaryData: map[string][]byte{"exporter.yaml": []byte(overlay)},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap).Build()
	spec := &gpuv1.DCGMExporterSpec{
		EnablePodLabels:        new(true),
		PodLabelAllowlistRegex: []string{"^legacy$"},
		Config:                 configOptionsJSON(t, overlay),
	}

	direct, err := ResolveExporterConfig(t.Context(), reader, "operator", currentExporterImage, spec, "local-dcgm:5555", false)
	require.NoError(t, err)
	spec.Config = configOptionsJSON(t, "configMap: {name: team-v2, key: exporter.yaml}")
	referenced, err := ResolveExporterConfig(t.Context(), reader, "operator", currentExporterImage, spec, "local-dcgm:5555", false)
	require.NoError(t, err)
	assert.Equal(t, direct.ConfigYAML, referenced.ConfigYAML)
	assert.Equal(t, direct.ConfigVolume, referenced.ConfigVolume)
	require.NotNil(t, referenced.ConfigVolume.DownwardAPI)

	config := parseConfig(t, direct.ConfigYAML)
	metric := firstMetric(t, config)
	assert.Equal(t, "team", metric["name"])
	assert.Equal(t, "10s", metric["every"])
	assert.NotContains(t, metric, "file")
	assert.Equal(t, map[string]any{"kubernetes": false, "dra": false, "hpc_jobs": false, "container": false}, metric["enrichment"])
	sources := nestedMap(config, "sources")
	kubernetes := nestedMap(sources, "kubernetes")
	assert.Equal(t, PodResourcesSocket, kubernetes["pod_resources_socket"])
	assert.Equal(t, map[string]any{"enabled": false, "allow": []any{"^team$"}}, kubernetes["pod_labels"])
	assert.Equal(t, "dcgm.example:5555", nestedMap(sources, "dcgm")["hostengine"])
	assert.Equal(t, "json", nestedMap(nestedMap(config, "observability"), "logs")["format"])
	assert.Equal(t, map[string]any{"team": map[string]any{"listen": ":9400", "type": "prometheus", "schema": "dcgm/v1"}}, config["outputs"])
}

// TestExporterConfigSourceErrors checks invalid inputs before template rendering.
func TestExporterConfigSourceErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		data   string
		want   string
	}{
		"scalar":        {"true", "", "must be a YAML mapping"},
		"two sources":   {"configMap: {name: team-v2, key: exporter.yaml}\nserver: {}", "", "either direct exporter options or configMap"},
		"missing name":  {"configMap: {key: exporter.yaml}", "", ".configMap.name"},
		"missing key":   {"configMap: {name: team-v2}", "", ".configMap.key"},
		"missing map":   {"configMap: {name: missing, key: exporter.yaml}", "", "was not found in the Operator namespace"},
		"missing data":  {"configMap: {name: team-v2, key: unknown.yaml}", "{}", "key \"unknown.yaml\" was not found"},
		"bad YAML":      {"configMap: {name: team-v2, key: exporter.yaml}", "server: [", "must contain a YAML mapping"},
		"two documents": {"configMap: {name: team-v2, key: exporter.yaml}", "{}\n---\n{}", "must contain a single YAML mapping"},
		"duplicate key": {"configMap: {name: team-v2, key: exporter.yaml}", "server: {}\nserver: {}", "must contain a YAML mapping"},
		"empty metrics": {"metrics: []", "", "one complete entry"},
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

// TestExporterConfigRepairsManagedWiring checks the projected paths and the warning fields.
func TestExporterConfigRepairsManagedWiring(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		HostNetwork: new(true),
		Config: configOptionsJSON(t, `
name: counters
server:
  listen_health: ":9999"
  systemd_socket: true
  web_config_file: /wrong/web.yaml
outputs:
  prometheus: {listen: "localhost:9500"}
sources:
  dcgm: {hostengine: ""}
  kubernetes: {pod_resources_socket: /other/socket}
  hpc_jobs: {mapping_dir: /other/jobs}
metrics:
  - name: custom
    fields: [{name: DCGM_FI_DEV_GPU_TEMP, prometheus_type: gauge, help: GPU temperature}]
`),
		HPCJobMapping: &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true), Directory: "/my/jobs"},
	}

	resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "local-dcgm:5555", false)
	require.NoError(t, err)
	config := parseConfig(t, resolved.ConfigYAML)
	assert.Equal(t, map[string]any{"listen_health": "127.0.0.1:9401", "systemd_socket": false}, config["server"])
	assert.Equal(t, "127.0.0.1", resolved.ContainerDefaults.StartupProbe.HTTPGet.Host)
	assert.Equal(t, ":9400", nestedMap(nestedMap(config, "outputs"), "prometheus")["listen"])
	sources := nestedMap(config, "sources")
	assert.Equal(t, "local-dcgm:5555", nestedMap(sources, "dcgm")["hostengine"])
	assert.Equal(t, PodResourcesSocket, nestedMap(sources, "kubernetes")["pod_resources_socket"])
	assert.Equal(t, "/my/jobs", nestedMap(sources, "hpc_jobs")["mapping_dir"])
	metrics := firstMetric(t, config)
	assert.Equal(t, "custom", metrics["name"])
	assert.Equal(t, CustomMetricsFilePath, metrics["file"])
	assert.NotContains(t, metrics, "fields")
	assert.Equal(t, "30s", metrics["every"])
	assert.ElementsMatch(t, []ConfigWarning{
		{Field: configField + ".server.listen_health", ManagedValue: "127.0.0.1:9401"},
		{Field: configField + ".server.web_config_file", ManagedValue: nil},
		{Field: configField + ".server.systemd_socket", ManagedValue: false},
		{Field: configField + ".outputs.prometheus.listen", ManagedValue: ":9400"},
		{Field: configField + ".metrics[0].fields", ManagedValue: CustomMetricsFilePath},
		{Field: configField + ".sources.kubernetes.pod_resources_socket", ManagedValue: PodResourcesSocket},
		{Field: configField + ".sources.hpc_jobs.mapping_dir", ManagedValue: "/my/jobs"},
		{Field: configField + ".sources.dcgm.hostengine", ManagedValue: "local-dcgm:5555"},
		{Field: configField + ".name", Replacement: "dcgmExporter.config.metrics"},
	}, resolved.Warnings)
}

// TestExporterConfigChecksEffectiveFacilities covers user input after flag and env precedence.
func TestExporterConfigChecksEffectiveFacilities(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		args   []string
		env    []gpuv1.EnvVar
		want   string
	}{
		"Pod metadata without permission": {config: "sources: {kubernetes: {pod_uid: true}}", want: ".rbac.readPods=true"},
		"flag disables Pod metadata":      {config: "sources: {kubernetes: {pod_uid: true}}", args: []string{"--kubernetes-enable-pod-uid=false"}},
		"DRA flag without DRA":            {args: []string{"--kubernetes-enable-dra"}, want: "require the GPUCluster DRA exporter"},
		"DRA flag false beats env":        {args: []string{"--kubernetes-enable-dra=false"}, env: []gpuv1.EnvVar{{Name: enableDRAEnvName, Value: "true"}}},
		"HPC YAML without mount":          {config: "sources: {hpc_jobs: {mapping_dir: /jobs}}", want: "requires a directory mounted"},
		"HPC env without mount":           {env: []gpuv1.EnvVar{{Name: hpcMappingEnvName, Value: "/jobs"}}, want: "requires a directory mounted"},
		"HPC flag disables env":           {args: []string{"--hpc-job-mapping-dir="}, env: []gpuv1.EnvVar{{Name: hpcMappingEnvName, Value: "/jobs"}}},
		"CSV path without mount":          {args: []string{"-f", CustomMetricsFilePath}, want: "without the mount"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: tc.args, Env: tc.env}
			if tc.config != "" {
				spec.Config = configOptionsJSON(t, tc.config)
			}
			_, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestExporterConfigOptionGuards checks bypasses while retaining compatible CLI and env.
func TestExporterConfigOptionGuards(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Args: []string{
			"--config-file=/other/config", "--web-systemd-socket", "-a", "127.0.0.1:9500",
			"--web-config-file=/other/web.yaml", "--pod-resources-kubelet-socket", "/other/socket",
			"--address=$(LISTENER)", "--collect-interval=2000", "--remote-hostengine-info=remote.example:5555",
		},
		Env: []gpuv1.EnvVar{
			{Name: ConfigFileEnvName, Value: "/other/config"},
			{Name: metricsListenEnvName, Value: ":9500"},
			{Name: "LISTENER", Value: ":9400"},
			{Name: "DCGM_EXPORTER_INTERVAL", Value: "1000"},
		},
	}
	resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	assert.Equal(t, spec.Args[len(spec.Args)-3:], resolved.Args)
	assert.Equal(t, append(append([]gpuv1.EnvVar{}, spec.Env[2:]...), gpuv1.EnvVar{Name: ConfigFileEnvName, Value: ConfigFilePath}), resolved.Env)
	assert.Len(t, resolved.Warnings, 8)

	spec.Args = []string{"-f", DefaultMetricsFilePath}
	spec.Env = []gpuv1.EnvVar{{Name: configMapDataEnvName, Value: "operator:old-counters"}}
	resolved, err = ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	assert.False(t, resolved.ConfigMapData, "a collector flag takes precedence over the ConfigMap environment option")
	require.Len(t, resolved.Env, 1)

	spec.Args = []string{"-m", "operator:old-counters"}
	resolved, err = ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	assert.True(t, resolved.ConfigMapData)
	assert.Equal(t, spec.Args, resolved.Args)

	spec.Config = configOptionsJSON(t, "name: selected-counters")
	resolved, err = ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	assert.False(t, resolved.ConfigMapData)
	assert.Empty(t, resolved.Args)
	assert.Len(t, resolved.Warnings, 2)
}

// TestExporterWarningLog checks explicit deprecated values are logged once per generation.
func TestExporterWarningLog(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		EnablePodUID:           new(false),
		PodLabelAllowlistRegex: []string{},
		Config:                 configOptionsJSON(t, "name: counters\nserver: {listen_health: ':9999'}"),
	}
	resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	owner := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{UID: "uid", Generation: 1}}
	var entries []string
	log := funcr.New(func(_, args string) { entries = append(entries, args) }, funcr.Options{})
	var warnings WarningLog
	warnings.Log(log, owner, resolved.Warnings)
	warnings.Log(log, owner, resolved.Warnings)
	require.Len(t, entries, 4)
	for _, field := range []string{"config.server.listen_health", "config.name", "enablePodUID", "podLabelAllowlistRegex"} {
		assert.Contains(t, strings.Join(entries, "\n"), "dcgmExporter."+field)
	}
	owner.Generation++
	warnings.Log(log, owner, resolved.Warnings)
	assert.Len(t, entries, 8)
}
