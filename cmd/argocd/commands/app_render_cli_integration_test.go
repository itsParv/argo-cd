//go:build cli_integration

// Package commands hosts an opt-in CLI-binary integration test for `argocd app render`. Unlike the
// unit tests (which call renderApp in-process), this test builds the real argocd binary and drives the
// command exactly as a user would in a clean CI environment: no API server, no repo-server, no cluster.
//
// It is guarded by the "cli_integration" build tag so it never runs during the default `go test`. Run it
// explicitly with:
//
//	go test -tags cli_integration ./cmd/argocd/commands/ -run TestCLIRender
//
// The test needs the `git` binary (always) and optionally `kubectl` (for the dry-run parse check) and
// `kustomize` (for the Kustomize case); it skips the parts whose tooling is unavailable.
package commands

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

var (
	buildOnce   sync.Once
	builtBinary string
	buildErr    error
)

// argocdBinary builds the argocd CLI once per test run and returns its path. The binary is written to a
// dedicated directory under os.TempDir() so it survives each sub-test's t.TempDir() cleanup.
func argocdBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		wd, err := os.Getwd()
		if err != nil {
			buildErr = err
			return
		}
		// Module root is three levels up from cmd/argocd/commands.
		moduleRoot := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
		buildDir, err := os.MkdirTemp("", "argocd-cli-integration-")
		if err != nil {
			buildErr = err
			return
		}
		out := filepath.Join(buildDir, "argocd")
		cmd := exec.Command("go", "build", "-o", out, "./cmd")
		cmd.Dir = moduleRoot
		if b, berr := cmd.CombinedOutput(); berr != nil {
			buildErr = &buildFailure{output: string(b), err: berr}
			return
		}
		builtBinary = out
	})
	require.NoError(t, buildErr, "failed to build argocd binary")
	return builtBinary
}

type buildFailure struct {
	output string
	err    error
}

func (b *buildFailure) Error() string { return b.err.Error() + "\n" + b.output }

// runRender runs `argocd app render` with the given args and an empty, isolated environment so the test
// genuinely reflects a clean CI machine (no kubeconfig, no argocd config).
func runRender(t *testing.T, bin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"app", "render"}, args...)...)
	// A throwaway HOME/KUBECONFIG guarantees the command cannot accidentally reach a real cluster.
	cmd.Env = append(os.Environ(),
		"HOME="+t.TempDir(),
		"KUBECONFIG="+filepath.Join(t.TempDir(), "nonexistent"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func TestCLIRender_Directory(t *testing.T) {
	bin := argocdBinary(t)
	repo := initGitRepo(t, map[string]string{
		"guestbook/deployment.yaml": strings.Join([]string{
			"apiVersion: apps/v1",
			"kind: Deployment",
			"metadata:",
			"  name: guestbook-ui",
			"spec:",
			"  replicas: 1",
			"  selector:",
			"    matchLabels: {app: guestbook-ui}",
			"  template:",
			"    metadata: {labels: {app: guestbook-ui}}",
			"    spec:",
			"      containers:",
			"      - name: guestbook-ui",
			"        image: nginx:1.25",
			"",
		}, "\n"),
	})

	appFile := writeAppFile(t, `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: guestbook
spec:
  project: default
  destination:
    namespace: default
    server: https://kubernetes.default.svc
  source:
    repoURL: `+repo+`
    path: guestbook
    targetRevision: HEAD
`)

	stdout, stderr, err := runRender(t, bin, "--file", appFile, "--offline")
	require.NoErrorf(t, err, "render failed: %s", stderr)

	objs := parseYAMLStream(t, stdout)
	require.Len(t, objs, 1)
	assert.Equal(t, "Deployment", objs[0].GetKind())
	assert.Equal(t, "guestbook-ui", objs[0].GetName())
	// With the default "annotation" tracking method, the live server stamps a tracking-id annotation
	// (not a label). Its presence and appName prefix prove offline rendering applies the same resource
	// tracking the server would, so the output matches what Argo CD deploys.
	trackingID := objs[0].GetAnnotations()["argocd.argoproj.io/tracking-id"]
	assert.Truef(t, strings.HasPrefix(trackingID, "guestbook:"), "expected tracking-id annotation to start with app name, got %q", trackingID)

	// The output stream must be consumable by kubectl, proving "pipeable to kubectl diff/apply".
	kubectlDryRun(t, stdout)
}

func TestCLIRender_MultiSource(t *testing.T) {
	bin := argocdBinary(t)
	repo := initGitRepo(t, map[string]string{
		"a/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm-a}\n",
		"b/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: cm-b}\n",
	})

	appFile := writeAppFile(t, `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: multi
spec:
  project: default
  destination:
    namespace: default
    server: https://kubernetes.default.svc
  sources:
  - repoURL: `+repo+`
    path: a
    targetRevision: HEAD
  - repoURL: `+repo+`
    path: b
    targetRevision: HEAD
`)

	stdout, stderr, err := runRender(t, bin, "--file", appFile, "--offline")
	require.NoErrorf(t, err, "render failed: %s", stderr)

	objs := parseYAMLStream(t, stdout)
	require.Len(t, objs, 2)
	assert.ElementsMatch(t, []string{"cm-a", "cm-b"}, []string{objs[0].GetName(), objs[1].GetName()})
	kubectlDryRun(t, stdout)
}

// writeAppFile writes an Application manifest to a temp file and returns its path.
func writeAppFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// parseYAMLStream parses a multi-document YAML stream (as emitted by the command) into objects.
func parseYAMLStream(t *testing.T, s string) []*unstructured.Unstructured {
	t.Helper()
	var objs []*unstructured.Unstructured
	for _, doc := range strings.Split(s, "\n---") {
		doc = strings.TrimSpace(doc)
		doc = strings.TrimPrefix(doc, "---")
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		obj := &unstructured.Unstructured{}
		require.NoErrorf(t, yaml.Unmarshal([]byte(doc), &obj.Object), "invalid YAML document: %s", doc)
		if len(obj.Object) == 0 {
			continue
		}
		objs = append(objs, obj)
	}
	return objs
}

// kubectlDryRun feeds the rendered stream into `kubectl apply --dry-run=client` to prove it is valid,
// pipeable Kubernetes YAML. Skips when kubectl is not installed.
func kubectlDryRun(t *testing.T, manifests string) {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Log("kubectl not found; skipping dry-run validation")
		return
	}
	cmd := exec.Command("kubectl", "apply", "--dry-run=client", "-f", "-")
	cmd.Stdin = strings.NewReader(manifests)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "kubectl dry-run rejected the rendered manifests: %s", string(out))
}
