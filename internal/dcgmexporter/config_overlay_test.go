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
    virtual_gpus: yes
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
	require.Len(t, config["metrics"], 1)
	metric := firstMetric(t, config)
	assert.Equal(t, "team", metric["name"])
	assert.Equal(t, []any{map[string]any{
		"name": "DCGM_FI_DEV_GPU_TEMP", "prometheus_type": "gauge", "help": "GPU temperature",
	}}, metric["fields"])
	assert.Equal(t, "10s", metric["every"])
	assert.NotContains(t, metric, "file")
	assert.Equal(t, map[string]any{"kubernetes": false, "dra": false, "hpc_jobs": false, "container": false}, metric["enrichment"])
	sources := nestedMap(config, "sources")
	kubernetes := nestedMap(sources, "kubernetes")
	assert.Equal(t, PodResourcesSocket, kubernetes["pod_resources_socket"])
	assert.Equal(t, true, kubernetes["virtual_gpus"])
	assert.Equal(t, map[string]any{"enabled": false, "allow": []any{"^team$"}}, kubernetes["pod_labels"])
	assert.Equal(t, "dcgm.example:5555", nestedMap(sources, "dcgm")["hostengine"])
	assert.Equal(t, "json", nestedMap(nestedMap(config, "observability"), "logs")["format"])
	assert.Equal(t, map[string]any{
		"team": map[string]any{
			"listen": ":9400",
			"type":   "prometheus",
			"schema": "dcgm/v1",
		},
	}, config["outputs"])
}

// TestExporterConfigRejectsEmptyMetrics checks that an overlay supplies a complete metrics entry.
func TestExporterConfigRejectsEmptyMetrics(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{Config: configOptionsJSON(t, "metrics: []")}

	_, err := ResolveExporterConfig(t.Context(), nil, "operator", currentExporterImage, spec, "", false)
	require.ErrorContains(t, err, "one complete entry")
}

