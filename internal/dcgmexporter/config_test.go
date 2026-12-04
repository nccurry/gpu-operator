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
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// renderConfigFixture renders the base config for focused default tests.
func renderConfigFixture(options ConfigOptions) ([]byte, error) {
	config, err := baseConfig(options)
	if err != nil {
		return nil, err
	}
	return marshalConfig(config)
}

// TestRenderConfigDefaults checks the settings written for an exporter with no user overrides.
func TestRenderConfigDefaults(t *testing.T) {
	configYAML, err := renderConfigFixture(ConfigOptionsFromSpec(&gpuv1.DCGMExporterSpec{}, "", false, false))
	require.NoError(t, err)

	config := parseConfig(t, configYAML)
	assert.Equal(t, float64(2), config["version"])
	assert.NotContains(t, config["sources"], "dcgm", "embedded mode does not need an explicit DCGM source")

	metrics := firstMetric(t, config)
	assert.Equal(t, DefaultMetricsFilePath, metrics["file"])
	assert.Equal(t, "30s", metrics["every"])
	enrichment := metrics["enrichment"].(map[string]any)
	assert.Equal(t, "auto", enrichment["kubernetes"])
	assert.Equal(t, false, enrichment["container"])
	assert.Equal(t, false, enrichment["dra"])
	assert.Equal(t, false, enrichment["hpc_jobs"])

	outputs := config["outputs"].(map[string]any)
	prometheus := outputs["prometheus"].(map[string]any)
	assert.Equal(t, metricsType, prometheus["type"])
	assert.Equal(t, metricsSchema, prometheus["schema"])
	assert.Equal(t, defaultPortAddress(t, "", MetricsPortName), prometheus["listen"])
	assert.Equal(t, defaultPortAddress(t, "", HealthPortName), config["server"].(map[string]any)["listen_health"])
}

// TestRenderConfigUsesOperatorInputs checks that the generated file includes the settings
// selected by the Operator.
func TestRenderConfigUsesOperatorInputs(t *testing.T) {
	configYAML, err := renderConfigFixture(ConfigOptions{
		MetricsFilePath:  CustomMetricsFilePath,
		HostEngine:       "nvidia-dcgm:5555",
		HostNetwork:      true,
		PodUID:           true,
		PodLabels:        true,
		DRA:              true,
		HPCJobMappingDir: "/var/lib/jobs",
	})
	require.NoError(t, err)

	config := parseConfig(t, configYAML)
	metrics := firstMetric(t, config)
	assert.Equal(t, CustomMetricsFilePath, metrics["file"])
	enrichment := metrics["enrichment"].(map[string]any)
	assert.Equal(t, "auto", enrichment["dra"])
	assert.Equal(t, "auto", enrichment["hpc_jobs"])

	sources := config["sources"].(map[string]any)
	assert.Equal(t, "nvidia-dcgm:5555", sources["dcgm"].(map[string]any)["hostengine"])
	assert.Equal(t, map[string]any{"mode": "kubernetes"}, sources["dra"])
	assert.Equal(t, map[string]any{"mapping_dir": "/var/lib/jobs"}, sources["hpc_jobs"])
	kubernetes := sources["kubernetes"].(map[string]any)
	assert.Equal(t, true, kubernetes["pod_uid"])
	assert.Equal(t, map[string]any{"enabled": true, "allow": []any{".*"}}, kubernetes["pod_labels"])
	assert.Equal(t, defaultPortAddress(t, "127.0.0.1", HealthPortName), config["server"].(map[string]any)["listen_health"])
}

// TestRenderConfigUsesWebConfigSecretPath checks that generated config points to the selected web
// policy file.
func TestRenderConfigUsesWebConfigSecretPath(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{WebConfig: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "web-config"},
		Key:                  "web.yaml",
	}}
	options := ConfigOptionsFromSpec(spec, "", false, false)
	configYAML, err := renderConfigFixture(options)
	require.NoError(t, err)

	config := parseConfig(t, configYAML)
	server := config["server"].(map[string]any)
	assert.Equal(t, WebConfigFilePathForKey("web.yaml"), server["web_config_file"])
}

