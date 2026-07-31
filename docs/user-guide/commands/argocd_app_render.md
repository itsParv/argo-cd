# `argocd app render` Command Reference

## argocd app render

Render an application's manifests locally, without a running Argo CD

### Synopsis

Render the manifests for an Application defined in a local YAML file without contacting a
running Argo CD API server or repo-server. Repositories are cloned locally and rendered through Argo CD's
own rendering pipeline, so the output is identical to what "argocd app manifests" returns against a live
server. The result is a valid multi-document YAML stream suitable for piping into "kubectl diff -f -".

When a kubeconfig for the cluster running Argo CD is reachable, repository credentials are resolved from
the Argo CD secret store (the "argocd" namespace). For a fully hermetic CI environment, pass --offline
together with per-repo credentials via flags/env instead.

```
argocd app render [flags]
```

### Examples

```
  # Render an application defined in a local file
  argocd app render --file app.yaml

  # Pipe the rendered manifests straight into kubectl diff
  argocd app render --file app.yaml | kubectl diff -f -

  # Render fully offline (no cluster access) with credentials for a private repo
  argocd app render --file app.yaml --offline --username "$GIT_USER" --password "$GIT_TOKEN"

  # Render only a single source of a multi-source application (1-based)
  argocd app render --file app.yaml --source-position 1
```

### Options

```
      --api-versions stringArray       Kubernetes API versions used for capability-aware rendering (repeatable)
      --as string                      Username to impersonate for the operation
      --as-group stringArray           Group to impersonate for the operation, this flag can be repeated to specify multiple groups.
      --as-uid string                  UID to impersonate for the operation
      --certificate-authority string   Path to a cert file for the certificate authority
      --client-certificate string      Path to a client certificate file for TLS
      --client-key string              Path to a client key file for TLS
      --cluster string                 The name of the kubeconfig cluster to use
      --context string                 The name of the kubeconfig context to use
      --disable-compression            If true, opt-out of response compression for all requests to the server
  -f, --file string                    Path to a YAML file (or '-' for stdin) containing the Application to render
  -h, --help                           help for render
      --insecure                       Skip server certificate and host key verification for the cloned repositories
      --insecure-skip-tls-verify       If true, the server's certificate will not be checked for validity. This will make your HTTPS connections insecure
      --kube-version string            Kubernetes version used for capability-aware rendering (e.g. Helm .Capabilities)
      --kubeconfig string              Path to a kube config. Only required if out-of-cluster
  -n, --namespace string               If present, the namespace scope for this CLI request
      --offline                        Do not contact the cluster; resolve credentials and settings from flags/defaults only
  -o, --output string                  Output format. One of: yaml|json (default "yaml")
      --password string                Password/token for private repositories (overrides credentials from the Argo CD secret store)
      --proxy-url string               If provided, this URL will be used to connect via proxy
      --request-timeout string         The length of time to wait before giving up on a single server request. Non-zero values should contain a corresponding time unit (e.g. 1s, 2m, 3h). A value of zero means don't timeout requests. (default "0")
      --revision stringArray           Override the target revision for the source at the same position (repeatable for multi-source apps)
      --server string                  The address and port of the Kubernetes API server
      --source-position int            Render only the source at this 1-based position (0 renders all sources)
      --ssh-key-file string            Path to an SSH private key file for private repositories
      --tls-server-name string         If provided, this name will be used to validate server certificate. If this is not provided, hostname used to contact the server is used.
      --token string                   Bearer token for authentication to the API server
      --user string                    The name of the kubeconfig user to use
      --username string                Username for private repositories (overrides credentials from the Argo CD secret store)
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
      --server-crt string               Server certificate file
      --server-name string              Name of the Argo CD API server; set this or the ARGOCD_SERVER_NAME environment variable when the server's name label differs from the default, for example when installing via the Helm chart (default "argocd-server")
```

### SEE ALSO

* [argocd app](argocd_app.md)	 - Manage applications

