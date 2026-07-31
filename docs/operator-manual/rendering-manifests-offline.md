# Rendering Manifests Offline

`argocd app render` renders an Application's Kubernetes manifests fully offline
— with no argocd-server and no argocd-repo-server — so a CI pipeline can
compare a proposed change against a live cluster without touching the Argo CD
control plane:

```shell
argocd app render --file myapp.yaml | kubectl diff -f -
```

The command supports:

- Helm and Kustomize sources
- Multi-source Applications (`spec.sources[]`), including `$ref/...` value
  file references across sources
- Helm `valueFiles`, inline `values`, `valuesObject`, `parameters`, and
  `fileParameters`
- Config Management Plugins, opt-in via `--enable-cmp`

## Credentials

Credentials for private git, helm, and OCI repositories are resolved in a
strict priority order:

1. `--repo-creds <path>` — a local YAML file (recommended for CI).
2. `argocd-cm` and repository-typed Secrets in the `--argocd-namespace`
   (default `argocd`) of the active kubeconfig context.
3. If neither source has a match, the CLI attempts an unauthenticated fetch.

### Credentials file format

The `--repo-creds` file has two top-level lists — `repositories` and
`repositoryCredentials` — matching the `Repository` and `RepoCreds` shapes
Argo CD uses internally:

```yaml
repositories:
  - repo: https://github.com/example/private.git
    username: alice
    password: ghp_xxxxxxxxxxxxxxxxxx
    type: git
  - repo: https://charts.example.com
    type: helm
    username: helm-reader
    password: helm-token

repositoryCredentials:
  - url: https://github.com/example
    username: default
    password: ghp_default_token
```

Repository-level fields always take precedence over `repositoryCredentials`
entries.  `repositoryCredentials` uses longest-prefix matching against the
repo URL — the entry with the longest URL prefix wins, mirroring how
`argocd-repo-server` resolves credential templates at runtime.

> [!NOTE]
> The kubeconfig fallback reads Secrets labelled
> `argocd.argoproj.io/secret-type=repository` and
> `argocd.argoproj.io/secret-type=repo-creds` from the Argo CD namespace of
> the current kubeconfig context.  If no kubeconfig is discoverable, the
> fallback is a silent no-op.

## AppProject validation

`argocd app render` does **not** validate the Application against an
AppProject by default.  Pass `--project-file <path>` with a local AppProject
YAML to enable validation.  When `--project-file` is omitted a warning is
printed to stderr so CI logs make the tradeoff visible.

## Multi-source Applications

Multi-source Applications are rendered by cloning every source with a `path`
into its own tempdir, resolving `$ref/...` references via a shared
`TempPaths` directory keyed by normalised repo URL, and invoking the
reposerver's exported `GenerateManifests` for each renderable source in
order.

The final output is a stable sort by `(namespace, apiVersion, kind, name)`
followed by `---`-delimited YAML documents — so re-running against the same
inputs produces byte-identical output, which is a hard requirement for
`kubectl diff` to be useful.

## Config Management Plugins

CMPs run untrusted binaries, so plugin execution is opt-in via
`--enable-cmp`.  When the flag is set and a source declares
`spec.source.plugin`, the CLI:

1. Locates `plugin.yaml` inside the source's app directory.
2. Loads it via the same `cmpserver/plugin.ReadPluginConfig` used by the
   sidecar.
3. Executes the plugin's `spec.init.command` (if any) then
   `spec.generate.command` locally via `cmpserver/plugin.RunLocal`.
4. Splits the plugin's YAML output via `SplitYAMLToString` — identical to
   the sidecar's post-processing.

> [!WARNING]
> Sidecar-only CMPs (those distributed as a container image rather than a
> local binary) are **not** supported.  `argocd app render` executes the
> plugin's commands as-is on the host running the CLI — the binaries must
> be on `PATH`.

## Known limitations

- **Sidecar-only plugins** are not supported (see above).
- **Secret data is emitted faithfully** — unlike `argocd app diff`, the
  offline renderer does not strip Secret `data`.  Be careful piping the
  output anywhere it may be persisted (build logs, artifacts).
- **`--values-file` targets the first Helm source** in a multi-source
  Application.  For per-source overrides use `spec.sources[N].helm.valueFiles`
  directly.
- **AppProject validation is off by default.**  A restricted project's
  `sourceRepos` constraints are only enforced when `--project-file` is
  supplied.
- **Signature verification is not performed.**  The offline renderer skips
  GPG / source integrity checks that `argocd-repo-server` runs in
  production.

## CI example

```yaml
# .github/workflows/manifest-diff.yml
name: manifest-diff
on: [pull_request]
jobs:
  diff:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Install argocd CLI
        run: |
          curl -sSL -o /usr/local/bin/argocd \
            https://github.com/argoproj/argo-cd/releases/latest/download/argocd-linux-amd64
          chmod +x /usr/local/bin/argocd
      - name: Configure kubectl
        uses: azure/setup-kubectl@v4
      - name: Diff manifests
        env:
          KUBECONFIG: ${{ secrets.KUBECONFIG }}
        run: |
          argocd app render \
            --file apps/myapp.yaml \
            --repo-creds .ci/creds.yaml \
          | kubectl diff -f -
```
