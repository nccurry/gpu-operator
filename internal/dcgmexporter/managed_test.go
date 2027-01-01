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
	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

var (
	hpcEnabled = &gpuv1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)}
	webConfig  = &gpuv1.DCGMExporterWebConfig{Name: "exporter-tls", Key: "web.yaml"}
)

func TestDropManagedEnv(t *testing.T) {
	env := []gpuv1.EnvVar{
		{Name: "DCGM_EXPORTER_LISTEN", Value: ":9600"},
		{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
		{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom.yaml"},
		{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/custom/hpc"},
		{Name: "DCGM_EXPORTER_WEB_CONFIG_FILE", Value: "/custom-web.yaml"},
	}
	tests := map[string]struct {
		legacy      bool
		hpc         *gpuv1.DCGMExporterHPCJobMappingConfig
		webConfig   *gpuv1.DCGMExporterWebConfig
		wantDropped []string
	}{
		"before 4.10 with webConfig": {
			legacy: true, webConfig: webConfig, wantDropped: []string{"DCGM_EXPORTER_LISTEN"},
		},
		"4.10 with webConfig": {
			webConfig:   webConfig,
			wantDropped: []string{"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_CONFIG_FILE", "DCGM_EXPORTER_WEB_CONFIG_FILE"},
		},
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
			spec := &gpuv1.DCGMExporterSpec{Env: env, HPCJobMapping: test.hpc, WebConfig: test.webConfig}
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
		legacy    bool
		hpc       *gpuv1.DCGMExporterHPCJobMappingConfig
		webConfig bool
		args      []string
		env       []gpuv1.EnvVar
		wantErr   string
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
		"expanded web config flag": {
			webConfig: true, env: []gpuv1.EnvVar{{Name: "WEB_ARG", Value: "--web-config-file=/other.yaml"}},
			args: []string{"$(WEB_ARG)"}, wantErr: `arg "--web-config-file"`,
		},
		"web config file with webConfig": {
			webConfig: true, args: []string{"--web-config-file", "/web.yaml"}, wantErr: `arg "--web-config-file"`,
		},
		"web config file with webConfig before 4.10": {
			legacy: true, webConfig: true, args: []string{"--web-config-file", "/web.yaml"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &gpuv1.DCGMExporterSpec{Args: test.args, Env: test.env, HPCJobMapping: test.hpc}
			if test.webConfig {
				spec.WebConfig = webConfig
			}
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

// TestManagedYAMLKeys tries to change every managed key with user YAML and checks that the
// Operator's value comes back.
func TestManagedYAMLKeys(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{HPCJobMapping: hpcEnabled, WebConfig: &gpuv1.DCGMExporterWebConfig{Name: "web", Key: "web.yaml"}}
	data, err := RenderConfig(spec, Options{})
	require.NoError(t, err)
	var want map[string]any
	require.NoError(t, yaml.Unmarshal(data, &want))

	overlay := map[string]any{}
	paths := 0
	for _, s := range managedFor(spec, false) {
		if s.yamlPath == nil {
			continue
		}
		require.NotNil(t, lookup(want, s.yamlPath...), "the generated config has no %v", s.yamlPath)
		setPath(overlay, s.yamlPath, "changed")
		paths++
	}
	require.Equal(t, 6, paths, "every managed key with a YAML path is tried")
	userYAML, err := yaml.Marshal(overlay)
	require.NoError(t, err)
	spec.ExporterConfig = exporterConfig(t, string(userYAML))

	data, err = RenderConfig(spec, Options{})
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, yaml.Unmarshal(data, &got))
	require.Equal(t, want, got)
}

func TestServiceMonitorBasicAuthRequiresHTTPS(t *testing.T) {
	monitor := &gpuv1.DCGMExporterServiceMonitorConfig{
		ServiceMonitorConfig: gpuv1.ServiceMonitorConfig{Enabled: new(true)},
		BasicAuth: &promv1.BasicAuth{
			Username: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "login"}, Key: "user"},
			Password: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "login"}, Key: "pass"},
		},
	}
	spec := &gpuv1.DCGMExporterSpec{ServiceMonitor: monitor}
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "requires HTTPS")
	monitor.Scheme = new(promv1.SchemeHTTP)
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "requires HTTPS")
	monitor.Scheme = new(promv1.SchemeHTTPS)
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
	monitor.Scheme = new(promv1.Scheme("https"))
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))

	for _, field := range []string{"username", "password"} {
		for _, part := range []string{"name", "key"} {
			t.Run(field+"."+part, func(t *testing.T) {
				invalid := spec.DeepCopy()
				auth := invalid.ServiceMonitor.BasicAuth
				ref := &auth.Username
				if field == "password" {
					ref = &auth.Password
				}
				if part == "name" {
					ref.Name = ""
				} else {
					ref.Key = ""
				}
				require.ErrorContains(t, Resolve(invalid, Options{}).CheckManaged(invalid, false), "basicAuth."+field+"."+part)
			})
		}
	}
}

