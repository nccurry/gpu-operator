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
	"errors"
	"net"
	"net/netip"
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
func (r *ResolvedConfig) protectOptions(spec *gpuv1.DCGMExporterSpec, metricsPort int32) error {
	collectorPath := r.Options.MetricsFilePath
	hpcMount := r.Options.HPCJobMappingDir
	options := []protectedOption{
		{
			envName:      ConfigFileEnvName,
			flags:        []string{"--config-file", "-config-file"},
			managedValue: ConfigFilePath,
			accepts:      exactOption(ConfigFilePath),
		},
		listenerOption(metricsPort),
		{
			envName:      webConfigFileEnvName,
			flags:        []string{"--web-config-file", "-web-config-file"},
			managedValue: r.Options.WebConfigFilePath,
			accepts:      exactOption(r.Options.WebConfigFilePath),
		},
		{
			envName:      "DCGM_EXPORTER_SYSTEMD_SOCKET",
			flags:        []string{"--web-systemd-socket", "-web-systemd-socket"},
			boolean:      true,
			managedValue: "false",
			accepts: func(value string) bool {
				enabled, err := strconv.ParseBool(value)
				return err == nil && !enabled
			},
		},
		{
			envName:      "DCGM_POD_RESOURCES_KUBELET_SOCKET",
			flags:        []string{"--pod-resources-kubelet-socket", "-pod-resources-kubelet-socket"},
			managedValue: PodResourcesSocket,
			accepts:      exactOption(PodResourcesSocket),
		},
		{
			envName:      metricsCollectorsEnvName,
			flags:        collectorsFlags,
			managedValue: collectorPath,
			accepts: func(value string) bool {
				if r.Options.MetricsConfigName != "" {
					return value == collectorPath
				}
				return value != "" && value != oldMetricsFilePath
			},
		},
		{
			envName:      configMapDataEnvName,
			flags:        configMapDataFlags,
			managedValue: collectorPath,
			accepts: func(value string) bool {
				return r.Options.MetricsConfigName == "" || !usesConfigMapData(value)
			},
		},
		{
			envName:      hpcMappingEnvName,
			flags:        hpcMappingFlags,
			managedValue: hpcMount,
			accepts: func(value string) bool {
				return hpcMount == "" || value == "" || value == hpcMount
			},
		},
		{
			envName:      enableDRAEnvName,
			flags:        enableDRAFlags,
			boolean:      true,
			managedValue: "workload default",
		},
		{
			envName:      kubernetesEnvName,
			flags:        kubernetesFlags,
			boolean:      true,
			managedValue: "workload default",
		},
		{
			envName:      containerLabelsEnvName,
			flags:        containerLabelsFlags,
			boolean:      true,
			managedValue: "false",
		},
	}

	if err := r.filterOptions(spec, append(options, r.sharedOptions()...)); err != nil {
		return err
	}
	if _, explicit := effectiveStringOption(r.effectiveArgs, nil, "", collectorsFlags...); explicit {
		// The exporter otherwise treats the ConfigMap variable as a second metric source.
		r.Env = slices.DeleteFunc(r.Env, func(variable gpuv1.EnvVar) bool { return variable.Name == configMapDataEnvName })
		r.effectiveEnv = slices.DeleteFunc(r.effectiveEnv, func(variable gpuv1.EnvVar) bool { return variable.Name == configMapDataEnvName })
	}
	return nil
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
		{
			envName:      podUIDEnvName,
			flags:        podUIDFlags,
			boolean:      true,
			managedValue: "workload default",
		},
		{
			envName:      podLabelsEnvName,
			flags:        podLabelsFlags,
			boolean:      true,
			managedValue: "workload default",
		},
		{
			envName:      remoteHostEngineEnvName,
			flags:        remoteHostEngineFlags,
			managedValue: r.Options.HostEngine,
			accepts: func(value string) bool {
				return strings.TrimSpace(value) != ""
			},
		},
	}
}

// filterOptions evaluates known settings with the same literal expansions used at runtime.
func (r *ResolvedConfig) filterOptions(spec *gpuv1.DCGMExporterSpec, options []protectedOption) error {
	expansion := optionExpansion{env: make(map[string]expandedValue)}
	if err := r.filterEnv(spec.Env, options, &expansion); err != nil {
		return err
	}
	return r.filterArgs(spec.Args, options, &expansion)
}