// TestPodMetadataOptionsUseExporterPrecedence checks which setting controls pod metadata
// permissions when inputs conflict.
func TestPodMetadataOptionsUseExporterPrecedence(t *testing.T) {
	for _, test := range []struct {
		name      string
		spec      gpuv1.DCGMExporterSpec
		wantUID   bool
		wantLabel bool
	}{
		{
			name:      "typed fields",
			spec:      gpuv1.DCGMExporterSpec{EnablePodUID: new(true), EnablePodLabels: new(true)},
			wantUID:   true,
			wantLabel: true,
		},
		{
			name: "argument false overrides typed true",
			spec: gpuv1.DCGMExporterSpec{
				EnablePodLabels: new(true),
				Args:            []string{"--kubernetes-enable-pod-labels=false"},
			},
		},
		{
			name: "argument true overrides environment false",
			spec: gpuv1.DCGMExporterSpec{
				Env:  []gpuv1.EnvVar{{Name: podUIDEnvName, Value: "false"}},
				Args: []string{"--kubernetes-enable-pod-uid"},
			},
			wantUID: true,
		},
		{
			name: "environment false overrides typed true",
			spec: gpuv1.DCGMExporterSpec{
				EnablePodUID: new(true),
				Env:          []gpuv1.EnvVar{{Name: podUIDEnvName, Value: "false"}},
			},
		},
		{
			name: "environment one enables labels",
			spec: gpuv1.DCGMExporterSpec{
				Env: []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "1"}},
			},
			wantLabel: true,
		},
		{
			name: "argument one enables labels",
			spec: gpuv1.DCGMExporterSpec{
				Args: []string{"--kubernetes-enable-pod-labels=1"},
			},
			wantLabel: true,
		},
		{
			name: "argument zero overrides environment true",
			spec: gpuv1.DCGMExporterSpec{
				Env:  []gpuv1.EnvVar{{Name: podLabelsEnvName, Value: "true"}},
				Args: []string{"-kubernetes-enable-pod-labels=0"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", "dcgm-exporter:4.9.0", &test.spec, "", false)
			require.NoError(t, err)
			assert.Equal(t, test.wantUID, resolved.Options.PodUID)
			assert.Equal(t, test.wantLabel, resolved.Options.PodLabels)
			assert.Equal(t, test.wantUID || test.wantLabel, resolved.ReadPods)
		})
	}
}

// TestEffectiveStringOptionAliasesAndPrecedence checks that the final exporter flag takes
// precedence over its environment variable.
func TestEffectiveStringOptionAliasesAndPrecedence(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		env     []gpuv1.EnvVar
		flags   []string
		envName string
		want    string
		set     bool
	}{
		{
			name:    "remote shorthand equals",
			args:    []string{"-r=localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
			want:    "localhost:5555",
			set:     true,
		},
		{
			name:    "remote long single dash",
			args:    []string{"-remote-hostengine-info", "localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
			want:    "localhost:5555",
			set:     true,
		},
		{
			name:    "argument overrides environment",
			args:    []string{"-a", ":9400"},
			env:     []gpuv1.EnvVar{{Name: metricsListenEnvName, Value: "0.0.0.0:9400"}},
			envName: metricsListenEnvName,
			flags:   []string{"--address", "-a"},
			want:    ":9400",
			set:     true,
		},
		{
			name:    "collectors shorthand equals",
			args:    []string{"-f=" + DefaultMetricsFilePath},
			envName: metricsCollectorsEnvName,
			flags:   []string{"--collectors", "-f"},
			want:    DefaultMetricsFilePath,
			set:     true,
		},
		{
			name:    "stop at delimiter",
			args:    []string{"--", "-r", "localhost:5555"},
			envName: remoteHostEngineEnvName,
			flags:   []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: test.args, Env: test.env}
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
			require.NoError(t, err)
			got, set := effectiveStringOption(resolved.effectiveArgs, resolved.effectiveEnv, test.envName, test.flags...)
			assert.Equal(t, test.set, set)
			if test.set {
				assert.Equal(t, test.want, got)
			}
		})
	}
}

