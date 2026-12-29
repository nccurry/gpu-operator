# Configure DCGM Exporter

Use `dcgmExporter.config` to choose a metrics CSV. With exporter 4.10 and later,
use `dcgmExporter.exporterConfig` for native YAML. Both ClusterPolicy and
GPUCluster accept the same settings under `spec.dcgmExporter`.

The exporter can reload CSV changes without restarting Pods when it reads
`/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv`. If you pass the old
path `/etc/dcgm-exporter/dcgm-metrics.csv` to `--collectors` or `-f`, switch
to the new path to receive updates.

Changing the generated YAML triggers a Pod rollout. If you set
`exporterConfig.metrics`, it replaces the list that reads the CSV.

The Operator writes the YAML to a ConfigMap. Keep passwords, private keys,
authorization headers and URLs containing credentials out of it. Use
[webConfig](dcgm-exporter-https.md) to mount a Secret for the metrics server.

## Which setting wins?

For settings you can override, the first source in this list wins.

1. Exporter command-line arguments
2. Exporter environment variables
3. Your `exporterConfig` YAML
4. Configuration generated from Operator settings
5. Exporter defaults

Maps merge by key. A list replaces the entire generated list. The Operator
keeps control of `version`, `server.listen_health`, `outputs.prometheus.type`
and `outputs.prometheus.listen` because the probes and Service depend on them.
It also controls `sources.hpc_jobs.mapping_dir` when HPC job mapping is enabled
and `server.web_config_file` when you supply `webConfig`. The Operator ignores
environment overrides of those managed paths and listeners and rejects
conflicting arguments. It rejects a separate config file on 4.10 and later.

The exporter validates the YAML at startup. A Pod that rejects the file keeps
restarting until you fix it. Other Pods use their loaded config until they restart.
Set `hostNetwork: true` to reach a hostengine on the node's localhost.

With Kubernetes enrichment enabled, ClusterPolicy grants Pod reads for
`sources.kubernetes.pod_uid` and `sources.kubernetes.pod_labels.enabled`.
From 4.11, `virtual_gpus` set to true or auto also requires Pod reads.
Per-process attribution needs hostPID. When labels are enabled, set
`pod_labels.allow` to restrict which labels are exported.

## Rolling back

Leave `outputs.prometheus.schema` unset to follow the release tag. In the
same upgrade that selects 4.10, remove any explicit `dcgm/1.0.0` schema,
`sources.dcgm.watch.on_unsupported`, `sources.dcgm.hostengine_startup_timeout`
and the OTLP log output and reference below. The Operator rejects an explicit
4.11 Prometheus schema on a 4.10 release tag. The exporter checks other keys.

For 4.9, use a release tag. A digest alone selects managed configuration.
Before removing `webConfig`, [protect the endpoint and restore compatible
scraper settings](dcgm-exporter-https.md#roll-back). Remove `exporterConfig`
and `webConfig` before or alongside the image change.

## Inline metrics

Under `dcgmExporter` in Helm values, this example replaces the CSV with inline fields.
Choose either `file` or `fields` for the single metrics entry.

```yaml
exporterConfig:
  observability:
    logs:
      format: json
  metrics:
    - name: default
      every: 30s
      fields:
        - name: DCGM_FI_DEV_GPU_TEMP
          prometheus_type: gauge
          help: GPU temperature (in C).
        - name: DCGM_FI_DEV_SM_CLOCK
          prometheus_type: gauge
          help: SM clock frequency (in MHz).
```

## OTLP logs

Exporter 4.11 can send embedded DCGM logs to an HTTPS collector that accepts
unauthenticated requests. The exporter must trust the server certificate.
A remote hostengine ignores this setting. Put this example under `dcgmExporter`.
The log output requires the `nvidia/0.1.0` schema.

```yaml
exporterConfig:
  sources:
    dcgm:
      embedded_log:
        level: info
        outputs: [{output: collector}]
  outputs:
    collector:
      type: otlp
      schema: nvidia/0.1.0
      endpoint: https://collector.example.com/v1/logs
```

## Generated defaults

The Operator generates this configuration for a 4.10 image before applying
your overrides. Use it as a reference.

```yaml
version: 2  # managed
metrics:
  - name: default
    file: /etc/dcgm-exporter/default-counters.csv  # from config.name
    every: 30s
    enrichment:
      kubernetes: auto
      container: false
      dra: false  # auto on the GPUCluster CRD
      hpc_jobs: false  # from hpcJobMapping.enabled
outputs:
  prometheus:
    type: prometheus  # managed
    schema: dcgm/v1  # dcgm/1.0.0 with 4.11 and later release tags
    listen: ":9400"  # managed
server:
  listen_health: ":9401"  # managed; 127.0.0.1:9401 with hostNetwork
```

## Optional sources

The Operator adds these sections when you enable the corresponding features.

```yaml
sources:
  dcgm:
    hostengine: nvidia-dcgm:5555  # from dcgm.enabled; nvidia-dcgm-dra:5555 on GPUCluster
    detect_bind_unbind:
      enabled: true  # on GPUCluster
  dra:
    mode: kubernetes  # on the GPUCluster CRD
  hpc_jobs:
    mapping_dir: /var/lib/dcgm-exporter/job-mapping  # managed; from hpcJobMapping
  kubernetes:
    pod_uid: true  # from enablePodUID
    pod_labels:
      enabled: true  # from enablePodLabels
      allow: [".*"]  # from podLabelAllowlistRegex
```
