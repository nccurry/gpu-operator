# Set the security context for the managed DCGM Exporter

Omit `dcgmExporter.securityContext` in the GPU Operator Helm values to keep the
privileged exporter default. A supplied value replaces the entire container
security context. An empty object (`{}`) also removes privileged mode. This
setting changes the exporter container in either `ClusterPolicy` or
`GPUCluster`. The `ClusterPolicy` exporter Pod still has a privileged validation
init container.

## Run the exporter with fewer privileges

Use this example when the Operator manages a separate DCGM host engine. The host
engine collects GPU metrics. The exporter connects to it and serves those
metrics to Prometheus.

```yaml
dcgm:
  enabled: true

dcgmExporter:
  securityContext:
    privileged: false
    runAsUser: 0
    allowPrivilegeEscalation: false
    capabilities:
      drop: ["ALL"]
```

The example keeps UID 0 so the exporter can still connect to a root-owned
kubelet pod-resources socket when its permissions allow it. The exporter uses
that socket to attach workload labels to GPU metrics. If you choose a non-root
UID, make sure that UID can connect to the socket.

Check that `/metrics` still includes the counters and workload labels you rely
on. With embedded DCGM, dropping `SYS_ADMIN` can make GPU profiling counters
(`DCGM_FI_PROF_*`) unavailable. If you use MIG, check device access and the
counters you use on your nodes. For a non-root exporter with `webConfig`, set
`daemonsets.podSecurityContext.fsGroup` to a group allowed by your cluster so the
exporter can read the web configuration Secret.

See the [DCGM profiling requirements](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/feature-overview.html)
and the [GPU Operator chart settings](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html#common-chart-customization-options).
