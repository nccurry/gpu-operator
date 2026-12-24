# Authenticated DCGM Exporter scrapes

## Install

Install the ServiceMonitor CRD and configure Prometheus to select the Operator's
ServiceMonitor. Use DCGM Exporter 4.10 or later. Its metrics listener on port
9400 can serve HTTPS while kubelet checks health over HTTP on port 9401.
Without the ServiceMonitor CRD the Operator skips monitor creation.

Create two Secrets in the Operator namespace before enabling authentication.

- `exporter-web` holds `tls.crt`, `tls.key` and an exporter-toolkit file named
  `web.yaml`. Use a certificate with a DNS name that matches `serverName` below.
  Put the server certificate chain and private key in this Secret.
- `prometheus-login` holds `username`, `password` and the public `ca.crt` for
  a private CA. Use the username `reader` and its password without a trailing
  newline. Keep client passwords and mTLS private keys out of `exporter-web`.
  Kubelet mounts every key in that Secret into the exporter.

Example `web.yaml` for the server Secret, with a bcrypt hash of the client password:

```yaml
tls_server_config:
  cert_file: /etc/dcgm-exporter/operator/web-config/tls.crt
  key_file: /etc/dcgm-exporter/operator/web-config/tls.key
basic_auth_users:
  reader: "<bcrypt hash>"
```

Use the following Helm values, or place the same `dcgmExporter` block under
`spec` in a ClusterPolicy or GPUCluster. Replace the example DNS name.

```yaml
dcgmExporter:
  webConfig:
    name: exporter-web
    key: web.yaml
  serviceMonitor:
    enabled: true
    scheme: https
    basicAuth:
      username: {name: prometheus-login, key: username}
      password: {name: prometheus-login, key: password}
    tlsConfig:
      serverName: exporter.example.com
      ca:
        secret: {name: prometheus-login, key: ca.crt}
```

The Operator references existing Secrets. Keep passwords out of Helm values
and custom resources. Limit edit access to administrators trusted with Secrets
in the Operator namespace. For an external scraper set `serviceMonitor.enabled`
to `false` and configure its HTTPS credentials separately. Annotation-based
scrapers do not inherit ServiceMonitor settings.

## Upgrade

Update the Operator and its CRDs to versions supporting these fields before
setting them. With an enabled monitor, specify `scheme` whenever you supply
`webConfig`. The Operator cannot infer the protocol from the Secret. Existing
plain HTTP installations without a web Secret need no change.

Use HTTPS for Basic Auth before upgrading from exporter 4.10 to 4.11.
The managed monitor requires it on both versions. The 4.11 server also
requires it by default. Keep the same Secret references during the image
upgrade. When changing protocols, restart the exporter and expect possible
scrape gaps while Pods switch. Remove conflicting `--web-config-file` overrides.

## Rotate credentials

1. Add a second user and bcrypt hash to the server Secret. Leave the old
   user active. Wait for every exporter to accept both logins over verified TLS.
2. Create a new client Secret. Switch both Basic Auth selectors together and
   update the CA reference if retiring the original Secret. Changing client
   selectors alone leaves the exporter Pod template unchanged.
3. Verify fresh GPU samples from every target on every Prometheus replica.
   Remove the old server user and verify that the old login returns HTTP 401.
   Retire unused client Secrets when they are no longer needed for rollback.

Kubelet projects Secret changes and Prometheus reloads independently. When
rotating the CA, distribute trust for both CAs before changing the server
certificate. Remove the old CA after every scrape client has switched.

## Roll back

For an image rollback from 4.11 to 4.10, retain the HTTPS settings and remove
any exporter configuration keys unsupported by 4.10. For a credential rollback,
restore the previous server user before switching both client selectors back.
Helm rollback does not restore externally managed Secret contents.

Before moving to an Operator without these fields or an exporter older than
4.10, arrange separate protection for the metrics endpoint. Older Operators
can ignore the fields. The current Operator rejects `webConfig` on pre-4.10
images because their probes share the metrics port. Restore compatible server
and scraper settings together before removing the managed configuration.

After each change, verify that anonymous requests return HTTP 401, the
intended login succeeds and Prometheus reports fresh GPU samples. Successful
health probes alone do not verify authentication or scraping.
