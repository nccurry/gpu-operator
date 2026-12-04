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

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestExporterOptionExpansionLimits covers per-value and total bounds before either workload resolves.
func TestExporterOptionExpansionLimits(t *testing.T) {
	base := strings.Repeat("x", maxOptionBytes/2+1)
	repeated := make([]string, maxOptionWork/len(base)+1)
	for i := range repeated {
		repeated[i] = "$(BASE)"
	}

	for _, image := range []string{currentExporterImage, "dcgm-exporter:4.9.0"} {
		t.Run(image, func(t *testing.T) {
			for name, tc := range map[string]struct {
				args []string
				env  []gpuv1.EnvVar
				err  error
			}{
				"oversized environment expansion": {
					env: []gpuv1.EnvVar{{Name: "BASE", Value: base}, {Name: "LARGE", Value: "$(BASE)$(BASE)"}},
					err: errOptionSize,
				},
				"oversized option value": {
					args: []string{"--dump-directory", "$(BASE)$(BASE)"},
					env:  []gpuv1.EnvVar{{Name: "BASE", Value: base}},
					err:  errOptionSize,
				},
				"work after explicit terminator": {
					args: append([]string{"--"}, repeated...),
					env:  []gpuv1.EnvVar{{Name: "BASE", Value: base}},
					err:  errOptionWork,
				},
			} {
				t.Run(name, func(t *testing.T) {
					spec := &gpuv1.DCGMExporterSpec{Args: tc.args, Env: tc.env}
					resolved, err := ResolveExporterConfig(t.Context(), nil, "", image, spec, "", false)
					require.ErrorIs(t, err, tc.err)
					assert.Empty(t, resolved)
				})
			}
		})
	}

	expansion := optionExpansion{env: map[string]expandedValue{"BASE": {value: base, known: true}}}
	atLimit, err := expansion.expand("$(BASE)" + strings.Repeat("x", maxOptionBytes-len(base)))
	require.NoError(t, err)
	assert.Len(t, atLimit.value, maxOptionBytes)

	incomplete := strings.Repeat("$(", maxOptionBytes/2)
	unchanged, err := expansion.expand(incomplete)
	require.NoError(t, err)
	assert.Equal(t, expandedValue{value: incomplete, known: true}, unchanged)
}

// TestExporterOptionsAfterSeparateValues checks the managed listener after released and future options.
func TestExporterOptionsAfterSeparateValues(t *testing.T) {
	for name, tc := range map[string]struct {
		image  string
		option string
		value  string
	}{
		"4.10 dump count":          {currentExporterImage, "--dump-max-files", "3"},
		"4.10 dump interval":       {currentExporterImage, "--dump-min-interval", "30s"},
		"4.10 dump file size":      {currentExporterImage, "--dump-max-file-bytes", "1000"},
		"4.10 dump total size":     {currentExporterImage, "--dump-max-total-bytes", "2000"},
		"4.10 MIG poll":            {currentExporterImage, "--mig-change-poll-interval", "10s"},
		"4.9 dump count":           {"dcgm-exporter:4.9.0", "--dump-max-files", "3"},
		"future value-taking flag": {"dcgm-exporter:4.11.0", "--future-option", "enabled"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: []string{tc.option, tc.value, "--address=:9500", "--log-format=json"}}
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", tc.image, spec, "", false)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.option, tc.value, "--log-format=json"}, resolved.Args)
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
	} {
		t.Run(name, func(t *testing.T) {
			resolved, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, &gpuv1.DCGMExporterSpec{Args: args}, "", false)
			require.NoError(t, err)
			assert.Equal(t, args, resolved.Args)
			assert.Empty(t, resolved.Warnings)
		})
	}

	spec := &gpuv1.DCGMExporterSpec{Args: []string{"--future-switch", "--", "--address=:9500"}}
	_, err := ResolveExporterConfig(t.Context(), nil, "", currentExporterImage, spec, "", false)
	require.ErrorContains(t, err, "must use '=' to specify an unrecognized option immediately before '--'")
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