// TestValidateConfigAnnotationSize checks that large generated files are rejected before
// Kubernetes rejects the Pod.
func TestValidateConfigAnnotationSize(t *testing.T) {
	maxConfigBytes := apivalidation.TotalAnnotationSizeLimitB - len(ConfigAnnotation)
	config := []byte(strings.Repeat("x", maxConfigBytes))
	require.NoError(t, ValidateConfigAnnotation(config, nil))

	tooLarge := append([]byte("config-marker"), []byte(strings.Repeat("x", maxConfigBytes-len("config-marker")+1))...)
	err := ValidateConfigAnnotation(tooLarge, map[string]string{"team": "gpu"})
	require.ErrorContains(t, err, "reduce exporter settings or other Pod annotations")
	assert.NotContains(t, err.Error(), "config-marker", "errors must not include generated config contents")
}

// TestValidateConfigAnnotationReservesItsKey checks that users cannot replace the annotation used
// for the exporter file.
func TestValidateConfigAnnotationReservesItsKey(t *testing.T) {
	err := ValidateConfigAnnotation([]byte("version: 2\n"), map[string]string{ConfigAnnotation: "user-value"})
	require.ErrorContains(t, err, "reserved")
	assert.NotContains(t, err.Error(), "user-value")
}

func TestServiceAddressRequiresLiteralWildcardAndPort(t *testing.T) {
	metricsPort, err := DefaultMetricsPort()
	require.NoError(t, err)
	for _, address := range []string{"$(EXPORTER_LISTEN_ADDRESS)", fmt.Sprintf("$(EXPORTER_HOST):%d", metricsPort)} {
		assert.False(t, serviceAddress(address, metricsPort), "serviceAddress must only validate literal listeners")
	}
	assert.True(t, serviceAddress(fmt.Sprintf(":%d", metricsPort), metricsPort))
}

// TestServiceAddressUsesConfiguredPort checks that validation uses the metrics port from the
// chart.
func TestServiceAddressUsesConfiguredPort(t *testing.T) {
	const configuredPort = 12345

	assert.True(t, serviceAddress(":12345", configuredPort))
	assert.True(t, serviceAddress("0.0.0.0:12345", configuredPort))
	assert.True(t, serviceAddress("[::]:12345", configuredPort))
	assert.False(t, serviceAddress("[0.0.0.0]:12345", configuredPort))
	assert.False(t, serviceAddress("[]:12345", configuredPort))
	assert.False(t, serviceAddress(":9400", configuredPort))
	assert.False(t, serviceAddress("$(EXPORTER_PORT)", configuredPort))
}

// defaultPortAddress builds a test address using the same named port as the exporter chart.
func defaultPortAddress(t *testing.T, host, name string) string {
	t.Helper()
	defaults, err := DefaultDeploymentDefaults()
	require.NoError(t, err)
	port, err := defaults.Port(name)
	require.NoError(t, err)
	return net.JoinHostPort(host, fmt.Sprintf("%d", port))
}

// parseConfig reads the generated YAML so tests can check its individual settings.
func parseConfig(t *testing.T, content []byte) map[string]any {
	t.Helper()
	var config map[string]any
	require.NoError(t, yaml.Unmarshal(content, &config))
	return config
}

// firstMetric returns the rendered metrics entry so tests can check which collector is used.
func firstMetric(t *testing.T, config map[string]any) map[string]any {
	t.Helper()
	metrics, ok := config["metrics"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, metrics)
	return metrics[0].(map[string]any)
}
