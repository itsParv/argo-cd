package commands

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// helper: write a temp file with the given content and return its path.
func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// TestRunAppRender_FileRequired asserts the --file flag is mandatory.
func TestRunAppRender_FileRequired(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runAppRender(context.Background(), &stdout, &stderr, &renderOptions{output: "yaml"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--file is required")
}

// TestRunAppRender_InvalidOutput rejects unknown --output formats.
func TestRunAppRender_InvalidOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runAppRender(context.Background(), &stdout, &stderr, &renderOptions{file: "x.yaml", output: "toml"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--output must be one of")
}

// TestRunAppRender_ExactlyOneApplication rejects files with 0 or multiple Applications.
func TestRunAppRender_ExactlyOneApplication(t *testing.T) {
	multi := `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: a1, namespace: argocd}
spec:
  destination: {namespace: default, server: https://kubernetes.default.svc}
  project: default
  source: {repoURL: https://example.com/repo.git, path: manifests, targetRevision: HEAD}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: a2, namespace: argocd}
spec:
  destination: {namespace: default, server: https://kubernetes.default.svc}
  project: default
  source: {repoURL: https://example.com/repo.git, path: manifests, targetRevision: HEAD}
`
	path := writeTempFile(t, "multi.yaml", multi)
	var stdout, stderr bytes.Buffer
	err := runAppRender(context.Background(), &stdout, &stderr, &renderOptions{file: path, output: "yaml", argocdNamespace: "argocd"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected exactly one Application")
}

// TestRunAppRender_ProjectWarning emits a stderr warning when --project-file
// is not supplied — this is the documented "AppProject validation skipped"
// path.  A minimal Application with a Directory source is used so
// renderApplicationOffline runs to completion without needing helm/kustomize.
func TestRunAppRender_ProjectWarning(t *testing.T) {
	app := `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: warn-app
  namespace: argocd
spec:
  destination: {namespace: default, server: https://kubernetes.default.svc}
  project: default
  source:
    repoURL: ""
    path: .
`
	path := writeTempFile(t, "app.yaml", app)
	var stdout, stderr bytes.Buffer
	// We tolerate the render error because there's no actual repo — we only
	// care that the stderr warning was emitted before the render attempt.
	_ = runAppRender(context.Background(), &stdout, &stderr, &renderOptions{file: path, output: "yaml", argocdNamespace: "argocd"})
	assert.Contains(t, stderr.String(), "--project-file not set")
}

// TestWriteManifests_YAML asserts stable sort and `---` separators.
func TestWriteManifests_YAML(t *testing.T) {
	// Deliberately out of sorted order to prove sort works.
	objs := []*unstructured.Unstructured{
		newObj("apps/v1", "Deployment", "z-app", "prod"),
		newObj("v1", "ConfigMap", "a-cm", "prod"),
		newObj("v1", "Service", "a-svc", "dev"),
		newObj("apps/v1", "Deployment", "a-app", "prod"),
	}
	var buf bytes.Buffer
	require.NoError(t, writeManifests(&buf, objs, "yaml"))
	out := buf.String()

	// Documents are separated by `---\n` and there is exactly one leading
	// separator per document.
	docs := strings.Split(out, "---\n")
	// First split is empty prefix; then N docs.
	assert.Len(t, docs, 5)

	// Sort key is (namespace, apiVersion, kind, name).  Expected order:
	//   dev / v1        / Service    / a-svc
	//   prod / apps/v1  / Deployment / a-app
	//   prod / apps/v1  / Deployment / z-app
	//   prod / v1       / ConfigMap  / a-cm
	assert.Contains(t, docs[1], "namespace: dev")
	assert.Contains(t, docs[1], "kind: Service")
	assert.Contains(t, docs[2], "name: a-app")
	assert.Contains(t, docs[3], "name: z-app")
	assert.Contains(t, docs[4], "kind: ConfigMap")
}

// TestWriteManifests_JSON asserts JSON output is a valid array.
func TestWriteManifests_JSON(t *testing.T) {
	objs := []*unstructured.Unstructured{newObj("v1", "ConfigMap", "a", "default")}
	var buf bytes.Buffer
	require.NoError(t, writeManifests(&buf, objs, "json"))
	assert.True(t, strings.HasPrefix(strings.TrimSpace(buf.String()), "["))
	assert.Contains(t, buf.String(), `"kind": "ConfigMap"`)
}

// TestWriteManifests_UnknownFormat rejects unsupported --output values.
func TestWriteManifests_UnknownFormat(t *testing.T) {
	err := writeManifests(&bytes.Buffer{}, nil, "toml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported output format")
}

func newObj(apiVersion, kind, name, namespace string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetName(name)
	if namespace != "" {
		obj.SetNamespace(namespace)
	}
	return obj
}
