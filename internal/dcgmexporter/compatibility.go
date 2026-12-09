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
	"regexp"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/regclient/regclient/types/ref"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// exporter410Digest identifies the published 4.10.0 image pinned by the OLM bundle.
const exporter410Digest = "sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed"

var (
	// Release tags use an exporter version (4.10.0) or a DCGM version followed by
	// an exporter version (4.8.0-4.10.0). Either form can start with v (v4.10.0,
	// v4.8.0-4.10.0) and can end in a base image suffix, for example
	// 4.8.0-4.10.0-distroless, 4.4.2-4.7.0-ubuntu22.04, or 4.10.0-ubi10.
	// Prerelease tags such as 4.10.0-rc.1 do not match.
	releaseTag = regexp.MustCompile(
		`^v?([0-9]+\.[0-9]+\.[0-9]+)` +
			`(?:-([0-9]+\.[0-9]+\.[0-9]+))?` +
			`(?:-(?:distroless|ubuntu[0-9]+\.[0-9]+|ubi[0-9]+))?$`,
	)
	dedicatedHealthVersion = semver.MustParse("4.10.0")
)

// usesDedicatedHealth selects the health listener by release tag or known release digest.
func usesDedicatedHealth(image string) bool {
	reference, err := ref.New(image)
	if err != nil {
		return false
	}

	if reference.Tag == "" && reference.Digest == exporter410Digest {
		return true
	}

	match := releaseTag.FindStringSubmatch(reference.Tag)
	if match == nil {
		return false
	}

	version := match[1]
	if match[2] != "" {
		version = match[2]
	}

	parsed, err := semver.StrictNewVersion(version)
	return err == nil && !parsed.LessThan(dedicatedHealthVersion)
}

// legacyEnv passes the Operator's settings as environment variables for older images.
// Explicit user variables replace the corresponding defaults.
func legacyEnv(options configOptions, overrides []gpuv1.EnvVar) []gpuv1.EnvVar {
	defaults := []gpuv1.EnvVar{
		{Name: metricsListenEnvName, Value: ":" + strconv.Itoa(int(metricsPort))},
		{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"},
		{Name: metricsCollectorsEnvName, Value: options.MetricsFilePath},
	}

	if options.HostEngine != "" {
		defaults = append(defaults, gpuv1.EnvVar{Name: remoteHostEngineEnvName, Value: options.HostEngine})
	}

	if options.PodUID {
		defaults = append(defaults, gpuv1.EnvVar{Name: podUIDEnvName, Value: "true"})
	}
	if options.PodLabels {
		defaults = append(defaults, gpuv1.EnvVar{Name: podLabelsEnvName, Value: "true"})
	}
	if len(options.PodLabelAllow) > 0 {
		defaults = append(defaults, gpuv1.EnvVar{
			Name:  "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
			Value: strings.Join(options.PodLabelAllow, ","),
		})
	}

	if options.DRA {
		defaults = append(defaults, gpuv1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})
	}
	if options.HPCJobMappingDir != "" {
		defaults = append(defaults, gpuv1.EnvVar{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: options.HPCJobMappingDir})
	}

	seen := make(map[string]bool, len(overrides))
	env := append([]gpuv1.EnvVar(nil), overrides...)
	for _, item := range overrides {
		seen[item.Name] = true
	}

	for _, item := range defaults {
		if !seen[item.Name] {
			env = append(env, item)
		}
	}
	return env
}

// resolveLegacyConfig keeps the probes on the metrics listener and passes settings as env vars.
func resolveLegacyConfig(options configOptions, spec *gpuv1.DCGMExporterSpec) (ResolvedConfig, error) {
	resolvedConfig := ResolvedConfig{
		HostNetwork:      options.HostNetwork,
		HPCJobMappingDir: options.HPCJobMappingDir,
		options:          options,
	}
	legacyOptions := append(resolvedConfig.sharedOptions(), listenerOption(),
		protectedOption{
			envName:      configMapDataEnvName,
			flags:        configMapDataFlags,
			managedValue: "none",
		})
	if err := resolvedConfig.filterOptions(spec, legacyOptions); err != nil {
		return ResolvedConfig{}, err
	}

	resolvedConfig.options.PodUID = effectiveBoolOption(
		options.PodUID,
		resolvedConfig.effectiveArgs,
		resolvedConfig.effectiveEnv,
		podUIDEnvName,
		podUIDFlags...,
	)
	resolvedConfig.options.PodLabels = effectiveBoolOption(
		options.PodLabels,
		resolvedConfig.effectiveArgs,
		resolvedConfig.effectiveEnv,
		podLabelsEnvName,
		podLabelsFlags...,
	)

	hostEngine := options.HostEngine
	remoteOverride, hasRemoteOverride := effectiveStringOption(
		resolvedConfig.effectiveArgs, resolvedConfig.effectiveEnv,
		remoteHostEngineEnvName, remoteHostEngineFlags...,
	)
	if hasRemoteOverride {
		hostEngine = remoteOverride
	}
	if isLoopbackHostEngine(hostEngine) {
		resolvedConfig.HostNetwork = true
	}

	resolvedConfig.Env = legacyEnv(resolvedConfig.options, resolvedConfig.Env)
	resolvedConfig.ContainerDefaults = exporterProbes(intstr.FromInt32(metricsPort), "/health", "/health", "")
	resolvedConfig.ContainerDefaults.Ports = []corev1.ContainerPort{{Name: "metrics", ContainerPort: metricsPort}}
	return resolvedConfig, nil
}