func TestWebConfigRequiresExplicitMonitorScheme(t *testing.T) {
	monitor := &gpuv1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: gpuv1.ServiceMonitorConfig{Enabled: new(true)}}
	spec := &gpuv1.DCGMExporterSpec{ServiceMonitor: monitor}
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
	spec.WebConfig = webConfig
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "serviceMonitor.scheme")
	monitor.Scheme = new(promv1.SchemeHTTP)
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
	monitor.Scheme = new(promv1.SchemeHTTPS)
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
	monitor.Scheme = nil
	monitor.Enabled = new(false)
	monitor.BasicAuth = &promv1.BasicAuth{}
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
}

// TestScrapeCredentialsStayOffExporter checks the Secret boundaries for both CRDs.
func TestScrapeCredentialsStayOffExporter(t *testing.T) {
	ref := func(name, key string) corev1.SecretKeySelector {
		return corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}
	}
	key := ref("prometheus", "tls.key")
	cert := ref("prometheus", "tls.crt")
	monitor := &gpuv1.DCGMExporterServiceMonitorConfig{
		ServiceMonitorConfig: gpuv1.ServiceMonitorConfig{Enabled: new(true)},
		Scheme:               new(promv1.SchemeHTTPS),
		BasicAuth:            &promv1.BasicAuth{Username: ref("prometheus", "user"), Password: ref("prometheus", "password")},
		TLSConfig:            &promv1.SafeTLSConfig{KeySecret: &key, Cert: promv1.SecretOrConfigMap{Secret: &cert}},
	}
	spec := &gpuv1.DCGMExporterSpec{WebConfig: webConfig, ServiceMonitor: monitor}
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))

	monitor.BasicAuth.Password.Name = webConfig.Name
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "basicAuth.password must use a separate Secret")
	monitor.BasicAuth.Password.Name = "prometheus"
	key.Name = webConfig.Name
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "tlsConfig.keySecret must use a separate Secret")
	monitor.BasicAuth = nil
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "tlsConfig.keySecret must use a separate Secret")
	monitor.Enabled = new(false)
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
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

func TestScrapeClientCertificate(t *testing.T) {
	key := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "client"}, Key: "tls.key"}
	cert := promv1.SecretOrConfigMap{Secret: &corev1.SecretKeySelector{LocalObjectReference: key.LocalObjectReference, Key: "tls.crt"}}
	tls := &promv1.SafeTLSConfig{KeySecret: key}
	monitor := &gpuv1.DCGMExporterServiceMonitorConfig{
		ServiceMonitorConfig: gpuv1.ServiceMonitorConfig{Enabled: new(true)},
		Scheme:               new(promv1.SchemeHTTPS), TLSConfig: tls,
	}
	spec := &gpuv1.DCGMExporterSpec{ServiceMonitor: monitor}
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "without client cert")
	tls.Cert, tls.KeySecret = cert, nil
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "without client key")
	tls.KeySecret = key
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))

	monitor.Scheme = new(promv1.SchemeHTTP)
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "requires HTTPS")
	monitor.Scheme = nil
	require.ErrorContains(t, Resolve(spec, Options{}).CheckManaged(spec, false), "requires HTTPS")
	monitor.Enabled = new(false)
	require.NoError(t, Resolve(spec, Options{}).CheckManaged(spec, false))
}
