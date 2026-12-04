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
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	metricsListenEnvName     = "DCGM_EXPORTER_LISTEN"
	metricsCollectorsEnvName = "DCGM_EXPORTER_COLLECTORS"
	configMapDataEnvName     = "DCGM_EXPORTER_CONFIGMAP_DATA"
	webConfigFileEnvName     = "DCGM_EXPORTER_WEB_CONFIG_FILE"
	hpcMappingEnvName        = "DCGM_HPC_JOB_MAPPING_DIR"
	enableDRAEnvName         = "KUBERNETES_ENABLE_DRA"
	kubernetesEnvName        = "DCGM_EXPORTER_KUBERNETES"
	containerLabelsEnvName   = "DCGM_EXPORTER_CONTAINER_LABELS"
)

var (
	kubeletVariable       = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_]*)\)`)
	remoteHostEngineFlags = []string{"--remote-hostengine-info", "-remote-hostengine-info", "--r", "-r"}
	collectorsFlags       = []string{"--collectors", "-collectors", "--f", "-f"}
	configMapDataFlags    = []string{"--configmap-data", "-configmap-data", "--m", "-m"}
	hpcMappingFlags       = []string{"--hpc-job-mapping-dir", "-hpc-job-mapping-dir"}
	enableDRAFlags        = []string{"--kubernetes-enable-dra", "-kubernetes-enable-dra"}
	kubernetesFlags       = []string{"--kubernetes", "-kubernetes", "--k", "-k"}
	containerLabelsFlags  = []string{"--container-labels", "-container-labels"}
	podUIDFlags           = []string{"--kubernetes-enable-pod-uid", "-kubernetes-enable-pod-uid"}
	podLabelsFlags        = []string{"--kubernetes-enable-pod-labels", "-kubernetes-enable-pod-labels"}
)

type protectedOption struct {
	envName      string
	flags        []string
	boolean      bool
	managedValue string
	accepts      func(string) bool
}

// protectOptions drops explicit options that can override deployment wiring after YAML loads.
func (r *ResolvedConfig) protectOptions(spec *gpuv1.DCGMExporterSpec, metricsPort int32) {
	collectorPath := r.Options.MetricsFilePath
	hpcMount := r.Options.HPCJobMappingDir
	options := []protectedOption{
		{ConfigFileEnvName, []string{"--config-file", "-config-file"}, false, ConfigFilePath, exactOption(ConfigFilePath)},
		listenerOption(metricsPort),
		{webConfigFileEnvName, []string{"--web-config-file", "-web-config-file"}, false, r.Options.WebConfigFilePath, exactOption(r.Options.WebConfigFilePath)},
		{"DCGM_EXPORTER_SYSTEMD_SOCKET", []string{"--web-systemd-socket", "-web-systemd-socket"}, true, "false", func(value string) bool {
			enabled, err := strconv.ParseBool(value)
			return err == nil && !enabled
		}},
		{"DCGM_POD_RESOURCES_KUBELET_SOCKET", []string{"--pod-resources-kubelet-socket", "-pod-resources-kubelet-socket"}, false, PodResourcesSocket, exactOption(PodResourcesSocket)},
		{metricsCollectorsEnvName, collectorsFlags, false, collectorPath, func(value string) bool {
			if r.Options.MetricsConfigName != "" {
				return value == collectorPath
			}
			return value != "" && value != oldMetricsFilePath
		}},
		{configMapDataEnvName, configMapDataFlags, false, collectorPath, func(value string) bool {
			return r.Options.MetricsConfigName == "" || !usesConfigMapData(value)
		}},
		{hpcMappingEnvName, hpcMappingFlags, false, hpcMount, func(value string) bool {
			return hpcMount == "" || value == "" || value == hpcMount
		}},
		{remoteHostEngineEnvName, remoteHostEngineFlags, false, r.Options.HostEngine, func(value string) bool {
			return strings.TrimSpace(value) != ""
		}},
	}

	r.filterOptions(spec, options)
	r.Env = slices.DeleteFunc(r.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == ConfigFileEnvName })
	if _, _, explicit := effectiveStringOption(r.Args, nil, "", collectorsFlags...); explicit {
		// The exporter otherwise treats the ConfigMap variable as a second metric source.
		r.Env = slices.DeleteFunc(r.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == configMapDataEnvName })
	}
}

// listenerOption keeps the Service on the same metrics port for both exporter versions.
func listenerOption(port int32) protectedOption {
	return protectedOption{
		envName:      metricsListenEnvName,
		flags:        []string{"--address", "-address", "--a", "-a"},
		managedValue: ":" + strconv.Itoa(int(port)),
		accepts:      func(value string) bool { return serviceAddress(value, port) },
	}
}

// filterOptions removes incompatible inputs without changing the other exporter options.
func (r *ResolvedConfig) filterOptions(spec *gpuv1.DCGMExporterSpec, options []protectedOption) {
	for _, variable := range spec.Env {
		index := slices.IndexFunc(options, func(option protectedOption) bool { return option.envName == variable.Name })
		if index >= 0 && !options[index].accepts(variable.Value) {
			r.Warnings = append(r.Warnings, ConfigWarning{Field: variable.Name, ManagedValue: options[index].managedValue})
			continue
		}
		r.Env = append(r.Env, variable)
	}

	for i := 0; i < len(spec.Args); i++ {
		start := i
		arg := spec.Args[i]
		if arg == "--" {
			r.Args = append(r.Args, spec.Args[i:]...)
			break
		}

		flag, value, hasValue := strings.Cut(arg, "=")
		index := slices.IndexFunc(options, func(option protectedOption) bool { return slices.Contains(option.flags, flag) })
		if index >= 0 {
			option := options[index]
			if !hasValue {
				switch {
				case option.boolean:
					value = "true"
				case i+1 < len(spec.Args):
					i++
					value = spec.Args[i]
				}
			}
			checkedValue := value
			if option.envName == metricsListenEnvName {
				checkedValue = expandLiteralEnv(value, r.Env)
			}
			if !option.accepts(checkedValue) {
				r.Warnings = append(r.Warnings, ConfigWarning{Field: flag, ManagedValue: option.managedValue})
				continue
			}
		}
		r.Args = append(r.Args, spec.Args[start:i+1]...)
	}
}

// expandLiteralEnv checks Kubelet substitutions for the metrics listener against known literals.
func expandLiteralEnv(value string, env []gpuv1.EnvVar) string {
	if strings.Contains(value, "$$") {
		return value
	}

	return kubeletVariable.ReplaceAllStringFunc(value, func(reference string) string {
		name := reference[2 : len(reference)-1]
		for _, variable := range slices.Backward(env) {
			if variable.Name == name {
				if !strings.Contains(variable.Value, "$") {
					return variable.Value
				}
				break
			}
		}
		return reference
	})
}

// exactOption compares an env or flag value with a managed setting.
func exactOption(want string) func(string) bool {
	return func(value string) bool { return value == want }
}

// usesConfigMapData checks the exporter's legacy unset values.
func usesConfigMapData(value string) bool {
	return value != "" && value != "none"
}

// effectiveStringOption reads an exporter setting from the environment and then applies matching
// flags.
func effectiveStringOption(args []string, env []gpuv1.EnvVar, envName string, flags ...string) (string, string, bool) {
	value, source, explicit := "", "", false
	for _, variable := range env {
		if variable.Name == envName {
			value, source, explicit = variable.Value, variable.Name, true
		}
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		for _, flag := range flags {
			if arg == flag {
				value, source, explicit = "", arg, true
				if i+1 < len(args) && args[i+1] != "--" {
					i++
					value = args[i]
				}
				break
			}
			if strings.HasPrefix(arg, flag+"=") {
				_, value, _ = strings.Cut(arg, "=")
				source, explicit = arg, true
				break
			}
		}
	}

	return value, source, explicit
}

// effectiveBoolOption reads the pod metadata setting the exporter will use after applying flags
// and environment variables.
func effectiveBoolOption(defaultValue bool, args []string, env []gpuv1.EnvVar, envName string, flags ...string) bool {
	value := defaultValue
	for _, variable := range env {
		if variable.Name == envName {
			if parsed, err := strconv.ParseBool(variable.Value); err == nil {
				value = parsed
			}
		}
	}

	for _, arg := range args {
		if arg == "--" {
			break
		}
		for _, flag := range flags {
			if arg == flag {
				value = true
				break
			}
			if raw, ok := strings.CutPrefix(arg, flag+"="); ok {
				if parsed, err := strconv.ParseBool(raw); err == nil {
					value = parsed
				}
				break
			}
		}
	}

	return value
}

// serviceAddress checks that Prometheus can reach the exporter through the metrics Service.
func serviceAddress(address string, metricsPort int32) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 || portNumber != int(metricsPort) {
		return false
	}
	return wildcardHost(host)
}

// wildcardHost reports whether an address listens on all network interfaces.
func wildcardHost(host string) bool {
	return host == "" || net.ParseIP(host).IsUnspecified()
}
