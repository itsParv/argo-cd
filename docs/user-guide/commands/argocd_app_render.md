# `argocd app render` Command Reference

## argocd app render

Render an application's manifests locally without a running ArgoCD server

### Synopsis

Render an application's manifests fully offline using ArgoCD's rendering pipeline.

The command reads one or more Application manifests from local files and renders the same
manifests that 'argocd app manifests' would produce against a live server, but without
requiring an ArgoCD API server or repo-server. Repository credentials are read from ArgoCD's
secret store, git sources are cloned at their target revision, and Helm/Kustomize sources are
rendered in-process.

The output is a multi-document YAML stream that can be piped directly into 'kubectl diff':

    argocd app render -f my-app.yaml --secrets-dir ./exported-secrets | kubectl diff -f -

Credentials are resolved either from a directory of exported ArgoCD secrets (--secrets-dir,
preferred) or from a live cluster via the current kubeconfig context.

Note: rendered Secret manifests are printed with their data intact (so 'kubectl diff' is
meaningful). Handle the output accordingly. Config Management Plugin (CMP) sources are not
supported offline.

```
argocd app render [flags]
```

### Examples

```
  # Render an app using credentials exported from the cluster
  argocd app render -f my-app.yaml --secrets-dir ./secrets

  # Render an app reading credentials from the live cluster and diff against it
  argocd app render -f my-app.yaml -n argocd | kubectl diff -f -

  # Pin the Kubernetes version used by Helm .Capabilities
  argocd app render -f my-app.yaml --secrets-dir ./secrets --kube-version 1.30.0
```

### Options

```
      --api-versions strings      Comma-separated list of Kubernetes API versions reported to Helm .Capabilities.
  -n, --argocd-namespace string   Namespace where ArgoCD is installed (holds argocd-cm, argocd-secret and repository secrets). (default "argocd")
      --context string            Kubeconfig context to use. Only used when --secrets-dir is empty.
  -f, --file stringArray          Path to an Application manifest to render. May be repeated to render multiple applications.
  -h, --help                      help for render
      --kube-version string       Kubernetes version reported to Helm .Capabilities and Kustomize. Defaults to the tooling default.
      --kubeconfig string         Path to a kubeconfig used to read ArgoCD credentials from a live cluster. Only used when --secrets-dir is empty.
  -o, --output string             Output format. One of: yaml|json. (default "yaml")
      --project string            Override the project used for repository credential resolution. Defaults to the application's spec.project.
      --secrets-dir string        Directory (or file) of exported ArgoCD Secrets/ConfigMaps used to resolve repository credentials. Preferred over --kubeconfig when set.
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