// filterEnv resolves variables in declaration order before evaluating container arguments.
func (r *ResolvedConfig) filterEnv(env []gpuv1.EnvVar, options []protectedOption, expansion *optionExpansion) error {
	for _, variable := range env {
		if err := expansion.charge(len(variable.Name) + 1); err != nil {
			return err
		}
		expanded, err := expansion.expand(variable.Value)
		if err != nil {
			return err
		}
		if len(expanded.value) > maxOptionBytes-len(variable.Name)-1 {
			return errOptionSize
		}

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
		expansion.env[variable.Name] = expanded
	}
	return nil
}

// filterArgs consumes released option values before applying the managed setting rules.
func (r *ResolvedConfig) filterArgs(args []string, options []protectedOption, expansion *optionExpansion) error {
	possibleValue := false
	for i := 0; i < len(args); i++ {
		raw := args[i]
		token, err := expansion.expand(raw)
		if err != nil {
			return err
		}

		if token.known && (token.value == "--" || token.value == "-" || !strings.HasPrefix(token.value, "-")) {
			if possibleValue && token.value == "--" {
				return errors.New("dcgmExporter.args must use '=' to specify an unrecognized option immediately before '--'")
			}

			r.Args = append(r.Args, literalOption(token.value))
			if possibleValue {
				// A future option may take this token as its value. Keep checking any later options.
				possibleValue = false
				continue
			}
			for _, tail := range args[i+1:] {
				if _, err := expansion.expand(tail); err != nil {
					return err
				}
			}
			r.Args = append(r.Args, args[i+1:]...)
			break
		}
		possibleValue = false

		rawFlag, rawValue, rawHasValue := strings.Cut(raw, "=")
		flag, value, hasValue := strings.Cut(token.value, "=")
		if !token.known {
			name, err := expansion.expand(rawFlag)
			if err != nil {
				return err
			}
			if !name.known {
				r.Warnings = append(r.Warnings, ConfigWarning{Field: "dcgmExporter.args", ManagedValue: "literal option name"})
				continue
			}
		}

		index := slices.IndexFunc(options, func(option protectedOption) bool { return slices.Contains(option.flags, flag) })
		managed := index >= 0
		var option protectedOption
		takesValue := unprotectedOptionTakesValue(flag)
		if managed {
			option = options[index]
			takesValue = !option.boolean
		}

		input := expandedValue{value: value, known: token.known}
		separate := !hasValue && takesValue && i+1 < len(args)
		if separate {
			i++
			input, err = expansion.expand(args[i])
			if err != nil {
				return err
			}
		}

		// Keep ordinary options in their original form while pinning any expanded option name.
		rawArgument := raw
		if rawFlag != flag {
			switch {
			case token.known:
				rawArgument = literalOption(token.value)
			case rawHasValue:
				rawArgument = literalOption(flag) + "=" + rawValue
			}
		}
		if !managed {
			r.Args = append(r.Args, rawArgument)
			if separate {
				r.Args = append(r.Args, args[i])
			}
			possibleValue = !hasValue && !takesValue && !unprotectedBoolOption(flag)
			continue
		}

		if !hasValue && option.boolean {
			input.value = "true"
		}
		if !r.keepOption(option, flag, input) {
			continue
		}

		r.effectiveArgs = append(r.effectiveArgs, flag+"="+input.value)
		// Pin the value if the Operator expanded it for validation.
		if input.known && (token.known && token.value != raw || separate && input.value != args[i]) {
			r.Args = append(r.Args, literalOption(flag+"="+input.value))
		} else {
			// Leave a supported dynamic address for the kubelet to expand.
			r.Args = append(r.Args, rawArgument)
			if separate {
				r.Args = append(r.Args, args[i])
			}
		}
	}
	return nil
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
	// The kubelet can supply a remote address the Operator cannot resolve.
	if valid || !value.known && option.envName == remoteHostEngineEnvName {
		return true
	}

	warning := ConfigWarning{Field: field, ManagedValue: option.managedValue}
	if option.envName == ConfigFileEnvName {
		warning.Replacement = configField
	}
	r.Warnings = append(r.Warnings, warning)
	return false
}

