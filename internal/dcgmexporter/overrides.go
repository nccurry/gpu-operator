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
		{enableDRAEnvName, enableDRAFlags, true, "workload default", nil},
		{kubernetesEnvName, kubernetesFlags, true, "workload default", nil},
		{containerLabelsEnvName, containerLabelsFlags, true, "false", nil},
	}

	r.filterOptions(spec, append(options, r.sharedOptions()...))
	if _, explicit := effectiveStringOption(r.effectiveArgs, nil, "", collectorsFlags...); explicit {
		// The exporter otherwise treats the ConfigMap variable as a second metric source.
		r.Env = slices.DeleteFunc(r.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == configMapDataEnvName })
		r.effectiveEnv = slices.DeleteFunc(r.effectiveEnv, func(variable gpuv1.EnvVar) bool { return variable.Name == configMapDataEnvName })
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

// sharedOptions includes values used for workload decisions on either exporter release path.
func (r *ResolvedConfig) sharedOptions() []protectedOption {
	return []protectedOption{
		{podUIDEnvName, podUIDFlags, true, "workload default", nil},
		{podLabelsEnvName, podLabelsFlags, true, "workload default", nil},
		{remoteHostEngineEnvName, remoteHostEngineFlags, false, r.Options.HostEngine, func(value string) bool {
			return strings.TrimSpace(value) != ""
		}},
	}
}

// filterOptions evaluates known settings with the same literal expansions used at runtime.
func (r *ResolvedConfig) filterOptions(spec *gpuv1.DCGMExporterSpec, options []protectedOption) {
	env := make(map[string]expandedValue, len(spec.Env))
	for _, variable := range spec.Env {
		expanded := expandOption(variable.Value, env)
		index := slices.IndexFunc(options, func(option protectedOption) bool { return option.envName == variable.Name })
		if index >= 0 {
			option := options[index]
			if !r.keepOption(option, variable.Name, expanded) {
				continue
			}

			r.effectiveEnv = append(r.effectiveEnv, gpuv1.EnvVar{Name: variable.Name, Value: expanded.value})
			if expanded.known && expanded.value != variable.Value {
				variable.Value = literalOption(expanded.value)
			}
		}

		r.Env = append(r.Env, variable)
		env[variable.Name] = expanded
	}

	for i := 0; i < len(spec.Args); i++ {
		raw := spec.Args[i]
		token := expandOption(raw, env)
		if token.known && (token.value == "--" || token.value == "-" || !strings.HasPrefix(token.value, "-")) {
			r.Args = append(r.Args, literalOption(token.value))
			r.Args = append(r.Args, spec.Args[i+1:]...)
			break
		}

		rawFlag, rawValue, rawHasValue := strings.Cut(raw, "=")
		flag, value, hasValue := strings.Cut(token.value, "=")
		flagKnown := expandOption(rawFlag, env).known
		if !token.known && !flagKnown {
			r.Warnings = append(r.Warnings, ConfigWarning{Field: "dcgmExporter.args", ManagedValue: "literal option name"})
			continue
		}

		index := slices.IndexFunc(options, func(option protectedOption) bool { return slices.Contains(option.flags, flag) })
		if index < 0 {
			if rawFlag != flag {
				if token.known {
					raw = literalOption(token.value)
				} else if rawHasValue {
					raw = literalOption(flag) + "=" + rawValue
				}
			}
			r.Args = append(r.Args, raw)
			// Keep the next token as data when a released flag consumes a value.
			if !hasValue && i+1 < len(spec.Args) && unprotectedOptionTakesValue(flag) {
				i++
				r.Args = append(r.Args, spec.Args[i])
			}
			continue
		}

		option := options[index]
		input := expandedValue{value: value, known: token.known}
		separate := !hasValue && !option.boolean && i+1 < len(spec.Args)
		switch {
		case separate:
			i++
			input = expandOption(spec.Args[i], env)
		case !hasValue && option.boolean:
			input.value = "true"
		}
		if !r.keepOption(option, flag, input) {
			continue
		}

		r.effectiveArgs = append(r.effectiveArgs, flag+"="+input.value)
		if token.known && token.value != raw || separate && input.known && input.value != spec.Args[i] {
			r.Args = append(r.Args, literalOption(flag+"="+input.value))
		} else {
			if !token.known && rawFlag != flag && rawHasValue {
				raw = literalOption(flag) + "=" + rawValue
			}
			r.Args = append(r.Args, raw)
			if separate {
				r.Args = append(r.Args, spec.Args[i])
			}
		}
	}
}

