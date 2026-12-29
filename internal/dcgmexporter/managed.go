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
	"slices"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// managedSetting is an exporter setting that other Operator objects depend on. The exporter
// prefers env vars and args over its config file, so user env vars and args must not set it,
// and on 4.10+ the user's YAML must not change its key in the generated config.
type managedSetting struct {
	// env is the setting's env var, or "" when the setting exists only as a key in the generated config.
	env string
	// args are the exporter flags for the setting without dashes, short forms included.
	args []string
	// reason completes "the Operator sets ..." in the error for a refused arg or env var.
	reason string
	// refuseEnv refuses the env var instead of dropping it, because it replaces the whole
	// generated config rather than one setting in it.
	refuseEnv bool
	// yamlPath is the setting's key in the generated version 2 config, if it has one.
	yamlPath []string
	// appliesTo reports whether the Operator manages this setting for spec and the image mode.
	appliesTo func(spec *gpuv1.DCGMExporterSpec, legacy bool) bool
}

func always(*gpuv1.DCGMExporterSpec, bool) bool { return true }

// managedSettings is the one list of the settings that user env vars, args and YAML can't
// change.
var managedSettings = []managedSetting{
	{
		env:       ListenEnvName,
		args:      []string{"address", "a"},
		reason:    "the metrics listen address, which the Service scrapes",
		yamlPath:  []string{"outputs", "prometheus", "listen"},
		appliesTo: always,
	},
	// The probes use the health listener, and the Operator renders the config for version 2
	// with a Prometheus output. These have no env var or flag.
	{yamlPath: []string{"server", "listen_health"}, appliesTo: always},
	{yamlPath: []string{"version"}, appliesTo: always},
	{yamlPath: []string{"outputs", "prometheus", "type"}, appliesTo: always},
	{
		env:  ConfigFileEnvName,
		args: []string{"config-file"},
		reason: "the config file for DCGM Exporter 4.10 and later; " +
			"set exporter settings in spec.dcgmExporter.exporterConfig (Helm: dcgmExporter.exporterConfig) instead",
		refuseEnv: true,
		appliesTo: func(_ *gpuv1.DCGMExporterSpec, legacy bool) bool { return !legacy },
	},
	{
		env:  HPCJobMappingDirEnvName,
		args: []string{"hpc-job-mapping-dir"},
		reason: "the HPC job mapping directory, which it mounts, while hpcJobMapping is enabled; " +
			"set hpcJobMapping.directory instead",
		yamlPath:  []string{"sources", "hpc_jobs", "mapping_dir"},
		appliesTo: func(spec *gpuv1.DCGMExporterSpec, _ bool) bool { return spec.IsHPCJobMappingEnabled() },
	},
	{
		env:       "DCGM_EXPORTER_WEB_CONFIG_FILE",
		args:      []string{"web-config-file"},
		reason:    "the web config file from webConfig for DCGM Exporter 4.10 and later",
		yamlPath:  []string{"server", "web_config_file"},
		appliesTo: func(spec *gpuv1.DCGMExporterSpec, legacy bool) bool { return !legacy && spec.WebConfig != nil },
	},
}

func managedFor(spec *gpuv1.DCGMExporterSpec, legacy bool) []managedSetting {
	var settings []managedSetting
	for _, s := range managedSettings {
		if s.appliesTo(spec, legacy) {
			settings = append(settings, s)
		}
	}
	return settings
}

// dropManagedEnv returns spec.Env without the managed variables, and the names it dropped.
// Dropping them instead of failing lets values written for older Operators keep working.
// spec is not changed.
func dropManagedEnv(spec *gpuv1.DCGMExporterSpec, legacy bool) (kept []gpuv1.EnvVar, dropped []string) {
	managed := managedFor(spec, legacy)
	for _, e := range spec.Env {
		if slices.ContainsFunc(managed, func(s managedSetting) bool { return s.env != "" && s.env == e.Name }) {
			if !slices.Contains(dropped, e.Name) {
				dropped = append(dropped, e.Name)
			}
			continue
		}
		kept = append(kept, e)
	}
	return kept, dropped
}

