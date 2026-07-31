package commands

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestFormatRenderOutput_YAML(t *testing.T) {
	objs := []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "a"}}},
		{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "b"}}},
	}
	out, err := formatRenderOutput(objs, "yaml")
	require.NoError(t, err)
	// Two documents, each preceded by a YAML document separator, so the stream is valid for kubectl.
	assert.Equal(t, 2, countSubstring(out, "---\n"))
	assert.Contains(t, out, "name: a")
	assert.Contains(t, out, "name: b")
}

func TestFormatRenderOutput_JSON(t *testing.T) {
	objs := []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "a"}}},
	}
	out, err := formatRenderOutput(objs, "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"kind":"List"`)
	assert.Contains(t, out, `"name":"a"`)
}

func TestFormatRenderOutput_Unknown(t *testing.T) {
	_, err := formatRenderOutput(nil, "toml")
	require.Error(t, err)
}

// TestRenderApp_Directory renders a single-source plain-manifest (directory) application from a local
// git repository entirely offline. It uses Argo CD's built-in directory generator, so it needs no
// external tooling and proves the full clone -> render pipeline runs without a server.
func TestRenderApp_Directory(t *testing.T) {
	repoURL := initGitRepo(t, map[string]string{
		"app/configmap.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  foo: bar\n",
	})

	app := &argoappv1.Application{}
	app.Name = "directory-app"
	app.Spec.Project = "default"
	app.Spec.Source = &argoappv1.ApplicationSource{
		RepoURL:        repoURL,
		Path:           "app",
		TargetRevision: "HEAD",
	}

	objs, err := renderApp(context.Background(), app, &renderOptions{offline: true}, offlineRenderContext(t))
	require.NoError(t, err)
	require.Len(t, objs, 1)
	assert.Equal(t, "ConfigMap", objs[0].GetKind())
	assert.Equal(t, "cm", objs[0].GetName())
}

// TestRenderApp_MultiSource renders an application with two sources and confirms both are concatenated.
func TestRenderApp_MultiSource(t *testing.T) {
	repoURL := initGitRepo(t, map[string]string{
		"src1/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-one\n",
		"src2/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-two\n",
	})

	app := &argoappv1.Application{}
	app.Name = "multi-source-app"
	app.Spec.Project = "default"
	app.Spec.Sources = argoappv1.ApplicationSources{
		{RepoURL: repoURL, Path: "src1", TargetRevision: "HEAD"},
		{RepoURL: repoURL, Path: "src2", TargetRevision: "HEAD"},
	}

	objs, err := renderApp(context.Background(), app, &renderOptions{offline: true}, offlineRenderContext(t))
	require.NoError(t, err)
	require.Len(t, objs, 2)
	assert.ElementsMatch(t, []string{"cm-one", "cm-two"}, []string{objs[0].GetName(), objs[1].GetName()})
}

// TestRenderApp_SourcePosition renders only the selected source of a multi-source application.
func TestRenderApp_SourcePosition(t *testing.T) {
	repoURL := initGitRepo(t, map[string]string{
		"src1/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-one\n",
		"src2/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-two\n",
	})

	app := &argoappv1.Application{}
	app.Name = "multi-source-app"
	app.Spec.Project = "default"
	app.Spec.Sources = argoappv1.ApplicationSources{
		{RepoURL: repoURL, Path: "src1", TargetRevision: "HEAD"},
		{RepoURL: repoURL, Path: "src2", TargetRevision: "HEAD"},
	}

	objs, err := renderApp(context.Background(), app, &renderOptions{offline: true, sourcePosition: 2}, offlineRenderContext(t))
	require.NoError(t, err)
	require.Len(t, objs, 1)
	assert.Equal(t, "cm-two", objs[0].GetName())
}

// TestRenderApp_Kustomize exercises the Kustomize path, including inline overrides from the Application
// spec (namePrefix). It is skipped when the kustomize binary is unavailable (e.g. a bare dev laptop);
// CI images ship it.
func TestRenderApp_Kustomize(t *testing.T) {
	requireBinary(t, "kustomize")

	repoURL := initGitRepo(t, map[string]string{
		"app/kustomization.yaml": "resources:\n- configmap.yaml\n",
		"app/configmap.yaml":     "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
	})

	app := &argoappv1.Application{}
	app.Name = "kustomize-app"
	app.Spec.Project = "default"
	app.Spec.Source = &argoappv1.ApplicationSource{
		RepoURL:        repoURL,
		Path:           "app",
		TargetRevision: "HEAD",
		// Inline override defined in the Application spec must be honored by the render pipeline.
		Kustomize: &argoappv1.ApplicationSourceKustomize{NamePrefix: "rendered-"},
	}

	objs, err := renderApp(context.Background(), app, &renderOptions{offline: true}, offlineRenderContext(t))
	require.NoError(t, err)
	require.Len(t, objs, 1)
	assert.Equal(t, "rendered-cm", objs[0].GetName())
}

// offlineRenderContext builds a renderContext that never touches a cluster: credentials come straight
// from the (empty) flag set, and settings use their offline defaults.
func offlineRenderContext(t *testing.T) *renderContext {
	t.Helper()
	rc, err := newRenderContext(context.Background(), &renderOptions{offline: true}, nil)
	require.NoError(t, err)
	return rc
}

// initGitRepo creates a temporary git repository seeded with the given files (path -> content) and
// returns a file:// URL pointing at it.
func initGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()

	for path, content := range files {
		full := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial")

	return "file://" + dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v failed: %s", args, string(out))
}

func requireBinary(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s binary not found in PATH; skipping", name)
	}
}

func countSubstring(s, sub string) int {
	count := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			count++
		}
	}
	return count
}