type flagKind uint8

const (
	unknownFlag flagKind = iota
	valueFlag
	booleanFlag
)

// releasedFlagKinds preserves separate argument values and bare switches from exporter 4.9 and 4.10.
// Other flags can pass through without adding them here.
var releasedFlagKinds = map[string]flagKind{
	"c":                                    valueFlag,
	"clock-events-count-window-size":       valueFlag,
	"collect-interval":                     valueFlag,
	"collectors":                           valueFlag,
	"config-file":                          valueFlag,
	"container-labels":                     booleanFlag,
	"container-runtime-socket":             valueFlag,
	"cpu-devices":                          valueFlag,
	"d":                                    valueFlag,
	"dcgm-cleanup-timeout":                 valueFlag,
	"dcgm-hostengine-unreachable-timeout":  valueFlag,
	"dcgm-log-level":                       valueFlag,
	"debug":                                booleanFlag,
	"devices":                              valueFlag,
	"disable-startup-validate":             booleanFlag,
	"dump-compression":                     booleanFlag,
	"dump-directory":                       valueFlag,
	"dump-enabled":                         booleanFlag,
	"dump-max-file-bytes":                  valueFlag,
	"dump-max-files":                       valueFlag,
	"dump-max-total-bytes":                 valueFlag,
	"dump-min-interval":                    valueFlag,
	"dump-retention":                       valueFlag,
	"enable-dcgm-log":                      booleanFlag,
	"enable-exporter-metrics":              booleanFlag,
	"enable-gpu-bind-unbind-watch":         booleanFlag,
	"enable-mig-change-watch":              booleanFlag,
	"enable-pprof":                         booleanFlag,
	"f":                                    valueFlag,
	"fake-gpus":                            booleanFlag,
	"gpu-bind-unbind-poll-interval":        valueFlag,
	"h":                                    booleanFlag,
	"help":                                 booleanFlag,
	"hpc-job-mapping-dir":                  valueFlag,
	"hpc-job-mapping-max-file-bytes":       valueFlag,
	"hpc-job-mapping-max-job-id-bytes":     valueFlag,
	"hpc-job-mapping-max-jobs-per-file":    valueFlag,
	"k":                                    booleanFlag,
	"kubernetes":                           booleanFlag,
	"kubernetes-enable-dra":                booleanFlag,
	"kubernetes-gpu-id-type":               valueFlag,
	"kubernetes-pod-label-allowlist-regex": valueFlag,
	"kubernetes-virtual-gpus":              booleanFlag,
	"log-format":                           valueFlag,
	"max-concurrent-scrapes":               valueFlag,
	"mig-change-poll-interval":             valueFlag,
	"n":                                    booleanFlag,
	"no-hostname":                          booleanFlag,
	"nvidia-resource-names":                valueFlag,
	"o":                                    booleanFlag,
	"p":                                    valueFlag,
	"pod-resources-kubelet-socket":         valueFlag,
	"rbmn":                                 booleanFlag,
	"replace-blanks-in-model-name":         booleanFlag,
	"s":                                    valueFlag,
	"switch-devices":                       valueFlag,
	"use-old-namespace":                    booleanFlag,
	"v":                                    booleanFlag,
	"version":                              booleanFlag,
	"watch-max-keep-age":                   valueFlag,
	"watch-max-keep-samples":               valueFlag,
	"web-config-file":                      valueFlag,
	"web-read-timeout":                     valueFlag,
	"web-systemd-socket":                   booleanFlag,
	"web-write-timeout":                    valueFlag,
	"x":                                    valueFlag,
	"xid-count-window-size":                valueFlag,
}

// releasedFlagKind distinguishes known switches from flags that could take another argument.
func releasedFlagKind(flag string) flagKind {
	if !strings.HasPrefix(flag, "-") {
		return unknownFlag
	}
	return releasedFlagKinds[strings.TrimLeft(flag, "-")]
}
