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
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

var hpcEnabled = &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)}

func TestDropManagedEnv(t *testing.T) {
	env := []gpuv1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
		{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
		{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom.yaml"},
		{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/custom/hpc"},
	}
	tests := map[string]struct {
		legacy      bool
		hpc         *gpuv1.DCGMExporterHPCJobMappingConfig
		wantDropped []string
	}{
		"before 4.10": {
			legacy: true, wantDropped: []string{"DCGM_EXPORTER_LISTEN"},
		},
		"before 4.10 with HPC job mapping": {
			legacy: true, hpc: hpcEnabled, wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_HPC_JOB_MAPPING_DIR"},
		},
		"4.10": {
			wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_CONFIG_FILE"},
		},
		"4.10 with HPC job mapping": {
			hpc:         hpcEnabled,
			wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_CONFIG_FILE", "DCGM_HPC_JOB_MAPPING_DIR"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Env: env, HPCJobMapping: test.hpc}
			kept, dropped := dropManagedEnv(spec, test.legacy)
			require.Equal(t, test.wantDropped, dropped)
			for _, e := range env {
				require.Equal(t, !slices.Contains(test.wantDropped, e.Name), slices.Contains(names(kept), e.Name), e.Name)
			}
			require.Len(t, spec.Env, len(env), "the spec must not change")
		})
	}
}

func TestCheckManaged(t *testing.T) {
	tests := map[string]struct {
		legacy  bool
		hpc     *gpuv1.DCGMExporterHPCJobMappingConfig
		args    []string
		env     []gpuv1.EnvVar
		wantErr string
	}{
		"no args":            {},
		"other flags":        {args: []string{"-f", "/etc/custom.csv", "--collect-interval=10000"}},
		"address value only": {args: []string{"--web-config-file", "address"}},
		"long address":       {args: []string{"--address", ":9600"}, wantErr: `arg "--address"`},
		"expanded address": {
			env:  []gpuv1.EnvVar{{Name: "ADDRESS", Value: "--address=:9500"}},
			args: []string{"$(ADDRESS)"}, wantErr: `arg "--address"`,
		},
		"expanded config file flag": {
			env:  []gpuv1.EnvVar{{Name: "FLAG", Value: "config-file"}},
			args: []string{"--$(FLAG)", "/other.yaml"}, wantErr: `arg "--config-file"`,
		},
		"expanded HPC directory": {
			hpc: hpcEnabled, legacy: true,
			env:  []gpuv1.EnvVar{{Name: "HPC", Value: "--hpc-job-mapping-dir=/other"}},
			args: []string{"$(HPC)"}, wantErr: `arg "--hpc-job-mapping-dir"`,
		},
		"escaped argument stays literal": {
			env:  []gpuv1.EnvVar{{Name: "ADDRESS", Value: "--address=:9500"}},
			args: []string{"$$(ADDRESS)"},
		},
		"arguments after the terminator are positional": {args: []string{"--", "--address=:9500"}},
		"positional argument stops flag parsing":        {args: []string{"--debug", "true", "--address=:9500"}},
		"separate value before a managed flag":          {args: []string{"--collect-interval", "1000", "--address=:9500"}, wantErr: `arg "--address"`},
		"long address equals": {
			args: []string{"--address=:9600"}, wantErr: `arg "--address"`,
		},
		"single dash address": {args: []string{"-address=:9600"}, wantErr: `arg "-address"`},
		"short address":       {args: []string{"-a", ":9600"}, wantErr: `arg "-a"`},
		"short address equals": {
			args: []string{"-a=:9600"}, wantErr: `arg "-a"`,
		},
		"double dash short address": {args: []string{"--a", ":9600"}, wantErr: `arg "--a"`},
		"address before 4.10": {
			legacy: true, args: []string{"--address", ":9600"}, wantErr: `arg "--address"`,
		},
		"config file":        {args: []string{"--config-file", "/custom.yaml"}, wantErr: `arg "--config-file"`},
		"config file equals": {args: []string{"-config-file=/custom.yaml"}, wantErr: `arg "-config-file"`},
		"config file before 4.10": {
			legacy: true, args: []string{"--config-file", "/custom.yaml"},
		},
		"config file env": {
			env:     []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom.yaml"}},
			wantErr: "env var DCGM_EXPORTER_CONFIG_FILE",
		},
		"config file env before 4.10": {
			legacy: true, env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom.yaml"}},
		},
		// Dropped instead of refused, so values written for older Operators keep working.
		"listen env": {env: []gpuv1.EnvVar{{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"}}},
		"HPC directory with HPC job mapping": {
			hpc: hpcEnabled, args: []string{"--hpc-job-mapping-dir=/custom/hpc"}, wantErr: `arg "--hpc-job-mapping-dir"`,
		},
		"HPC directory with HPC job mapping before 4.10": {
			legacy: true, hpc: hpcEnabled, args: []string{"--hpc-job-mapping-dir", "/custom/hpc"}, wantErr: `arg "--hpc-job-mapping-dir"`,
		},
		"HPC directory without HPC job mapping": {
			args: []string{"--hpc-job-mapping-dir", "/custom/hpc"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: test.args, Env: test.env, HPCJobMapping: test.hpc}
			err := Resolve(spec, Options{}).CheckManaged(spec, test.legacy)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "remove the dcgm-exporter "+test.wantErr)
		})
	}
}

func names(env []gpuv1.EnvVar) []string {
	var names []string
	for _, e := range env {
		names = append(names, e.Name)
	}
	return names
}

func TestManagedDiagnosticsHideValues(t *testing.T) {
	var logs []string
	logger := funcr.New(func(_, line string) { logs = append(logs, line) }, funcr.Options{})
	spec := &gpuv1.DCGMExporterSpec{Env: []gpuv1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: "private-address"},
		{Name: "DCGM_EXPORTER_LISTEN", Value: "another-private-address"},
	}}
	Settings{}.ContainerEnv(spec, false, logger)
	require.Len(t, logs, 1)
	require.Equal(t, 1, strings.Count(logs[0], "DCGM_EXPORTER_LISTEN"))
	require.Contains(t, logs[0], "spec.dcgmExporter.env")
	require.NotContains(t, logs[0], "private-address")

	spec.Args = []string{"--config-file=/private/path"}
	err := Resolve(spec, Options{}).CheckManaged(spec, false)
	require.ErrorContains(t, err, "--config-file")
	require.NotContains(t, err.Error(), "/private/path")
}
