# `argocd app render` Command Reference

## argocd app render

Render an Application's manifests offline

### Synopsis

Render an Application's Kubernetes manifests fully offline.

This command reads an Application spec from a local YAML file and produces
the same manifests that argocd-repo-server would render — without needing a
running Argo CD control plane. It is intended for CI use, particularly:

  argocd app render --file app.yaml | kubectl diff -f -

Credentials for private git and helm repositories are resolved from a
local YAML file (--repo-creds) first, then from argocd-cm and argocd-secret
in the specified namespace of the active kubeconfig context (--argocd-namespace)
as a fallback.

Multi-source Applications, Helm valueFiles, inline values, valuesObject,
parameters, fileParameters, and $ref/... references from another source are
all supported.

```
argocd app render [flags]
```

### Examples

```
  # Render an Application to stdout as YAML
  argocd app render --file myapp.yaml

  # Diff a rendered Application against a live cluster
  argocd app render --file myapp.yaml | kubectl diff -f -

  # Render using credentials from a local YAML file
  argocd app render --file myapp.yaml --repo-creds ./creds.yaml

  # Enable Config Management Plugin execution
  argocd app render --file myapp.yaml --enable-cmp
```

### Options

```
      --api-versions strings      API versions to advertise to helm (repeatable, e.g. apps/v1/Deployment)
      --argocd-namespace string   Namespace to read argocd-cm and argocd-secret from when --repo-creds is not set (default "argocd")
      --enable-cmp                Enable Config Management Plugin execution (runs plugin binaries locally)
      --file string               Filename or URL to a YAML file containing an Application manifest (required)
  -h, --help                      help for render
      --kube-version string       Kubernetes server version to advertise to helm/kustomize (e.g. v1.28.0)
      --local-repo-root string    Path to a local repository checkout to use instead of cloning; only valid for single-source Applications
  -o, --output string             Output format: yaml|json (default "yaml")
      --project-file string       Path to a local YAML file containing the AppProject for validation (optional)
      --repo-creds string         Path to a local YAML file with repository credentials (see docs/operator-manual/rendering-manifests-offline.md)
      --revision string           Revision override applied to every source that does not pin one explicitly
      --values-file stringArray   Extra Helm values files to inject into the first Helm source (repeatable)
```

### Options inherited from parent commands

```
      --argocd-context string           The name of the Argo-CD server context to use
      --auth-token string               Authentication token; set this or the ARGOCD_AUTH_TOKEN environment variable
      --client-crt string               Client certificate file
      --client-crt-key string           Client certificate key file
      --config string                   Path to Argo CD config (default "/home/user/.config/argocd/config")
      --controller-name string          Name of the Argo CD Application controller; set this or the ARGOCD_APPLICATION_CONTROLLER_NAME environment variable when the controller's name label differs from the default, for example when installing via the Helm chart (default "argocd-application-controller")
      --core                            If set to true then CLI talks directly to Kubernetes instead of talking to Argo CD API server
      --grpc-web                        Enables gRPC-web protocol. Useful if Argo CD server is behind proxy which does not support HTTP2.
      --grpc-web-root-path string       Enables gRPC-web protocol. Useful if Argo CD server is behind proxy which does not support HTTP2. Set web root.
  -H, --header strings                  Sets additional header to all requests made by Argo CD CLI. (Can be repeated multiple times to add multiple headers, also supports comma separated headers)
      --http-retry-max int              Maximum number of retries to establish http connection to Argo CD server
      --insecure                        Skip server certificate and domain verification
      --kube-context string             Directs the command to the given kube-context
      --logformat string                Set the logging format. One of: json|text (default "json")
      --loglevel string                 Set the logging level. One of: debug|info|warn|error (default "info")
      --plaintext                       Disable TLS
      --port-forward                    Connect to a random argocd-server port using port forwarding
      --port-forward-namespace string   Namespace name which should be used for port forwarding
      --prompts-enabled                 Force optional interactive prompts to be enabled or disabled, overriding local configuration. If not specified, the local configuration value will be used, which is false by default.
      --redis-compress string           Enable this if the application controller is configured with redis compression enabled. (possible values: gzip, none) (default "gzip")
      --redis-haproxy-name string       Name of the Redis HA Proxy; set this or the ARGOCD_REDIS_HAPROXY_NAME environment variable when the HA Proxy's name label differs from the default, for example when installing via the Helm chart (default "argocd-redis-ha-haproxy")
      --redis-name string               Name of the Redis deployment; set this or the ARGOCD_REDIS_NAME environment variable when the Redis's name label differs from the default, for example when installing via the Helm chart (default "argocd-redis")
      --repo-server-name string         Name of the Argo CD Repo server; set this or the ARGOCD_REPO_SERVER_NAME environment variable when the server's name label differs from the default, for example when installing via the Helm chart (default "argocd-repo-server")
      --server string                   Argo CD server address
      --server-crt string               Server certificate file
      --server-name string              Name of the Argo CD API server; set this or the ARGOCD_SERVER_NAME environment variable when the server's name label differs from the default, for example when installing via the Helm chart (default "argocd-server")
```

### SEE ALSO

* [argocd app](argocd_app.md)	 - Manage applications

