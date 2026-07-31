package commands

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// writeFile is a tiny t.Helper for building fixtures in tempdirs.
func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
}

func TestParseLocalRepoMappings(t *testing.T) {
	dir := t.TempDir()

	t.Run("valid mapping", func(t *testing.T) {
		got, err := parseLocalRepoMappings([]string{"https://example.com/x.git=" + dir})
		require.NoError(t, err)
		abs, _ := filepath.Abs(dir)
		assert.Equal(t, map[string]string{"https://example.com/x.git": abs}, got)
	})

	t.Run("missing equals rejected", func(t *testing.T) {
		_, err := parseLocalRepoMappings([]string{"no-equals-here"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected <repoURL>=<path>")
	})

	t.Run("empty path rejected", func(t *testing.T) {
		_, err := parseLocalRepoMappings([]string{"https://example.com/x.git="})
		require.Error(t, err)
	})

	t.Run("nonexistent path rejected", func(t *testing.T) {
		_, err := parseLocalRepoMappings([]string{"https://example.com/x.git=/no/such/path"})
		require.Error(t, err)
	})

	t.Run("file (not dir) rejected", func(t *testing.T) {
		f := filepath.Join(dir, "a-file")
		writeFile(t, f, "hi")
		_, err := parseLocalRepoMappings([]string{"https://example.com/x.git=" + f})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a directory")
	})
}

func TestEnsureAllSourcesMapped(t *testing.T) {
	dir := t.TempDir()
	mapping := map[string]string{"https://example.com/a.git": dir}

	t.Run("all mapped", func(t *testing.T) {
		err := ensureAllSourcesMapped(argoappv1.ApplicationSources{
			{RepoURL: "https://example.com/a.git", Path: "x"},
		}, mapping)
		assert.NoError(t, err)
	})

	t.Run("missing mapping lists offender", func(t *testing.T) {
		err := ensureAllSourcesMapped(argoappv1.ApplicationSources{
			{RepoURL: "https://example.com/a.git", Path: "x"},
			{RepoURL: "https://example.com/missing.git", Path: "y"},
		}, mapping)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "https://example.com/missing.git")
	})

	t.Run("duplicate repoURL only reported once", func(t *testing.T) {
		err := ensureAllSourcesMapped(argoappv1.ApplicationSources{
			{RepoURL: "https://example.com/missing.git", Path: "x"},
			{RepoURL: "https://example.com/missing.git", Ref: "values"},
		}, mapping)
		require.Error(t, err)
		assert.Equal(t, 1, strings.Count(err.Error(), "https://example.com/missing.git"))
	})
}

func TestParseRepoCredsFile_SlimFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.yaml")
	writeFile(t, path, `
repositories:
  - url: https://example.com/private.git
    username: alice
    password: hunter2
  - url: oci://ghcr.io/example/chart
    username: bob
    password: swordfish
`)
	creds, err := parseRepoCredsFile(path)
	require.NoError(t, err)
	require.Len(t, creds, 2)
	assert.Equal(t, "alice", creds["https://example.com/private.git"].Username)
	assert.Equal(t, "hunter2", creds["https://example.com/private.git"].Password)
	assert.Equal(t, "bob", creds["oci://ghcr.io/example/chart"].Username)
}

func TestParseRepoCredsFile_SecretFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.yaml")
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	writeFile(t, path, `
apiVersion: v1
kind: Secret
metadata:
  name: repo-private
  labels:
    argocd.argoproj.io/secret-type: repository
data:
  url: `+b64("https://example.com/private.git")+`
  username: `+b64("alice")+`
  password: `+b64("hunter2")+`
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-a-secret
data:
  ignored: yes
`)
	creds, err := parseRepoCredsFile(path)
	require.NoError(t, err)
	require.Len(t, creds, 1)
	r := creds["https://example.com/private.git"]
	require.NotNil(t, r)
	assert.Equal(t, "alice", r.Username)
	assert.Equal(t, "hunter2", r.Password)
}

func TestParseRepoCredsFile_Empty(t *testing.T) {
	// An empty path means "no creds" and must not error.
	got, err := parseRepoCredsFile("")
	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestLoadApplicationFromFile_PicksApplicationFromMultiDoc(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.yaml")
	writeFile(t, path, `
apiVersion: v1
kind: Namespace
metadata:
  name: some-other-doc
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://example.com/x.git
    path: manifests
    targetRevision: HEAD
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)
	app, err := loadApplicationFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "my-app", app.Name)
	assert.Equal(t, "https://example.com/x.git", app.Spec.GetSource().RepoURL)
}

func TestLoadApplicationFromFile_NoApplicationErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.yaml")
	writeFile(t, path, `apiVersion: v1
kind: ConfigMap
metadata:
  name: nope
`)
	_, err := loadApplicationFromFile(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no Application")
}

// TestRenderOffline_DirectorySource is the end-to-end test: it stands up a
// throwaway "repo" containing a plain-YAML manifest, writes an Application
// pointing at it, runs renderOffline, and asserts the emitted YAML round-trips
// through the k8s YAML parser (i.e. is kubectl-diff-compatible).
func TestRenderOffline_DirectorySource(t *testing.T) {
	dir := t.TempDir()
	repoPath := filepath.Join(dir, "repo")
	writeFile(t, filepath.Join(repoPath, "manifests", "deploy.yaml"), `apiVersion: apps/v1
kind: Deployment
metadata:
  name: hello
  namespace: default
spec:
  replicas: 2
  selector:
    matchLabels:
      app: hello
  template:
    metadata:
      labels:
        app: hello
    spec:
      containers:
      - name: hello
        image: nginx:1.25
`)
	appPath := filepath.Join(dir, "app.yaml")
	writeFile(t, appPath, `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hello
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://example.com/hello.git
    path: manifests
    targetRevision: HEAD
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)

	// Capture stdout so we can inspect the emitted YAML. Uses the
	// package-level helper defined in login_test.go.
	var renderErr error
	out, err := captureStdout(func() {
		renderErr = renderOffline(context.Background(), offlineOptions{
			file:              appPath,
			localRepoMappings: []string{"https://example.com/hello.git=" + repoPath},
		})
	})
	require.NoError(t, err)
	require.NoError(t, renderErr)

	// Every emitted YAML document must parse cleanly and start with a
	// document separator — this is the invariant kubectl diff relies on.
	require.True(t, strings.HasPrefix(out, "---\n"), "output must start with a document separator, got: %q", firstLine(out))
	docs := splitYAMLDocuments([]byte(out))
	require.NotEmpty(t, docs, "expected at least one document")
	for _, doc := range docs {
		trimmed := strings.TrimSpace(string(doc))
		if trimmed == "" {
			continue
		}
		var probe struct {
			Kind string `json:"kind"`
		}
		require.NoError(t, yaml.Unmarshal(doc, &probe), "document is not valid YAML: %s", string(doc))
		assert.Equal(t, "Deployment", probe.Kind)
	}
}

// TestRenderOffline_MissingLocalRepoFailsFast ensures we don't silently fall
// back to a network path — a missing mapping must be surfaced with the exact
// offending repoURL so CI logs are actionable.
func TestRenderOffline_MissingLocalRepoFailsFast(t *testing.T) {
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.yaml")
	writeFile(t, appPath, `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: hello
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://example.com/hello.git
    path: manifests
    targetRevision: HEAD
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)
	err := renderOffline(context.Background(), offlineOptions{file: appPath})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://example.com/hello.git")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