func checkBasicAuthSelector(field string, ref corev1.SecretKeySelector) error {
	if len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
		return fmt.Errorf("dcgmExporter.serviceMonitor.basicAuth.%s.name must be a valid Secret name", field)
	}
	if len(validation.IsConfigMapKey(ref.Key)) != 0 {
		return fmt.Errorf("dcgmExporter.serviceMonitor.basicAuth.%s.key must be a valid Secret key", field)
	}
	return nil
}

func checkServiceMonitor(spec *gpuv1.DCGMExporterSpec) error {
	sm := spec.ServiceMonitor
	if sm == nil || !sm.IsEnabled() {
		return nil
	}

	scheme := sm.Scheme.String()
	if err := sm.TLSConfig.Validate(); err != nil {
		return fmt.Errorf("dcgmExporter.serviceMonitor.tlsConfig: %w", err)
	}
	if sm.TLSConfig != nil && sm.TLSConfig.KeySecret != nil && scheme != "https" {
		return fmt.Errorf("dcgmExporter.serviceMonitor.tlsConfig with a client certificate requires HTTPS. Set dcgmExporter.serviceMonitor.scheme to https")
	}

	if sm.BasicAuth != nil {
		if scheme != "https" {
			return fmt.Errorf("dcgmExporter.serviceMonitor.basicAuth requires HTTPS; set dcgmExporter.serviceMonitor.scheme to https")
		}
		if err := checkBasicAuthSelector("username", sm.BasicAuth.Username); err != nil {
			return err
		}
		if err := checkBasicAuthSelector("password", sm.BasicAuth.Password); err != nil {
			return err
		}
	}

	// The Operator cannot infer the protocol from a reference to a web config Secret.
	if spec.WebConfig == nil {
		return nil
	}
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("set dcgmExporter.serviceMonitor.scheme to http or https to match dcgmExporter.webConfig")
	}

	// Kubelet projects the entire web Secret, including any client credentials in it.
	if sm.BasicAuth != nil && sm.BasicAuth.Password.Name == spec.WebConfig.Name {
		return fmt.Errorf("dcgmExporter.serviceMonitor.basicAuth.password must use a separate Secret from dcgmExporter.webConfig")
	}
	if tls := sm.TLSConfig; tls != nil && tls.KeySecret != nil && tls.KeySecret.Name == spec.WebConfig.Name {
		return fmt.Errorf("dcgmExporter.serviceMonitor.tlsConfig.keySecret must use a separate Secret from dcgmExporter.webConfig")
	}
	return nil
}

// CheckManaged validates the scrape configuration and rejects overrides of managed settings.
func (s Settings) CheckManaged(spec *gpuv1.DCGMExporterSpec, legacy bool) error {
	if err := checkServiceMonitor(spec); err != nil {
		return err
	}

	managed := managedFor(spec, legacy)
	env := s.ContainerEnv(spec, legacy, logr.Discard())
	_, args := expandArgs(env, spec.Args)
	for i := 0; i < len(args); {
		name, _, consumed := nextFlag(args[i:])
		if consumed == 0 {
			break
		}
		for _, setting := range managed {
			if slices.Contains(setting.args, name) {
				flag, _, _ := strings.Cut(args[i], "=")
				return fmt.Errorf("remove the dcgm-exporter arg %q: the Operator sets %s", flag, setting.reason)
			}
		}
		i += consumed
	}
	for _, e := range spec.Env {
		for _, setting := range managed {
			if setting.refuseEnv && setting.env == e.Name {
				return fmt.Errorf("remove the dcgm-exporter env var %s: the Operator sets %s", e.Name, setting.reason)
			}
		}
	}
	return nil
}

// managedValue is a managed key of the generated config and the Operator's value for it.
type managedValue struct {
	path  []string
	value any
}

// managedValues returns the managed keys that config sets, with their values. Call it before
// merging the user's YAML. It is used only on 4.10+, where the Operator generates the config.
func managedValues(config map[string]any, spec *gpuv1.DCGMExporterSpec) []managedValue {
	var values []managedValue
	for _, s := range managedFor(spec, false) {
		if s.yamlPath == nil {
			continue
		}
		if value := lookup(config, s.yamlPath...); value != nil {
			values = append(values, managedValue{path: s.yamlPath, value: value})
		}
	}
	return values
}
