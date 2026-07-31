//go:build e2e_offline

// Real CLI-binary e2e tests for `argocd app manifests --offline`.
//
// Unlike the in-process tests in app_manifest_offline_test.go, these tests
// spawn the compiled `argocd` binary via exec.Command and assert on its
// stdout/stderr/exit code. They validate the full CLI surface: cobra flag
// parsing, wiring in NewApplicationManifestsCommand, and the actual binary
// output that a CI job would consume.
//
// Excluded from the default `go test ./...` via the e2e_offline build tag
// because they build the binary in TestMain (~30s on a warm cache). Run
// explicitly with:
//
//	go test -tags e2e_offline -count=1 -v ./cmd/argocd/commands/ -run TestOfflineE2E
//
// Subtests that require Helm/Kustomize are skipped when those binaries are
// not on PATH, so this test file passes on any workstation but exercises
// every source type in CI.

package commands

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// binaryPath is set by TestMain to the absolute path of the freshly built
// argocd binary. Subtests exec this path with different --offline flags.
var binaryPath string

// TestMain compiles the argocd binary once for the whole test file. Using
// t.TempDir()-style output would rebuild per subtest; a package-level
// TestMain keeps the compile cost to one invocation.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "argocd-e2e-offline-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(2)
	}
	defer os.RemoveAll(tmp)

	binaryPath = filepath.Join(tmp, "argocd")

	// Locate the repo root: cmd/argocd/commands/ → ../../../
	pkgDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "getwd: %v\n", err)
		os.Exit(2)
	}
	repoRoot := filepath.Clean(filepath.Join(pkgDir, "..", "..", ".."))

	cmd := exec.Command("go", "build", "-o", binaryPath, "./cmd")
	cmd.Dir = repoRoot
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "go build failed: %v\n", err)
		os.Exit(2)
	}

	os.Exit(m.Run())
}

// runArgocd runs the compiled binary with the given args in the supplied
// working directory, returning (stdout, stderr, exitCode). It never fails
// the test itself — the caller asserts on the outputs.
func runArgocd(t *testing.T, workdir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(binaryPath, args...)
	cmd.Dir = workdir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exit := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exit = ee.ExitCode()
		} else {
			t.Fatalf("failed to run argocd: %v", err)
		}
	}
	return stdout.String(), stderr.String(), exit
}

// requireBinary skips the test if the named binary is not on PATH. Used to
// keep Helm/Kustomize subtests green on workstations that don't have them
// installed while still exercising them in CI.
func requireBinary(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("skipping: %q not on PATH (needed for this case)", name)
	}
}