// unprotectedOptionTakesValue covers value-taking root flags released in exporter 4.9 and 4.10.
func unprotectedOptionTakesValue(flag string) bool {
	switch strings.TrimLeft(flag, "-") {
	case "c", "collect-interval", "clock-events-count-window-size", "container-runtime-socket",
		"cpu-devices", "p", "dcgm-log-level", "devices", "d", "dump-directory", "dump-retention",
		"dump-max-files", "dump-min-interval", "dump-max-file-bytes", "dump-max-total-bytes",
		"gpu-bind-unbind-poll-interval", "mig-change-poll-interval", "kubernetes-gpu-id-type", "kubernetes-pod-label-allowlist-regex",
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

// unprotectedBoolOption distinguishes released switches from future flags of unknown arity.
func unprotectedBoolOption(flag string) bool {
	switch strings.TrimLeft(flag, "-") {
	case "help", "h", "version", "v", "enable-exporter-metrics", "kubernetes", "k",
		"use-old-namespace", "o", "no-hostname", "n", "fake-gpus", "replace-blanks-in-model-name", "rbmn",
		"debug", "enable-dcgm-log", "container-labels", "kubernetes-virtual-gpus", "dump-enabled",
		"dump-compression", "kubernetes-enable-dra", "disable-startup-validate", "enable-gpu-bind-unbind-watch",
		"enable-mig-change-watch", "enable-pprof", "web-systemd-socket":
		return strings.HasPrefix(flag, "-")
	default:
		return false
	}
}

const (
	// Linux limits each argument or environment entry to 128 KiB on 4 KiB page systems.
	maxOptionBytes = 128*1024 - 1
	// Charge both scanned and copied bytes, with room for a typical 2 MiB process limit.
	maxOptionWork = 4 * 1024 * 1024
)

var (
	errOptionSize = errors.New("dcgmExporter.args and env contain a value larger than the 128 KiB option limit")
	errOptionWork = errors.New("dcgmExporter.args and env exceed the cumulative option expansion limit")
)

type optionExpansion struct {
	env  map[string]expandedValue
	work int
}

type expandedValue struct {
	value string
	known bool
}

// expand evaluates Kubernetes' $(NAME) and $$ syntax for explicitly declared literals.
func (e *optionExpansion) expand(input string) (expandedValue, error) {
	if len(input) > maxOptionBytes {
		return expandedValue{}, errOptionSize
	}
	if err := e.charge(len(input) + 1); err != nil {
		return expandedValue{}, err
	}
	if !strings.Contains(input, "$") {
		return expandedValue{value: input, known: true}, nil
	}

	var result strings.Builder
	write := func(part string) error {
		if len(part) > maxOptionBytes-result.Len() {
			return errOptionSize
		}
		if err := e.charge(len(part)); err != nil {
			return err
		}
		result.WriteString(part)
		return nil
	}

	known, mayContainReference := true, true
	for len(input) > 0 {
		before, rest, hasDollar := strings.Cut(input, "$")
		if err := write(before); err != nil {
			return expandedValue{}, err
		}
		if !hasDollar {
			break
		}

		part := "$"
		switch {
		case strings.HasPrefix(rest, "$"):
			rest = rest[1:]
		case mayContainReference && strings.HasPrefix(rest, "("):
			name, tail, closed := strings.Cut(rest[1:], ")")
			if closed {
				if value, exists := e.env[name]; exists && value.known {
					part = value.value
				} else {
					known = false
					part = input[len(before) : len(before)+len(name)+3]
				}
				rest = tail
			} else {
				// There is no closing parenthesis anywhere in the remaining input.
				mayContainReference = false
			}
		}
		if err := write(part); err != nil {
			return expandedValue{}, err
		}
		input = rest
	}

	return expandedValue{value: result.String(), known: known}, nil
}

// charge bounds the total work before scanning or copying another segment.
func (e *optionExpansion) charge(size int) error {
	if size > maxOptionWork-e.work {
		return errOptionWork
	}
	e.work += size
	return nil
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

// effectiveStringOption applies the flag values normalized by filterArgs after the environment.
func effectiveStringOption(args []string, env []gpuv1.EnvVar, envName string, flags ...string) (string, bool) {
	value, explicit := "", false
	for _, variable := range env {
		if variable.Name == envName {
			value, explicit = variable.Value, true
		}
	}

	for _, arg := range args {
		name, flagValue, hasValue := strings.Cut(arg, "=")
		if hasValue && slices.Contains(flags, name) {
			value, explicit = flagValue, true
		}
	}
	return value, explicit
}

// effectiveBoolOption reads a checked flag or environment override for an exporter switch.
func effectiveBoolOption(defaultValue bool, args []string, env []gpuv1.EnvVar, envName string, flags ...string) bool {
	if raw, explicit := effectiveStringOption(args, env, envName, flags...); explicit {
		if value, err := strconv.ParseBool(raw); err == nil {
			return value
		}
	}
	return defaultValue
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
	return wildcardHost(address, host)
}

// wildcardHost reports whether an address listens on all network interfaces.
func wildcardHost(address, host string) bool {
	if strings.HasPrefix(address, "[") {
		// The exporter's health listener accepts brackets only around IPv6 addresses.
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return false
		}
	}
	return host == "" || net.ParseIP(host).IsUnspecified()
}
