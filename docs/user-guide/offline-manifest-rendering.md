# Offline Manifest Rendering

`argocd app manifests --offline` renders an Application's manifests locally
from a YAML file on disk, without contacting an Argo CD API server or
reposerver. It is intended for CI pipelines that want to validate or diff
manifests before a PR is merged, using the same rendering pipeline Argo CD
itself would use at sync time.

Implemented per proposal #28942.

> [!NOTE]
> Output is byte-compatible with what `argocd app manifests` produces
> online, because both call the same `reposerver/repository.GenerateManifests`
> function. Anything you can pipe the online output into (for example
> `kubectl diff -f -`) also works with the offline output.

## When to use it

* **CI validation** — Run in a fresh container after a PR modifies an
  Application YAML or a chart, to confirm the change produces the manifests
  you expect.
* **`kubectl diff` previews** — Pipe the output directly into `kubectl diff`
  against a target cluster to preview the impact of merging a change.
* **Air-gapped environments** — Render Applications without needing an
  Argo CD control plane at all.

## Prerequisites

Since rendering happens on the local machine, you must supply everything the
reposerver would normally fetch:

1. A pre-cloned working copy of every source repository referenced by the
   Application (this command does not clone; you can use `git clone` in a
   prior CI step).
2. (Optional) A credentials file for any private Helm or OCI dependencies
   that will be pulled during templating.

## Usage

```bash
argocd app manifests --offline \
  --file app.yaml \
  --local-repo https://github.com/my-org/charts.git=./charts-checkout \
  --local-repo https://github.com/my-org/values.git=./values-checkout \
  --repo-creds ./repo-creds.yaml \
  | kubectl diff -f -
```

### Flags

| Flag | Description |
| --- | --- |
| `--offline` | Enable offline mode. Bypasses the API server and reposerver entirely. |
| `-f, --file` | Path to an Application YAML file on disk. Required with `--offline`. |
| `--local-repo <repoURL>=<path>` | Map each `spec.source.repoURL` to a local checkout. Repeat for each source. |
| `--repo-creds` | Path to a credentials file (see below). Optional. |
| `--revision` | Overrides `spec.source.targetRevision` for single-source Applications. |

### Multi-source Applications

Multi-source Applications work without any additional flags. Every entry in
`spec.sources` must have a corresponding `--local-repo` mapping. Ref
sources (`spec.sources[i].ref`) that contribute value files to other sources
are resolved automatically; ref-only sources emit no manifests of their own.

```bash
argocd app manifests --offline \
  --file multi-source-app.yaml \
  --local-repo https://github.com/my-org/charts.git=./charts \
  --local-repo https://github.com/my-org/values.git=./values
```

### Helm value files and inline overrides

`spec.source.helm.values`, `valuesObject`, `valueFiles` (including
`$ref`-prefixed cross-source file references), `parameters`, and
`fileParameters` are all honored — they flow through the same
`GenerateManifests` path used by the live reposerver.

### Kustomize

`spec.source.kustomize.*` overrides (namePrefix, nameSuffix, images, common
labels/annotations, etc.) are honored identically to online rendering.

## Credentials file format

`--repo-creds` autodetects two formats:

### 1. ArgoCD Secret YAML

The exact format produced by
`kubectl get secret -n argocd -l 'argocd.argoproj.io/secret-type in (repository,repo-creds)' -o yaml`.
Values under `data` are base64-decoded on read. Documents that are not
repository/repo-creds Secrets are ignored, so you can pipe an entire
namespace's secrets export in.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: repo-private
  labels:
    argocd.argoproj.io/secret-type: repository
data:
  url: aHR0cHM6Ly9naXRodWIuY29tL215LW9yZy9wcml2YXRlLmdpdA==
  username: YWxpY2U=
  password: aHVudGVyMg==
```

### 2. Slim YAML

For hand-authored credentials in Vault-like systems:

```yaml
repositories:
  - url: https://github.com/my-org/private.git
    username: alice
    password: hunter2
  - url: oci://ghcr.io/my-org/chart
    username: bob
    password: swordfish
```

> [!WARNING]
> The credentials file is read from disk in plaintext. Store it in your CI
> secret store and delete it before job completion. Never commit it to
> git.

## CI example (GitHub Actions)

```yaml
- uses: actions/checkout@v4
  with:
    path: repo

- name: Fetch chart repo referenced by the Application
  run: git clone https://github.com/my-org/charts.git charts-checkout

- name: Render manifests offline
  run: |
    argocd app manifests --offline \
      --file repo/apps/my-app.yaml \
      --local-repo https://github.com/my-org/charts.git=$PWD/charts-checkout \
      > rendered.yaml

- name: Diff against target cluster
  env:
    KUBECONFIG: ${{ secrets.KUBECONFIG }}
  run: kubectl diff -f rendered.yaml || true
```

## Limitations

* `--offline` does not perform git operations. Every referenced repository
  must be provided via `--local-repo`; missing mappings fail fast with a
  message listing exactly which repoURLs need to be supplied.
* Config Management Plugins that require the reposerver's sidecar container
  are not supported in offline mode. Native Helm, Kustomize, plain YAML
  directories, and Jsonnet all work.
* `resource-tracking` labels/annotations (`app.kubernetes.io/instance` or
  the `argocd.argoproj.io/tracking-id` annotation) are not applied in
  offline mode, so the output is well-suited for `kubectl diff` but not for
  round-tripping into an already-managed cluster via `kubectl apply`.
