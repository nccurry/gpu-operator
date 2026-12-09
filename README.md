[![license](https://img.shields.io/github/license/NVIDIA/gpu-operator?style=flat-square)](https://raw.githubusercontent.com/NVIDIA/gpu-operator/master/LICENSE)
[![pipeline status](https://github.com/NVIDIA/gpu-operator/actions/workflows/ci.yaml/badge.svg)](https://github.com/NVIDIA/gpu-operator/actions/workflows/ci.yaml)
[![coverage report](https://coveralls.io/repos/github/NVIDIA/gpu-operator/badge.svg?branch=main)](https://coveralls.io/github/NVIDIA/gpu-operator?branch=main)

# NVIDIA GPU Operator

![nvidia-gpu-operator](https://www.nvidia.com/content/dam/en-zz/Solutions/Data-Center/egx/nvidia-egx-platform-gold-image-full-2c50-d@2x.jpg)

Kubernetes provides access to special hardware resources such as NVIDIA GPUs, NICs, Infiniband adapters and other devices through the [device plugin framework](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/). However, configuring and managing nodes with these hardware resources requires configuration of multiple software components such as drivers, container runtimes or other libraries which  are difficult and prone to errors.
The NVIDIA GPU Operator uses the [operator framework](https://cloud.redhat.com/blog/introducing-the-operator-framework) within Kubernetes to automate the management of all NVIDIA software components needed to provision GPU. These components include the NVIDIA drivers (to enable CUDA), Kubernetes device plugin for GPUs, the NVIDIA Container Runtime, automatic node labelling, [DCGM](https://developer.nvidia.com/dcgm) based monitoring and others.

## Audience and Use-Cases
The GPU Operator allows administrators of Kubernetes clusters to manage GPU nodes just like CPU nodes in the cluster. Instead of provisioning a special OS image for GPU nodes, administrators can rely on a standard OS image for both CPU and GPU nodes and then rely on the GPU Operator to provision the required software components for GPUs.

Note that the GPU Operator is specifically useful for scenarios where the Kubernetes cluster needs to scale quickly - for example provisioning additional GPU nodes on the cloud or on-prem and managing the lifecycle of the underlying software components. Since the GPU Operator runs everything as containers including NVIDIA drivers, the administrators can easily swap various components - simply by starting or stopping containers.


## Quick Start

This section provides a quick guide for deploying the GPU Operator with the data center driver.  

Make sure your Kubernetes cluster meets the [prerequisites](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html#prerequisites) and is listed on the [platform support page](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/platform-support.html#supported-operating-systems-and-kubernetes-platforms).


**Step 1: Add the NVIDIA Helm repository**

```bash
helm repo add nvidia https://helm.ngc.nvidia.com/nvidia \
    && helm repo update
```

**Step 2: Deploy GPU Operator**

```bash
helm install --wait --generate-name \
    -n gpu-operator --create-namespace \
    nvidia/gpu-operator
```

After installation, the GPU Operator and its operands should be up and running.

Note:
To deploy the GPU Operator on OpenShift, follow the instructions in the [official documentation](https://docs.nvidia.com/datacenter/cloud-native/openshift/latest/steps-overview.html).

## Operator high availability

Helm installations run one operator replica by default. Increase `operator.replicaCount` to run multiple replicas with leader election. Unless explicitly disabled, the chart also adds soft pod anti-affinity and a PodDisruptionBudget (PDB) requiring at least one available replica.

OLM installations continue to deploy one operator replica and do not include the Helm chart's PDB or pod anti-affinity. Helm values do not configure OLM installations. Administrators can manually increase replicas and add anti-affinity through the installed ClusterServiceVersion (CSV), then create a PDB separately, following `deployments/gpu-operator/templates/poddisruptionbudget.yaml`.

## Configure DCGM Exporter

Upgrade the ClusterPolicy and GPUCluster CRDs before applying the new fields
to an existing installation. The default Helm pre-upgrade hook updates both
schemas. Follow the chart's `--disable-openapi-validation` guidance for that
upgrade. If the hook is disabled or you apply a CR directly, install the
matching CRDs first so the API server retains nested exporter settings.

GPU Operator requires DCGM Exporter 4.10.0 or later for YAML overrides. It recognizes supported release tags and the published 4.10.0 digest. DCGM Exporter 4.9.0 can read its own YAML file. GPU Operator configures that image through its legacy settings.

For the settings inside the YAML, see the [configuration example shipped with DCGM Exporter 4.10.0](https://github.com/NVIDIA/dcgm-exporter/blob/4.10.0/etc/config.yaml).

Put exporter YAML under `dcgmExporter.config` in Helm values or `spec.dcgmExporter.config` in either ClusterPolicy or GPUCluster. For example, set the exporter log format and level with these Helm values.

```yaml
dcgmExporter:
  config:
    observability:
      logs:
        format: json
        level: debug
```

You can also set `config.configMap` to the name and key of a YAML mapping in an immutable ConfigMap in the GPU Operator namespace. Choose one source for exporter YAML. A ConfigMap reference and direct exporter keys cannot be used together. Give write access to referenced ConfigMaps only to administrators you trust to configure the exporter.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: dcgm-exporter-config-v1
  namespace: gpu-operator
immutable: true
data:
  dcgm-exporter.yaml: |
    observability:
      logs:
        format: json
        level: debug
```

Select the ConfigMap in either custom resource. In Helm values, use the same `dcgmExporter` block at the top level.

```yaml
spec:
  dcgmExporter:
    config:
      configMap:
        name: dcgm-exporter-config-v1
        key: dcgm-exporter.yaml
```

The Operator fills in defaults, merges maps by key, and replaces lists. Supply one `metrics` entry with a `name` and either a CSV `file` or a nonempty `fields` list. Omit `every` to use the default collection interval. For example, these Helm values collect two metrics every 15 seconds. The `every` field sets how often the exporter collects metrics. The ServiceMonitor interval controls how often Prometheus scrapes them.

```yaml
dcgmExporter:
  config:
    metrics:
      - name: default
        every: 15s
        fields:
          - name: DCGM_FI_DEV_GPU_TEMP_CELSIUS
            prometheus_type: gauge
            help: GPU temperature in degrees Celsius.
          - name: DCGM_FI_DEV_GPU_UTIL_RATIO
            prometheus_type: gauge
            help: GPU utilization as a ratio.
```

The Operator projects the merged YAML from a Pod-template annotation into `/etc/dcgm-exporter/operator/config/dcgm-exporter.yaml`. The final YAML counts toward Kubernetes' 256 KiB total limit for Pod annotations, even when the input comes from a ConfigMap. Keep credentials in Secrets. To revise a ConfigMap, create it under a new name and update the reference. A change to the generated YAML updates the DaemonSet Pod template. If the DaemonSet uses `OnDelete`, replace its Pods to pick up the new template.

### Managed settings and legacy inputs

The Operator owns the file selector, the YAML `version` field, the single Prometheus endpoint on wildcard port 9400, and the HTTP health listener on port 9401. It also supplies the paths and settings that match its mounts and managed integrations. If an override conflicts with a required setting, the Operator warns and keeps the required value. Set supported exporter options through the YAML or compatible exporter flags and environment variables. Use `config` for exporter YAML and leave `--config-file` and `DCGM_EXPORTER_CONFIG_FILE` to the Operator.

- For ClusterPolicy, set `dcgmExporter.rbac.readPods: true` to grant Pod read access when configuring `config.sources.kubernetes.pod_uid` or `config.sources.kubernetes.pod_labels`. Exporter YAML alone grants no Kubernetes permissions. If a new configuration fails preflight, the Operator keeps the previous exporter workload and its access grants. GPUCluster supplies DRA settings and the access its workload attribution uses.
- For HPC jobs, enable `dcgmExporter.hpcJobMapping` and set its directory to have the Operator mount the host directory. The Operator supplies the corresponding exporter mapping path.
- When the Operator manages standalone DCGM, the exporter defaults to `nvidia-dcgm:5555` for ClusterPolicy or `nvidia-dcgm-dra:5555` for GPUCluster. Set `config.sources.dcgm.hostengine` to scrape a different host engine while keeping the Operator-managed DCGM service running. A host-engine flag or environment variable continues to take precedence. Use `dcgmExporter.hostNetwork: true` for a loopback address in YAML or an address that expands to loopback at Pod startup. A literal loopback address in a flag or environment variable enables host networking automatically and exposes the metrics listener on port 9400 of the node.

Before changing the exporter workload or its access grants, the Operator
checks the source mapping, referenced resources, and settings that need
Operator-managed wiring. With DCGM Exporter 4.10.0 or later, the Operator checks
that each selected CSV ConfigMap in its namespace exists and contains the
expected key before rollout. Legacy images retain the previous mount behavior. The selected exporter validates its YAML schema. To validate the effective file in an environment with the same
mounts, run `dcgm-exporter config validate /etc/dcgm-exporter/operator/config/dcgm-exporter.yaml`.
The command checks configuration and local files. A running exporter verifies
GPU and network access.

Legacy `config.name` still selects a ConfigMap with a `dcgm-metrics.csv` key.
These Helm values create that ConfigMap for an older exporter.

```yaml
dcgmExporter:
  version: "4.9.0"
  config:
    name: custom-dcgm-exporter-metrics
    create: true
    data: |-
      DCGM_FI_DEV_SM_CLOCK_HERTZ, gauge, SM clock frequency (in Hz).
```

Helm creates the ConfigMap and passes its name to the custom resource. The Operator mounts the CSV at `/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv`. Update any explicit collector option still using the former `/etc/dcgm-exporter/dcgm-metrics.csv` path. The legacy CSV settings can be used with unrelated exporter options, such as log settings. If the exporter YAML selects a different metrics source, the Operator warns and keeps the mounted CSV. To switch to inline fields, remove the legacy CSV keys and clear any
`--collectors`, `-f`, or `DCGM_EXPORTER_COLLECTORS` overrides. Clear any
`--configmap-data`, `-m`, or `DCGM_EXPORTER_CONFIGMAP_DATA` source override
as well, then set `metrics[0].fields`.

The legacy fields `enablePodUID`, `enablePodLabels`, and `podLabelAllowlistRegex` retain their behavior. Enabling Pod UID or labels continues to grant the required Pod access. With DCGM Exporter 4.10.0 or later, the Operator logs a deprecation warning if you explicitly set legacy CSV or Pod metadata settings. In exporter YAML, use `sources.kubernetes.pod_uid`, `sources.kubernetes.pod_labels.enabled`, and `sources.kubernetes.pod_labels.allow`, with the ClusterPolicy RBAC opt-in when needed.

### Roll back to an older exporter

Remove the exporter YAML overrides in the same update as the image change. Restore any legacy CSV and Pod metadata settings you still use. If you run a standalone DCGM host engine, choose a version compatible with the older exporter.

## Product Documentation
For information on platform support and getting started, visit the official documentation [repository](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/overview.html).


## Roadmap

- Support the latest NVIDIA Data Center GPUs, systems, and drivers.
- Support RHEL 10.
- Support KubeVirt with Ubuntu 24.04.
- Promote the [NVIDIADriver](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/gpu-driver-configuration.html) CRD to General Availability (GA).
- Integrate [NVIDIA’s DRA Driver for GPUs](https://github.com/NVIDIA/k8s-dra-driver-gpu) as a managed component of the GPU Operator.

## Webinar
[How to easily use GPUs on Kubernetes](https://info.nvidia.com/how-to-use-gpus-on-kubernetes-webinar.html)

## Contributions
[Read the document on contributions](CONTRIBUTING.md). 
Contributions must adhere to the [Code of Conduct](CODE_OF_CONDUCT.md).

## Support and Getting Help
Please start [a discussion on the GitHub project](https://github.com/NVIDIA/gpu-operator/discussions) for any questions. You can also join our [community Slack](https://inviter.co/dsx-ai-factory). Your feedback is appreciated.

- **Slack channel:** `#gpu-operator` in the DSX AI Factory workspace
- **Mailing list:** [gpu-operator@dsxaifactory.com](https://groups.google.com/a/dsxaifactory.com/g/gpu-operator) for announcements and meeting invites
- **Community meeting:** monthly, public and recorded. Time, notes and recordings: [DSX AI Factory communities](https://github.com/dsx-ai-factory/community/blob/main/communities/README.md#nvidia-gpu-operator)