// keepOption keeps unchecked expansions away from settings used to wire the workload.
func (r *ResolvedConfig) keepOption(option protectedOption, field string, value expandedValue) bool {
	valid := value.known
	if valid && option.accepts != nil {
		valid = option.accepts(value.value)
	} else if valid && option.boolean {
		_, err := strconv.ParseBool(value.value)
		valid = err == nil
	}
	if valid || !value.known && option.envName == remoteHostEngineEnvName && r.Options.HostNetwork {
		return true
	}

	r.Warnings = append(r.Warnings, ConfigWarning{Field: field, ManagedValue: option.managedValue})
	return false
}

// unprotectedOptionTakesValue keeps dynamic values of released flags out of the option-name scan.
func unprotectedOptionTakesValue(flag string) bool {
	switch strings.TrimLeft(flag, "-") {
	case "c", "collect-interval", "clock-events-count-window-size", "container-runtime-socket",
		"cpu-devices", "p", "dcgm-log-level", "devices", "d", "dump-directory", "dump-retention",
		"gpu-bind-unbind-poll-interval", "kubernetes-gpu-id-type", "kubernetes-pod-label-allowlist-regex",
		"log-format", "max-concurrent-scrapes", "nvidia-resource-names", "switch-devices", "s",
		"watch-max-keep-age", "watch-max-keep-samples", "web-read-timeout", "web-write-timeout",
		"xid-count-window-size", "x", "hpc-job-mapping-max-file-bytes", "hpc-job-mapping-max-job-id-bytes",
		"hpc-job-mapping-max-jobs-per-file", "dcgm-cleanup-timeout", "dcgm-hostengine-unreachable-timeout",
		"config-file", "f", "collectors", "web-config-file", "pod-resources-kubelet-socket", "hpc-job-mapping-dir":
		return strings.HasPrefix(flag, "-")
	default:
		return false
	}
}

type expandedValue struct {
	value string
	known bool
}

// expandOption evaluates Kubernetes' $(NAME) and $$ syntax for explicitly declared literals.
func expandOption(input string, env map[string]expandedValue) expandedValue {
	if !strings.Contains(input, "$") {
		return expandedValue{value: input, known: true}
	}

	var result strings.Builder
	known := true
	for len(input) > 0 {
		before, rest, hasDollar := strings.Cut(input, "$")
		result.WriteString(before)
		if !hasDollar {
			break
		}

		if strings.HasPrefix(rest, "$") {
			result.WriteByte('$')
			input = rest[1:]
			continue
		}
		if strings.HasPrefix(rest, "(") {
			if name, tail, closed := strings.Cut(rest[1:], ")"); closed {
				value, exists := env[name]
				if exists && value.known {
					result.WriteString(value.value)
				} else {
					known = false
					result.WriteString("$(" + name + ")")
				}
				input = tail
				continue
			}
		}

		result.WriteByte('$')
		input = rest
	}

	return expandedValue{value: result.String(), known: known}
}

// literalOption escapes a checked value so the kubelet does not expand it a second time.
func literalOption(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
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
func effectiveStringOption(args []string, env []gpuv1.EnvVar, envName string, flags ...string) (string, bool) {
	value, explicit := "", false
	for _, variable := range env {
		if variable.Name == envName {
			value, explicit = variable.Value, true
		}
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		for _, flag := range flags {
			if arg == flag {
				value, explicit = "", true
				if i+1 < len(args) && args[i+1] != "--" {
					i++
					value = args[i]
				}
				break
			}
			if strings.HasPrefix(arg, flag+"=") {
				_, value, _ = strings.Cut(arg, "=")
				explicit = true
				break
			}
		}
	}

	return value, explicit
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