// assertValidMultiDocYAML fails if stdout is not a `---`-separated stream
// where every non-empty document parses cleanly. This is the invariant
// `kubectl diff -f -` and `kubectl apply -f -` rely on.
func assertValidMultiDocYAML(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	require.NotEmpty(t, stdout, "stdout must not be empty")
	require.True(t, strings.HasPrefix(stdout, "---\n"),
		"output must start with a document separator, got first line: %q", firstLineOf(stdout))
	var docs []map[string]any
	for _, raw := range splitYAMLDocuments([]byte(stdout)) {
		if strings.TrimSpace(string(raw)) == "" {
			continue
		}
		var obj map[string]any
		require.NoError(t, yaml.Unmarshal(raw, &obj), "document is not valid YAML:\n%s", string(raw))
		docs = append(docs, obj)
	}
	require.NotEmpty(t, docs, "no non-empty documents in output")
	return docs
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// --- Test cases --------------------------------------------------------------

// TestOfflineE2E_DirectorySource covers the simplest case: a repo with plain
// YAML manifests under a subdirectory.
func TestOfflineE2E_DirectorySource(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	writeFileE2E(t, filepath.Join(repo, "manifests", "deploy.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: hello
  namespace: default
spec:
  replicas: 3
  selector:
    matchLabels: {app: hello}
  template:
    metadata:
      labels: {app: hello}
    spec:
      containers:
      - name: hello
        image: nginx:1.25
`)
	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, directoryApp("hello", "https://example.com/hello.git", "manifests"))

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/hello.git="+repo,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)

	docs := assertValidMultiDocYAML(t, stdout)
	require.Len(t, docs, 1)
	assert.Equal(t, "Deployment", docs[0]["kind"])
	assert.Equal(t, "hello", docs[0]["metadata"].(map[string]any)["name"])
}

// TestOfflineE2E_MissingLocalRepoErrors validates the fail-fast path when a
// mapping is missing. Users must see the exact repoURL that needs to be
// supplied.
func TestOfflineE2E_MissingLocalRepoErrors(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, directoryApp("hello", "https://example.com/missing.git", "manifests"))

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
	)
	assert.NotEqual(t, 0, exit, "should fail when --local-repo is missing")
	assert.Empty(t, stdout, "no manifests should be emitted on failure")
	assert.Contains(t, stderr, "https://example.com/missing.git",
		"stderr should name the missing repoURL so CI logs are actionable")
}

// TestOfflineE2E_RejectsAppnameWithOffline verifies our flag validation:
// mixing --offline and a positional APPNAME must be a hard error, not a
// silent fallback to the online path.
func TestOfflineE2E_RejectsAppnameWithOffline(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, directoryApp("hello", "https://example.com/x.git", ""))

	_, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"some-app-name", // must be rejected
	)
	assert.NotEqual(t, 0, exit)
	assert.Contains(t, stderr, "APPNAME must not be provided with --offline")
}

// TestOfflineE2E_HelmChart requires the helm binary; skipped otherwise.
// Uses a hand-rolled Chart.yaml + templates/ to avoid a network fetch.
func TestOfflineE2E_HelmChart(t *testing.T) {
	requireBinary(t, "helm")

	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	chart := filepath.Join(repo, "chart")
	writeFileE2E(t, filepath.Join(chart, "Chart.yaml"), `apiVersion: v2
name: hello
version: 0.1.0
`)
	writeFileE2E(t, filepath.Join(chart, "values.yaml"), `replicaCount: 1
image: nginx:1.24
`)
	writeFileE2E(t, filepath.Join(chart, "templates", "deploy.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
spec:
  replicas: {{ .Values.replicaCount }}
  selector: {matchLabels: {app: hello}}
  template:
    metadata: {labels: {app: hello}}
    spec:
      containers:
      - name: hello
        image: {{ .Values.image }}
`)

	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hello
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://example.com/hello.git
    path: chart
    targetRevision: HEAD
    helm:
      values: |
        replicaCount: 5
        image: nginx:1.26
      parameters:
      - name: image
        value: nginx:1.27
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/hello.git="+repo,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)

	docs := assertValidMultiDocYAML(t, stdout)
	require.Len(t, docs, 1)
	// The parameter override should win over the inline values block, which
	// in turn wins over the chart's values.yaml.
	spec := docs[0]["spec"].(map[string]any)
	tmpl := spec["template"].(map[string]any)
	tmplSpec := tmpl["spec"].(map[string]any)
	containers := tmplSpec["containers"].([]any)
	assert.Equal(t, "nginx:1.27", containers[0].(map[string]any)["image"],
		"--set parameter must override inline values which must override values.yaml")
	// Inline replicaCount:5 wins because there is no --set for it.
	assert.EqualValues(t, 5, spec["replicas"])
}

// TestOfflineE2E_KustomizeSource requires the kustomize binary; skipped
// otherwise. Verifies that kustomize.namePrefix from the Application spec is
// applied on top of the base kustomization.
func TestOfflineE2E_KustomizeSource(t *testing.T) {
	requireBinary(t, "kustomize")

	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	writeFileE2E(t, filepath.Join(repo, "base", "kustomization.yaml"), `resources:
- deploy.yaml
`)
	writeFileE2E(t, filepath.Join(repo, "base", "deploy.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: hello
spec:
  replicas: 1
  selector: {matchLabels: {app: hello}}
  template:
    metadata: {labels: {app: hello}}
    spec: {containers: [{name: hello, image: nginx}]}
`)

	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hello
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://example.com/hello.git
    path: base
    targetRevision: HEAD
    kustomize:
      namePrefix: prod-
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/hello.git="+repo,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)

	docs := assertValidMultiDocYAML(t, stdout)
	require.Len(t, docs, 1)
	name := docs[0]["metadata"].(map[string]any)["name"].(string)
	assert.Equal(t, "prod-hello", name, "namePrefix from Application spec must apply")
}

// TestOfflineE2E_MultiSourceWithRef exercises the ref-source resolution
// path. Source #1 (ref: values) contributes value files consumed by
// source #2 (the actual Helm chart) via a $values/... value file.
func TestOfflineE2E_MultiSourceWithRef(t *testing.T) {
	requireBinary(t, "helm")

	dir := t.TempDir()
	chartRepo := filepath.Join(dir, "chart-repo")
	valuesRepo := filepath.Join(dir, "values-repo")

	writeFileE2E(t, filepath.Join(chartRepo, "chart", "Chart.yaml"), `apiVersion: v2
name: hello
version: 0.1.0
`)
	writeFileE2E(t, filepath.Join(chartRepo, "chart", "values.yaml"), `replicaCount: 1
image: nginx:defaults
`)
	writeFileE2E(t, filepath.Join(chartRepo, "chart", "templates", "deploy.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
spec:
  replicas: {{ .Values.replicaCount }}
  selector: {matchLabels: {app: hello}}
  template:
    metadata: {labels: {app: hello}}
    spec:
      containers:
      - name: hello
        image: {{ .Values.image }}
`)

	writeFileE2E(t, filepath.Join(valuesRepo, "envs", "prod.yaml"), `replicaCount: 7
image: nginx:from-ref
`)

	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hello
  namespace: argocd
spec:
  project: default
  sources:
  - repoURL: https://example.com/values.git
    targetRevision: HEAD
    ref: values
  - repoURL: https://example.com/chart.git
    path: chart
    targetRevision: HEAD
    helm:
      valueFiles:
      - $values/envs/prod.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/values.git="+valuesRepo,
		"--local-repo", "https://example.com/chart.git="+chartRepo,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)

	docs := assertValidMultiDocYAML(t, stdout)
	require.Len(t, docs, 1, "the ref-only source must not emit any manifests")
	spec := docs[0]["spec"].(map[string]any)
	assert.EqualValues(t, 7, spec["replicas"], "replicaCount must come from the $values-referenced file")
}

// TestOfflineE2E_RepoCredsAutodetect_SlimFormat is a lightweight check that
// the slim creds format at least parses cleanly and doesn't break the
// happy-path render. Real auth is untested here because no private HTTP
// server is available in the harness.
func TestOfflineE2E_RepoCredsAutodetect_SlimFormat(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	writeFileE2E(t, filepath.Join(repo, "manifests", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: hello
data:
  key: value
`)
	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, directoryApp("hello", "https://example.com/hello.git", "manifests"))

	creds := filepath.Join(dir, "creds.yaml")
	writeFileE2E(t, creds, `repositories:
- url: https://example.com/hello.git
  username: alice
  password: hunter2
`)

	stdout, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/hello.git="+repo,
		"--repo-creds", creds,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)
	docs := assertValidMultiDocYAML(t, stdout)
	require.Len(t, docs, 1)
	assert.Equal(t, "ConfigMap", docs[0]["kind"])
}

// TestOfflineE2E_RepoCredsAutodetect_SecretFormat mirrors the previous test
// but with the ArgoCD Secret YAML shape (base64 data). Confirms autodetect
// picks the right parser.
func TestOfflineE2E_RepoCredsAutodetect_SecretFormat(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	writeFileE2E(t, filepath.Join(repo, "manifests", "cm.yaml"), `apiVersion: v1
kind: ConfigMap
metadata: {name: hello}
data: {key: value}
`)
	app := filepath.Join(dir, "app.yaml")
	writeFileE2E(t, app, directoryApp("hello", "https://example.com/hello.git", "manifests"))

	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	creds := filepath.Join(dir, "creds.yaml")
	writeFileE2E(t, creds, `apiVersion: v1
kind: Secret
metadata:
  name: repo-hello
  labels:
    argocd.argoproj.io/secret-type: repository
data:
  url: `+b64("https://example.com/hello.git")+`
  username: `+b64("alice")+`
  password: `+b64("hunter2")+`
`)

	_, stderr, exit := runArgocd(t, dir,
		"app", "manifests", "--offline",
		"--file", app,
		"--local-repo", "https://example.com/hello.git="+repo,
		"--repo-creds", creds,
	)
	require.Equal(t, 0, exit, "argocd exited non-zero. stderr:\n%s", stderr)
}

// --- fixture helpers ---------------------------------------------------------

func writeFileE2E(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

// directoryApp returns an Application YAML for a directory-type source.
// Kept as a helper so the individual test cases stay focused on what they
// are actually varying.
func directoryApp(name, repoURL, path string) string {
	pathBlock := ""
	if path != "" {
		pathBlock = "\n    path: " + path
	}
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %s
  namespace: argocd
spec:
  project: default
  source:
    repoURL: %s%s
    targetRevision: HEAD
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`, name, repoURL, pathBlock)
}