// TestExporterConfigRepairsManagedWiring checks the projected paths and the warning fields.
func TestExporterConfigRepairsManagedWiring(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		HostNetwork: new(true),
		Config: configOptionsJSON(t, `
name: counters
version: 1
server:
  listen_health: ":9999"
  systemd_socket: true
  web_config_file: /wrong/web.yaml
outputs:
  prometheus: {listen: "localhost:9500", schema: "dcgm/v2", type: unsupported}
  another: {type: prometheus}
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

	resolved, err := ResolveExporterConfig(
		t.Context(), exporterConfigReader(t, csvConfigMap("counters")),
		"operator", currentExporterImage, spec, "local-dcgm:5555", false,
	)
	require.NoError(t, err)
	config := parseConfig(t, resolved.ConfigYAML)
	assert.Equal(t, map[string]any{"listen_health": "127.0.0.1:9401", "systemd_socket": false}, config["server"])
	assert.Equal(t, "127.0.0.1", resolved.ContainerDefaults.StartupProbe.HTTPGet.Host)
	assert.Equal(t, float64(2), config["version"])
	assert.Equal(t, map[string]any{
		"prometheus": map[string]any{
			"listen": ":9400",
			"type":   "prometheus",
			"schema": "dcgm/v1",
		},
	}, config["outputs"])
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
		{Field: configField + ".version", ManagedValue: 2},
		{Field: configField + ".outputs", ManagedValue: "one Prometheus output"},
		{Field: configField + ".outputs.*.listen", ManagedValue: ":9400"},
		{Field: configField + ".outputs.*.schema", ManagedValue: "dcgm/v1"},
		{Field: configField + ".outputs.*.type", ManagedValue: "prometheus"},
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
		dra    bool
		want   string
	}{
		"DRA flag without DRA": {
			args: []string{"--kubernetes-enable-dra"},
			want: "require the GPUCluster DRA exporter",
		},
		"DRA flag false beats env": {
			args: []string{"--kubernetes-enable-dra=false"},
			env:  []gpuv1.EnvVar{{Name: enableDRAEnvName, Value: "true"}},
		},
		"HPC YAML without mount": {
			config: "sources: {hpc_jobs: {mapping_dir: /jobs}}",
			want:   "requires a directory mounted",
		},
		"HPC env without mount": {
			env:  []gpuv1.EnvVar{{Name: hpcMappingEnvName, Value: "/jobs"}},
			want: "requires a directory mounted",
		},
		"HPC flag disables env": {
			args: []string{"--hpc-job-mapping-dir="},
			env:  []gpuv1.EnvVar{{Name: hpcMappingEnvName, Value: "/jobs"}},
		},
		"YAML CSV path without mount": {
			config: "metrics: [{name: default, file: ' " + CustomMetricsFilePath + " '}]",
			want:   "without the mount",
		},
		"CSV path without mount": {args: []string{"-f", CustomMetricsFilePath}, want: "without the mount"},
		"container enrichment":   {args: []string{"--container-labels"}, want: "container runtime socket"},
		"DRA required without Kubernetes": {
			config: "metrics: [{name: default, file: " + DefaultMetricsFilePath +
				", enrichment: {kubernetes: false, dra: true}}]",
			dra:  true,
			want: "DRA enrichment requires Kubernetes enrichment",
		},
		"auto DRA without Kubernetes": {
			config: "metrics: [{name: default, file: " + DefaultMetricsFilePath + ", enrichment: {kubernetes: false}}]",
			dra:    true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: tc.args, Env: tc.env}
			if tc.config != "" {
				spec.Config = configOptionsJSON(t, tc.config)
			}
			_, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", tc.dra)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestExporterConfigPodReadAccess checks that Pod access follows the effective config.
func TestExporterConfigPodReadAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		config     string
		args       []string
		env        []gpuv1.EnvVar
		legacyUID  bool
		dra        bool
		wantAccess bool
	}{
		"default": {},
		"Pod UID": {
			config:     "sources: {kubernetes: {pod_uid: true}}",
			wantAccess: true,
		},
		"Pod labels": {
			config:     "sources: {kubernetes: {pod_labels: {enabled: true, allow: ['^app$']}}}",
			wantAccess: true,
		},
		"label allowlist alone": {
			config: "sources: {kubernetes: {pod_labels: {allow: ['^app$']}}}",
		},
		"null Kubernetes enrichment keeps the default": {
			config: "metrics: [{name: default, file: " + DefaultMetricsFilePath +
				", enrichment: {kubernetes: null}}]\nsources: {kubernetes: {pod_uid: true}}",
			wantAccess: true,
		},
		"Kubernetes enrichment disabled": {
			config: "metrics: [{name: default, file: " + DefaultMetricsFilePath +
				", enrichment: {kubernetes: false}}]\nsources: {kubernetes: {pod_uid: true}}",
		},
		"flag disables YAML Pod UID": {
			config: "sources: {kubernetes: {pod_uid: true}}",
			args:   []string{"--kubernetes-enable-pod-uid=false"},
		},
		"environment disables YAML Pod labels": {
			config: "sources: {kubernetes: {pod_labels: {enabled: true}}}",
			env:    []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "false"}},
		},
		"YAML disables legacy Pod UID": {
			config:    "sources: {kubernetes: {pod_uid: false}}",
			legacyUID: true,
		},
		"GPUCluster keeps its DRA access": {
			dra:        true,
			wantAccess: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: tc.args, Env: tc.env}
			if tc.config != "" {
				spec.Config = configOptionsJSON(t, tc.config)
			}
			if tc.legacyUID {
				spec.EnablePodUID = new(true)
			}

			resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", tc.dra)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAccess, resolved.ReadPods)
		})
	}
}

// TestExporterLegacyLabelsWithUID checks that enabling labels via env or flags keeps the legacy allowlist.
func TestExporterLegacyLabelsWithUID(t *testing.T) {
	for name, spec := range map[string]*gpuv1.DCGMExporterSpec{
		"flag":        {Args: []string{"--kubernetes-enable-pod-labels"}},
		"environment": {Env: []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "true"}}},
	} {
		t.Run(name, func(t *testing.T) {
			spec.EnablePodUID = new(true)
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
			require.NoError(t, err)

			kubernetes := nestedMap(nestedMap(parseConfig(t, resolved.ConfigYAML), "sources"), "kubernetes")
			assert.Equal(t, true, kubernetes["pod_uid"])
			assert.Equal(t, []any{".*"}, nestedMap(kubernetes, "pod_labels")["allow"])
			assert.True(t, resolved.ReadPods)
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
	assert.Equal(t, []string{"--address=:9400", "--collect-interval=2000", "--remote-hostengine-info=remote.example:5555"}, resolved.Args)
	expectedEnv := append([]gpuv1.EnvVar{}, spec.Env[2:]...)
	expectedEnv = append(expectedEnv, gpuv1.EnvVar{
		Name:  ConfigFileEnvName,
		Value: ConfigFilePath,
	})
	assert.Equal(t, expectedEnv, resolved.Env)
	assert.Len(t, resolved.Warnings, 7)
	assert.Contains(t, resolved.Warnings, ConfigWarning{
		Field: ConfigFileEnvName, ManagedValue: ConfigFilePath, Replacement: configField,
	})
	assert.Contains(t, resolved.Warnings, ConfigWarning{
		Field: "--config-file", ManagedValue: ConfigFilePath, Replacement: configField,
	})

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
	resolved, err = ResolveExporterConfig(
		t.Context(), exporterConfigReader(t, csvConfigMap("selected-counters")),
		"operator", currentExporterImage, spec, "", false,
	)
	require.NoError(t, err)
	assert.False(t, resolved.ConfigMapData)
	assert.Empty(t, resolved.Args)
	assert.Len(t, resolved.Warnings, 3)
}

// TestExporterConfigChecksExpandedOptions covers both Pod permissions and workload wiring.
func TestExporterConfigChecksExpandedOptions(t *testing.T) {
	for _, image := range []string{currentExporterImage, "dcgm-exporter:4.9.0"} {
		t.Run(image, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{
				EnablePodUID: new(true),
				Env: []gpuv1.EnvVar{
					{Name: "LISTEN", Value: ":9400"},
					{Name: "LISTEN_ARG", Value: "--address=$(LISTEN)"},
					{Name: "POD_UID", Value: "false"},
					{Name: podUIDEnvName, Value: "$(POD_UID)"},
					{Name: "REMOTE", Value: "localhost:5555"},
				},
				Args: []string{"$(LISTEN_ARG)", "-r", "$(REMOTE)", "--dump-directory", "$(NODE_NAME)", "--", "$(NODE_NAME)"},
			}

			resolved, err := ResolveExporterConfig(t.Context(), nil, "", image, spec, "", false)
			require.NoError(t, err)
			assert.False(t, resolved.ReadPods)
			assert.True(t, resolved.Options.HostNetwork)
			assert.Equal(t, []string{
				"--address=:9400",
				"-r=localhost:5555",
				"--dump-directory", "$(NODE_NAME)",
				"--", "$(NODE_NAME)",
			}, resolved.Args)
			assert.Contains(t, resolved.Env, gpuv1.EnvVar{Name: podUIDEnvName, Value: "false"})

			spec.Args = []string{"--kubernetes-enable-pod-uid=true", "--address=$(NODE_NAME):9500"}
			resolved, err = ResolveExporterConfig(t.Context(), nil, "", image, spec, "", false)
			require.NoError(t, err)
			assert.True(t, resolved.ReadPods)
			assert.Equal(t, []string{"--kubernetes-enable-pod-uid=true"}, resolved.Args)
			if image == currentExporterImage {
				require.Len(t, resolved.Warnings, 2)
			} else {
				require.Len(t, resolved.Warnings, 1)
			}
		})
	}

	t.Run("listener passed through to kubelet", func(t *testing.T) {
		spec := &gpuv1.DCGMExporterSpec{
			Env:  []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: ":$(LISTEN_PORT)"}},
			Args: []string{"--address=$(LISTEN_ADDRESS)"},
		}

		resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
		require.NoError(t, err)
		assert.Contains(t, resolved.Env, spec.Env[0])
		assert.Equal(t, spec.Args, resolved.Args)
		assert.Empty(t, resolved.Warnings)
	})

	t.Run("expanded mount path", func(t *testing.T) {
		spec := &gpuv1.DCGMExporterSpec{
			Args: []string{"--hpc-job-mapping-dir=$(JOB_DIRECTORY)"},
			Env:  []gpuv1.EnvVar{{Name: "JOB_DIRECTORY", Value: "/jobs"}},
		}
		_, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
		require.ErrorContains(t, err, "requires a directory mounted")

		spec.HPCJobMapping = &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true), Directory: "/jobs"}
		resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"--hpc-job-mapping-dir=/jobs"}, resolved.Args)
	})

	t.Run("preserve a kubelet service address on the Pod network", func(t *testing.T) {
		spec := &gpuv1.DCGMExporterSpec{
			Args: []string{"-r", "$(DCGM_SERVICE_HOST):5555"},
			Env:  []gpuv1.EnvVar{{Name: remoteHostEngineEnvName, Value: "$(DCGM_SERVICE_HOST):5555"}},
		}
		for _, image := range []string{"dcgm-exporter:4.9.0", currentExporterImage} {
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", image, spec, "", false)
			require.NoError(t, err)
			assert.Equal(t, spec.Args, resolved.Args, image)
			assert.Contains(t, resolved.Env, spec.Env[0], image)
			assert.False(t, resolved.Options.HostNetwork, image)
			assert.Empty(t, resolved.Warnings, image)
		}
	})

	t.Run("explicit host networking permits dynamic remote address", func(t *testing.T) {
		spec := &gpuv1.DCGMExporterSpec{HostNetwork: new(true), Args: []string{"-r", "$(NODE_NAME):5555"}}
		resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
		require.NoError(t, err)
		assert.Equal(t, spec.Args, resolved.Args)
		assert.True(t, resolved.Options.HostNetwork)

		spec.Env = []gpuv1.EnvVar{{Name: "REMOTE_FLAG", Value: "--remote-hostengine-info"}}
		spec.Args[0] = "$(REMOTE_FLAG)"
		resolved, err = ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"--remote-hostengine-info", "$(NODE_NAME):5555"}, resolved.Args)
	})
}

// TestExporterConfigManagedSourceSettings checks the DRA source and host engine overrides.
func TestExporterConfigManagedSourceSettings(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Config: configOptionsJSON(t, `
sources:
  dcgm: {hostengine: "  localhost:5555  "}
  dra: {mode: unsupported}
`),
	}
	resolved, err := ResolveExporterConfig(t.Context(), nil, "operator", currentExporterImage, spec, "local-dcgm:5555", true)
	require.NoError(t, err)
	config := parseConfig(t, resolved.ConfigYAML)
	sources := nestedMap(config, "sources")
	assert.Equal(t, "kubernetes", nestedMap(sources, "dra")["mode"])
	assert.Equal(t, "local-dcgm:5555", nestedMap(sources, "dcgm")["hostengine"])
	assert.Len(t, resolved.Warnings, 2)

	spec.Config = configOptionsJSON(t, `sources: {dcgm: {hostengine: "  dcgm.example:5555  "}}`)
	resolved, err = ResolveExporterConfig(t.Context(), nil, "operator", currentExporterImage, spec, "local-dcgm:5555", true)
	require.NoError(t, err)
	config = parseConfig(t, resolved.ConfigYAML)
	assert.Equal(t, "dcgm.example:5555", nestedMap(nestedMap(config, "sources"), "dcgm")["hostengine"])
}
