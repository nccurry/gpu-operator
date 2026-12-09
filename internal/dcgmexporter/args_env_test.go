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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestExporterOptionsAfterValues checks that earlier flags do not hide a managed listener override.
func TestExporterOptionsAfterValues(t *testing.T) {
	for name, tc := range map[string]struct {
		image string
		args  []string
	}{
		"4.10 dump count":      {currentExporterImage, []string{"--dump-max-files", "3"}},
		"4.10 dump interval":   {currentExporterImage, []string{"--dump-min-interval", "30s"}},
		"4.10 dump file size":  {currentExporterImage, []string{"--dump-max-file-bytes", "1000"}},
		"4.10 dump total size": {currentExporterImage, []string{"--dump-max-total-bytes", "2000"}},
		"4.10 MIG poll":        {currentExporterImage, []string{"--mig-change-poll-interval", "10s"}},
		"4.9 dump count":       {"dcgm-exporter:4.9.0", []string{"--dump-max-files", "3"}},
		"released switch":      {currentExporterImage, []string{"--debug"}},
		"future explicit value": {
			"dcgm-exporter:4.11.0", []string{"--future-option=enabled"},
		},
		"future explicit switch": {
			"dcgm-exporter:4.11.0", []string{"--future-switch=true"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{
				Args: append(slices.Clone(tc.args), "--address=:9500", "--log-format=json"),
			}

			resolved, err := ResolveExporterConfig(t.Context(), nil, "", tc.image, spec, "", false)
			require.NoError(t, err)

			assert.Equal(t, append(slices.Clone(tc.args), "--log-format=json"), resolved.Args)
			assert.Equal(t, []ConfigWarning{{Field: "--address", ManagedValue: ":9400"}}, resolved.Warnings)
		})
	}
}

// TestExporterOptionsKeepStringValuesAndTerminators checks tokens the exporter treats as data.
func TestExporterOptionsKeepStringValuesAndTerminators(t *testing.T) {
	for name, args := range map[string][]string{
		"explicit terminator":    {"--debug", "--", "--address=:9500"},
		"future option with '='": {"--future-switch=true", "--", "--address=:9500"},
		"option-looking value":   {"--dump-directory", "--address=:9500"},
		"value then terminator":  {"--dump-max-files", "3", "--", "--address=:9500"},
		"future separate value":  {"--future-option", "enabled", "--log-format=json"},
		"future bare switch":     {"--future-switch", "--log-format=json"},
		"future terminator":      {"--future-switch", "--", "data"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: args}

			resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
			require.NoError(t, err)

			assert.Equal(t, args, resolved.Args)
			assert.Empty(t, resolved.Warnings)
		})
	}
}

// TestExporterRejectsAmbiguousOptions checks that an unknown flag cannot hide a managed option.
func TestExporterRejectsAmbiguousOptions(t *testing.T) {
	for name, args := range map[string][]string{
		"managed flag could be a value": {"--future-option", "--address=:9500"},
		"value could end flag parsing":  {"--future-option", "enabled", "--address=:9500"},
		"delimiter could be a value":    {"--future-switch", "--", "--address=:9500"},
		"known flag could be a value":   {"--future-option", "--dump-directory", "--address=:9500"},
		"name needs Pod expansion":      {"--future-option", "--$(EXPORTER_OPTION)=value"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: args}

			_, err := ResolveExporterConfig(t.Context(), nil, "", "dcgm-exporter:4.11.0", spec, "", false)
			require.ErrorContains(t, err, "dcgmExporter.args[0] must use --flag=value")
		})
	}
}

// TestExporterRepairsBracketedIPv4 checks both managed listeners use bindable address forms.
func TestExporterRepairsBracketedIPv4(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		Args: []string{"--address=[0.0.0.0]:9400"},
		Config: configOptionsJSON(t, `
server:
  listen_health: "[0.0.0.0]:9401"
outputs:
  prometheus:
    listen: "[::]:9400"
`),
	}
	resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.NoError(t, err)
	assert.Empty(t, resolved.Args)
	config := parseConfig(t, resolved.ConfigYAML)
	assert.Equal(t, ":9401", nestedMap(config, "server")["listen_health"])
	assert.Equal(t, "[::]:9400", nestedMap(nestedMap(config, "outputs"), "prometheus")["listen"])
	assert.ElementsMatch(t, []ConfigWarning{
		{Field: "--address", ManagedValue: ":9400"},
		{Field: "dcgmExporter.config.server.listen_health", ManagedValue: ":9401"},
	}, resolved.Warnings)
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

// TestServiceAddressRequiresLiteralWildcardAndPort checks that unresolved addresses need expansion.
func TestServiceAddressRequiresLiteralWildcardAndPort(t *testing.T) {
	for _, address := range []string{"$(EXPORTER_LISTEN_ADDRESS)", "$(EXPORTER_HOST):9400"} {
		assert.False(t, serviceAddress(address), "serviceAddress must only validate literal listeners")
	}
	assert.True(t, serviceAddress(":9400"))
	assert.True(t, serviceAddress("[::]:9400"))
	assert.False(t, serviceAddress("[0.0.0.0]:9400"))
}
