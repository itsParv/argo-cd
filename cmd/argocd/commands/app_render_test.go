package commands

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/common"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// canReachGitHub returns true if github.com is reachable on port 443.
func canReachGitHub() bool {
	conn, err := net.DialTimeout("tcp", "github.com:443", 3*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func testdataRenderPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join("testdata", "render", name)
}

func TestLoadApplicationFromFile_Directory(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "directory-app.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "test-directory-app", app.Name)
	assert.Equal(t, "default", app.Spec.Destination.Namespace)

	source := app.Spec.GetSource()
	assert.Equal(t, "https://github.com/example/repo", source.RepoURL)
	assert.Equal(t, ".", source.Path)
	assert.Equal(t, "HEAD", source.TargetRevision)
}

func TestLoadApplicationFromFile_Helm(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "helm-app.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "test-helm-app", app.Name)
	assert.Equal(t, "production", app.Spec.Destination.Namespace)

	source := app.Spec.GetSource()
	assert.NotNil(t, source.Helm)
	assert.Equal(t, "my-release", source.Helm.ReleaseName)
	assert.Contains(t, source.Helm.Values, "replicaCount: 3")
	assert.Len(t, source.Helm.Parameters, 1)
	assert.Equal(t, "service.type", source.Helm.Parameters[0].Name)
	assert.Equal(t, "ClusterIP", source.Helm.Parameters[0].Value)
	assert.Equal(t, []string{"values-prod.yaml"}, source.Helm.ValueFiles)
}

func TestLoadApplicationFromFile_Kustomize(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "kustomize-app.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "test-kustomize-app", app.Name)

	source := app.Spec.GetSource()
	assert.NotNil(t, source.Kustomize)
	assert.Equal(t, "prod-", source.Kustomize.NamePrefix)
	assert.Equal(t, map[string]string{"env": "production"}, source.Kustomize.CommonLabels)
}

func TestLoadApplicationFromFile_MultiSource(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "multi-source-app.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "test-multi-source-app", app.Name)
	assert.True(t, app.Spec.HasMultipleSources())

	sources := app.Spec.GetSources()
	assert.Len(t, sources, 2)

	// First source is a ref-only source
	assert.Equal(t, "values", sources[0].Ref)
	assert.True(t, isRefOnlySource(&sources[0]))

	// Second source is a helm source with ref value file
	assert.False(t, isRefOnlySource(&sources[1]))
	assert.NotNil(t, sources[1].Helm)
	assert.Equal(t, []string{"$values/common/values.yaml"}, sources[1].Helm.ValueFiles)
}

func TestLoadApplicationFromFile_InvalidFile(t *testing.T) {
	_, err := loadApplicationFromFile("nonexistent.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error reading application file")
}

func TestLoadApplicationFromFile_InvalidYAML(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "invalid-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmpFile.Name())

	_, err = tmpFile.WriteString("not: valid: yaml: [[[")
	require.NoError(t, err)
	tmpFile.Close()

	_, err = loadApplicationFromFile(tmpFile.Name())
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error parsing application YAML")
}

func TestLoadApplicationFromFile_NoSources(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "nosource-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmpFile.Name())

	_, err = tmpFile.WriteString(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: no-source-app
spec:
  project: default
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)
	require.NoError(t, err)
	tmpFile.Close()

	_, err = loadApplicationFromFile(tmpFile.Name())
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no sources defined")
}

func TestLoadRepoCreds(t *testing.T) {
	creds, err := loadRepoCreds(testdataRenderPath(t, "repo-creds.yaml"))
	require.NoError(t, err)
	assert.Len(t, creds, 2)

	// Check that credentials are indexed by normalized URL
	normalizedURL := git.NormalizeGitURL("https://github.com/example/private-repo")
	repo, ok := creds[normalizedURL]
	require.True(t, ok)
	assert.Equal(t, "bot", repo.Username)
	assert.Equal(t, "secret-token", repo.Password)
}

func TestLoadRepoCreds_EmptyPath(t *testing.T) {
	creds, err := loadRepoCreds("")
	require.NoError(t, err)
	assert.Empty(t, creds)
}

func TestLoadRepoCreds_InvalidFile(t *testing.T) {
	_, err := loadRepoCreds("nonexistent.yaml")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error reading repo credentials file")
}

func TestFindRepoForSource(t *testing.T) {
	creds := map[string]*argoappv1.Repository{
		git.NormalizeGitURL("https://github.com/example/private-repo"): {
			Repo:     "https://github.com/example/private-repo",
			Username: "bot",
			Password: "secret",
		},
	}

	// Match found
	repo := findRepoForSource("https://github.com/example/private-repo", creds)
	assert.Equal(t, "bot", repo.Username)

	// No match — returns repo with just URL
	repo = findRepoForSource("https://github.com/example/public-repo", creds)
	assert.Equal(t, "https://github.com/example/public-repo", repo.Repo)
	assert.Empty(t, repo.Username)
}

func TestIsRefOnlySource(t *testing.T) {
	tests := []struct {
		name     string
		src      argoappv1.ApplicationSource
		expected bool
	}{
		{
			name:     "ref-only source",
			src:      argoappv1.ApplicationSource{Ref: "values", RepoURL: "https://github.com/example/repo"},
			expected: true,
		},
		{
			name:     "source with path",
			src:      argoappv1.ApplicationSource{Ref: "values", Path: "charts/app", RepoURL: "https://github.com/example/repo"},
			expected: false,
		},
		{
			name:     "source with chart",
			src:      argoappv1.ApplicationSource{Ref: "values", Chart: "mychart", RepoURL: "https://github.com/example/repo"},
			expected: false,
		},
		{
			name:     "regular source",
			src:      argoappv1.ApplicationSource{Path: ".", RepoURL: "https://github.com/example/repo"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isRefOnlySource(&tt.src))
		})
	}
}

func TestRenderSource_DirectoryApp(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "directory-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()
	localPath := testdataRenderPath(t, "local-repo-dir")
	absPath, err := filepath.Abs(localPath)
	require.NoError(t, err)

	repo := &argoappv1.Repository{Repo: source.RepoURL}
	manifests, err := renderSource(
		t.Context(),
		app,
		source,
		repo,
		absPath, // repoRoot
		absPath, // appPath (path is ".")
		nil,     // refSources
		false,   // hasMultipleSources
		"1.31.0",
		nil,
		nil, // gitRepoPaths
	)
	require.NoError(t, err)
	assert.Len(t, manifests, 2, "expected 2 manifests (deployment + service)")

	// Verify that the manifests contain expected resources
	combined := ""
	for _, m := range manifests {
		combined += m
	}
	assert.Contains(t, combined, "Deployment")
	assert.Contains(t, combined, "Service")
	assert.Contains(t, combined, "nginx")
}

func TestRenderSource_KustomizeApp(t *testing.T) {
	if _, err := exec.LookPath("kustomize"); err != nil {
		t.Skip("kustomize not installed, skipping kustomize render test")
	}

	app, err := loadApplicationFromFile(testdataRenderPath(t, "kustomize-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()

	// Copy the kustomize testdata to a temp dir since kustomize modifies files in place
	tmpDir := t.TempDir()
	err = copyDir(testdataRenderPath(t, "local-repo-kustomize"), tmpDir)
	require.NoError(t, err)

	repo := &argoappv1.Repository{Repo: source.RepoURL}
	manifests, err := renderSource(
		t.Context(),
		app,
		source,
		repo,
		tmpDir,
		tmpDir,
		nil,
		false,
		"1.31.0",
		nil,
		nil, // gitRepoPaths
	)
	require.NoError(t, err)
	assert.NotEmpty(t, manifests, "expected at least 1 manifest")

	// Verify kustomize applied the namePrefix
	combined := ""
	for _, m := range manifests {
		combined += m
	}
	assert.Contains(t, combined, "prod-nginx", "expected namePrefix to be applied")
}

// copyDir copies the contents of src directory into dst directory.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, relPath)
		if info.IsDir() {
			return os.MkdirAll(dstPath, info.Mode())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dstPath, data, info.Mode())
	})
}

func TestRenderSource_HelmApp(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "helm-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()
	// Remove the valueFiles reference that points to a non-existent file for this test
	source.Helm.ValueFiles = nil
	source.Helm.IgnoreMissingValueFiles = true

	localPath := testdataRenderPath(t, "local-repo-helm")
	absPath, err := filepath.Abs(localPath)
	require.NoError(t, err)

	repo := &argoappv1.Repository{Repo: source.RepoURL}
	manifests, err := renderSource(
		t.Context(),
		app,
		source,
		repo,
		absPath,
		absPath,
		nil,
		false,
		"1.31.0",
		nil,
		nil, // gitRepoPaths
	)
	require.NoError(t, err)
	assert.NotEmpty(t, manifests, "expected at least 1 manifest")

	// Verify helm applied inline values
	combined := ""
	for _, m := range manifests {
		combined += m
	}
	assert.Contains(t, combined, "my-release", "expected releaseName to be used")
	assert.Contains(t, combined, "Deployment")
}

func TestNewApplicationRenderCommand_MissingFile(t *testing.T) {
	cmd := NewApplicationRenderCommand(nil)
	assert.Equal(t, "render", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	assert.NotEmpty(t, cmd.Example)
}

func TestCloneRepo(t *testing.T) {
	if !canReachGitHub() {
		t.Skip("cannot reach github.com, skipping clone test")
	}

	repo := &argoappv1.Repository{
		Repo: "https://github.com/argoproj/argocd-example-apps",
	}

	repoRoot, cleanup, err := cloneRepo(t.Context(), repo, "HEAD")
	require.NoError(t, err)
	defer cleanup()

	// Verify the clone produced a real directory with expected content
	assert.DirExists(t, repoRoot)

	// The guestbook directory should exist in the cloned repo
	guestbookPath := filepath.Join(repoRoot, "guestbook")
	assert.DirExists(t, guestbookPath)

	// A deployment.yaml should exist in the guestbook directory
	deploymentFile := filepath.Join(guestbookPath, "guestbook-ui-deployment.yaml")
	assert.FileExists(t, deploymentFile)
}

func TestRenderSource_AutoCloneGuestbook(t *testing.T) {
	if !canReachGitHub() {
		t.Skip("cannot reach github.com, skipping auto-clone render test")
	}

	app, err := loadApplicationFromFile(testdataRenderPath(t, "guestbook-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()
	repo := &argoappv1.Repository{Repo: source.RepoURL}

	// Clone the repo (same as the command does when --local-path is not provided)
	repoRoot, cleanup, err := cloneRepo(t.Context(), repo, source.TargetRevision)
	require.NoError(t, err)
	defer cleanup()

	appPath, err := filepath.Abs(filepath.Join(repoRoot, source.Path))
	require.NoError(t, err)

	manifests, err := renderSource(
		t.Context(),
		app,
		source,
		repo,
		repoRoot,
		appPath,
		nil,
		false,
		"1.31.0",
		nil,
		nil, // gitRepoPaths
	)
	require.NoError(t, err)
	assert.Len(t, manifests, 2, "guestbook app should produce exactly 2 manifests (Deployment + Service)")

	// Parse each manifest and verify its kind
	kinds := make(map[string]bool)
	for _, m := range manifests {
		var obj map[string]interface{}
		err := json.Unmarshal([]byte(m), &obj)
		require.NoError(t, err)
		kind, ok := obj["kind"].(string)
		require.True(t, ok)
		kinds[kind] = true
	}
	assert.True(t, kinds["Deployment"], "expected a Deployment manifest")
	assert.True(t, kinds["Service"], "expected a Service manifest")
}

func TestRenderSource_MultiSourceHelmWithRefValues(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "multi-source-helm-app.yaml"))
	require.NoError(t, err)
	require.True(t, app.Spec.HasMultipleSources())

	sources := app.Spec.GetSources()
	require.Len(t, sources, 2)

	// Source 0 is the ref-only values source
	valuesSource := sources[0]
	assert.True(t, isRefOnlySource(&valuesSource))
	assert.Equal(t, "values", valuesSource.Ref)

	// Source 1 is the helm chart that references $values/override.yaml
	chartSource := sources[1]
	assert.False(t, isRefOnlySource(&chartSource))
	require.NotNil(t, chartSource.Helm)
	assert.Equal(t, []string{"$values/override.yaml"}, chartSource.Helm.ValueFiles)

	// Resolve absolute paths for both local test directories
	valuesRepoPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-values"))
	require.NoError(t, err)
	chartRepoPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-helm-ms"))
	require.NoError(t, err)

	// Build refSources — keyed by the ref name (without $), matching what the command does
	refSources := map[string]*argoappv1.RefTarget{
		"$values": {
			Repo:           argoappv1.Repository{Repo: valuesSource.RepoURL},
			TargetRevision: valuesSource.TargetRevision,
		},
	}

	// Build gitRepoPaths — maps normalized repo URL to local checkout path.
	// This is what getResolvedRefValueFile uses to find the $values repo on disk.
	gitRepoPaths := utilio.NewRandomizedTempPaths("")
	gitRepoPaths.Add(git.NormalizeGitURL(valuesSource.RepoURL), valuesRepoPath)

	chartRepo := &argoappv1.Repository{Repo: chartSource.RepoURL}

	manifests, err := renderSource(
		t.Context(),
		app,
		chartSource,
		chartRepo,
		chartRepoPath, // repoRoot
		chartRepoPath, // appPath (path is ".")
		refSources,
		true, // hasMultipleSources
		"1.31.0",
		nil,
		gitRepoPaths,
	)
	require.NoError(t, err)
	assert.NotEmpty(t, manifests, "expected at least 1 manifest")

	// Parse the rendered deployment and verify the override values took effect
	for _, m := range manifests {
		var obj map[string]interface{}
		err := json.Unmarshal([]byte(m), &obj)
		require.NoError(t, err)

		kind := obj["kind"].(string)
		if kind != "Deployment" {
			continue
		}

		// Verify replicaCount came from override (5), not chart default (1)
		spec := obj["spec"].(map[string]interface{})
		replicas := spec["replicas"].(float64)
		assert.Equal(t, float64(5), replicas, "replicaCount should be 5 from override, not 1 from chart default")

		// Verify image came from override, not chart default
		podSpec := spec["template"].(map[string]interface{})["spec"].(map[string]interface{})
		containers := podSpec["containers"].([]interface{})
		container := containers[0].(map[string]interface{})
		image := container["image"].(string)
		assert.Equal(t, "custom-registry/my-app:override-v2", image,
			"image should be from override values, not chart default nginx:default")

		// Verify container port came from override (9090), not chart default (80)
		ports := container["ports"].([]interface{})
		port := ports[0].(map[string]interface{})
		containerPort := port["containerPort"].(float64)
		assert.Equal(t, float64(9090), containerPort,
			"containerPort should be 9090 from override, not 80 from chart default")
	}
}

// manifestsToYAML converts the JSON manifest strings returned by renderSource into
// the same multi-document YAML that the render command writes to stdout.
func manifestsToYAML(t *testing.T, manifests []string) string {
	t.Helper()
	var buf bytes.Buffer
	for _, m := range manifests {
		obj, err := argoappv1.UnmarshalToUnstructured(m)
		require.NoError(t, err)
		yamlBytes, err := yaml.Marshal(obj)
		require.NoError(t, err)
		buf.WriteString("---\n")
		buf.Write(yamlBytes)
	}
	return buf.String()
}

// assertValidKubeYAML verifies that a multi-document YAML string contains valid
// Kubernetes-style objects: each document must have apiVersion, kind, and metadata.name.
// If kubectl is available and a cluster is reachable, also runs kubectl apply --dry-run=client.
func assertValidKubeYAML(t *testing.T, rendered string) {
	t.Helper()

	// Split on document separator and validate each document structurally
	docs := strings.Split(rendered, "---\n")
	var validDocs int
	for _, doc := range docs {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		validDocs++

		var obj map[string]interface{}
		err := yaml.Unmarshal([]byte(trimmed), &obj)
		require.NoError(t, err, "YAML document is not valid YAML:\n%s", trimmed)

		apiVersion, ok := obj["apiVersion"].(string)
		assert.True(t, ok && apiVersion != "", "document missing apiVersion:\n%s", trimmed)

		kind, ok := obj["kind"].(string)
		assert.True(t, ok && kind != "", "document missing kind:\n%s", trimmed)

		metadata, ok := obj["metadata"].(map[string]interface{})
		assert.True(t, ok, "document missing metadata:\n%s", trimmed)
		if ok {
			name, ok := metadata["name"].(string)
			assert.True(t, ok && name != "", "document missing metadata.name:\n%s", trimmed)
		}
	}
	require.Greater(t, validDocs, 0, "rendered output contains no YAML documents")

	// If kubectl is present and a cluster is reachable, validate with the real thing
	kubectlPath, err := exec.LookPath("kubectl")
	if err != nil {
		t.Logf("kubectl not found, skipping live dry-run validation")
		return
	}
	// Quick check: can kubectl reach the API server?
	probe := exec.Command(kubectlPath, "cluster-info")
	if err := probe.Run(); err != nil {
		t.Logf("no reachable cluster, skipping kubectl apply --dry-run=client")
		return
	}
	cmd := exec.Command(kubectlPath, "apply", "--dry-run=client", "-f", "-")
	cmd.Stdin = strings.NewReader(rendered)
	out, err := cmd.CombinedOutput()
	assert.NoError(t, err, "kubectl apply --dry-run=client failed:\n%s", string(out))
	t.Logf("kubectl dry-run output:\n%s", string(out))
}

func TestRenderOutput_KubectlCompatible_DirectoryApp(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "directory-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()
	absPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-dir"))
	require.NoError(t, err)

	repo := &argoappv1.Repository{Repo: source.RepoURL}
	manifests, err := renderSource(t.Context(), app, source, repo, absPath, absPath,
		nil, false, "1.31.0", nil, nil)
	require.NoError(t, err)

	rendered := manifestsToYAML(t, manifests)
	t.Logf("rendered YAML:\n%s", rendered)
	assertValidKubeYAML(t, rendered)
}

func TestRenderOutput_KubectlCompatible_HelmApp(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "helm-app.yaml"))
	require.NoError(t, err)

	source := app.Spec.GetSource()
	source.Helm.ValueFiles = nil
	source.Helm.IgnoreMissingValueFiles = true

	absPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-helm"))
	require.NoError(t, err)

	repo := &argoappv1.Repository{Repo: source.RepoURL}
	manifests, err := renderSource(t.Context(), app, source, repo, absPath, absPath,
		nil, false, "1.31.0", nil, nil)
	require.NoError(t, err)

	rendered := manifestsToYAML(t, manifests)
	t.Logf("rendered YAML:\n%s", rendered)
	assertValidKubeYAML(t, rendered)
}

func TestRenderOutput_KubectlCompatible_MultiSource(t *testing.T) {
	app, err := loadApplicationFromFile(testdataRenderPath(t, "multi-source-helm-app.yaml"))
	require.NoError(t, err)

	sources := app.Spec.GetSources()
	valuesSource := sources[0]
	chartSource := sources[1]

	valuesRepoPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-values"))
	require.NoError(t, err)
	chartRepoPath, err := filepath.Abs(testdataRenderPath(t, "local-repo-helm-ms"))
	require.NoError(t, err)

	refSources := map[string]*argoappv1.RefTarget{
		"$values": {
			Repo:           argoappv1.Repository{Repo: valuesSource.RepoURL},
			TargetRevision: valuesSource.TargetRevision,
		},
	}
	gitRepoPaths := utilio.NewRandomizedTempPaths("")
	gitRepoPaths.Add(git.NormalizeGitURL(valuesSource.RepoURL), valuesRepoPath)

	chartRepo := &argoappv1.Repository{Repo: chartSource.RepoURL}
	manifests, err := renderSource(t.Context(), app, chartSource, chartRepo,
		chartRepoPath, chartRepoPath, refSources, true, "1.31.0", nil, gitRepoPaths)
	require.NoError(t, err)

	rendered := manifestsToYAML(t, manifests)
	t.Logf("rendered YAML:\n%s", rendered)
	assertValidKubeYAML(t, rendered)
}

func TestLoadRepoCredsFromKubeClient(t *testing.T) {
	// Create fake secrets that mirror how ArgoCD stores repository credentials.
	httpsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-https-private",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":                []byte("https://github.com/org/private-repo"),
			"username":           []byte("deploy-bot"),
			"password":           []byte("ghp_supersecrettoken"),
			"type":               []byte("git"),
			"project":            []byte("my-project"),
			"insecure":           []byte("true"),
			"forceHttpBasicAuth": []byte("true"),
		},
	}

	sshSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-ssh-private",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":           []byte("git@github.com:org/ssh-repo.git"),
			"sshPrivateKey": []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nfake-key-data\n-----END OPENSSH PRIVATE KEY-----"),
			"insecure":      []byte("false"),
			"enableLfs":     []byte("true"),
		},
	}

	githubAppSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-github-app",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":                       []byte("https://github.com/org/app-repo"),
			"githubAppID":               []byte("12345"),
			"githubAppInstallationID":   []byte("67890"),
			"githubAppPrivateKey":       []byte("-----BEGIN RSA PRIVATE KEY-----\nfake-app-key\n-----END RSA PRIVATE KEY-----"),
			"githubAppEnterpriseBaseUrl": []byte("https://github.example.com/api/v3"),
			"tlsClientCertData":         []byte("cert-pem-data"),
			"tlsClientCertKey":          []byte("key-pem-data"),
		},
	}

	azureSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-azure",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":                              []byte("https://dev.azure.com/org/project/_git/repo"),
			"azureServicePrincipalClientId":     []byte("client-id-123"),
			"azureServicePrincipalClientSecret": []byte("client-secret-456"),
			"azureServicePrincipalTenantId":     []byte("tenant-id-789"),
			"azureActiveDirectoryEndpoint":      []byte("https://login.microsoftonline.com"),
		},
	}

	gcpSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-gcp",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":                  []byte("https://source.developers.google.com/p/my-project/r/my-repo"),
			"gcpServiceAccountKey": []byte(`{"type":"service_account","project_id":"my-project"}`),
		},
	}

	// A secret WITHOUT the repo label — should be ignored
	unrelatedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "some-other-secret",
			Namespace: "argocd",
		},
		Data: map[string][]byte{
			"url":      []byte("https://github.com/org/unrelated"),
			"username": []byte("should-not-appear"),
			"password": []byte("should-not-appear"),
		},
	}

	// A repo secret with no url — should be skipped
	emptyURLSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-empty-url",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"username": []byte("orphan"),
		},
	}

	kubeClient := fake.NewSimpleClientset(
		httpsSecret, sshSecret, githubAppSecret, azureSecret, gcpSecret,
		unrelatedSecret, emptyURLSecret,
	)

	creds, err := loadRepoCredsFromKubeClient(t.Context(), kubeClient, "argocd")
	require.NoError(t, err)

	// 5 labeled secrets with non-empty URL; unrelated and empty-url excluded
	assert.Len(t, creds, 5)

	// --- HTTPS repo ---
	httpsURL := git.NormalizeGitURL("https://github.com/org/private-repo")
	httpsRepo, ok := creds[httpsURL]
	require.True(t, ok, "HTTPS repo not found")
	assert.Equal(t, "deploy-bot", httpsRepo.Username)
	assert.Equal(t, "ghp_supersecrettoken", httpsRepo.Password)
	assert.Equal(t, "git", httpsRepo.Type)
	assert.Equal(t, "my-project", httpsRepo.Project)
	assert.True(t, httpsRepo.Insecure)
	assert.True(t, httpsRepo.ForceHttpBasicAuth)

	// --- SSH repo ---
	sshURL := git.NormalizeGitURL("git@github.com:org/ssh-repo.git")
	sshRepo, ok := creds[sshURL]
	require.True(t, ok, "SSH repo not found")
	assert.Contains(t, sshRepo.SSHPrivateKey, "OPENSSH PRIVATE KEY")
	assert.False(t, sshRepo.Insecure)
	assert.True(t, sshRepo.EnableLFS)

	// --- GitHub App repo ---
	ghAppURL := git.NormalizeGitURL("https://github.com/org/app-repo")
	ghAppRepo, ok := creds[ghAppURL]
	require.True(t, ok, "GitHub App repo not found")
	assert.Equal(t, int64(12345), ghAppRepo.GithubAppId)
	assert.Equal(t, int64(67890), ghAppRepo.GithubAppInstallationId)
	assert.Contains(t, ghAppRepo.GithubAppPrivateKey, "RSA PRIVATE KEY")
	assert.Equal(t, "https://github.example.com/api/v3", ghAppRepo.GitHubAppEnterpriseBaseURL)
	assert.Equal(t, "cert-pem-data", ghAppRepo.TLSClientCertData)
	assert.Equal(t, "key-pem-data", ghAppRepo.TLSClientCertKey)

	// --- Azure Service Principal repo ---
	azureURL := git.NormalizeGitURL("https://dev.azure.com/org/project/_git/repo")
	azureRepo, ok := creds[azureURL]
	require.True(t, ok, "Azure repo not found")
	assert.Equal(t, "client-id-123", azureRepo.AzureServicePrincipalClientId)
	assert.Equal(t, "client-secret-456", azureRepo.AzureServicePrincipalClientSecret)
	assert.Equal(t, "tenant-id-789", azureRepo.AzureServicePrincipalTenantId)
	assert.Equal(t, "https://login.microsoftonline.com", azureRepo.AzureActiveDirectoryEndpoint)

	// --- GCP repo ---
	gcpURL := git.NormalizeGitURL("https://source.developers.google.com/p/my-project/r/my-repo")
	gcpRepo, ok := creds[gcpURL]
	require.True(t, ok, "GCP repo not found")
	assert.Contains(t, gcpRepo.GCPServiceAccountKey, "service_account")

	// --- Unrelated secret must NOT be present ---
	unrelatedURL := git.NormalizeGitURL("https://github.com/org/unrelated")
	_, ok = creds[unrelatedURL]
	assert.False(t, ok, "unrelated secret should not appear in creds")
}

func TestLoadRepoCredsFromKubeClient_EmptyNamespace(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	creds, err := loadRepoCredsFromKubeClient(t.Context(), kubeClient, "argocd")
	require.NoError(t, err)
	assert.Empty(t, creds)
}

func TestLoadRepoCredsFromKubeClient_FileCredsTakePrecedence(t *testing.T) {
	clusterSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-cluster",
			Namespace: "argocd",
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":      []byte("https://github.com/org/overlap-repo"),
			"username": []byte("cluster-user"),
			"password": []byte("cluster-pass"),
		},
	}

	kubeClient := fake.NewSimpleClientset(clusterSecret)
	kubeCreds, err := loadRepoCredsFromKubeClient(t.Context(), kubeClient, "argocd")
	require.NoError(t, err)

	// File creds for the same URL — these should win
	fileCreds := map[string]*argoappv1.Repository{
		git.NormalizeGitURL("https://github.com/org/overlap-repo"): {
			Repo:     "https://github.com/org/overlap-repo",
			Username: "file-user",
			Password: "file-pass",
		},
	}

	// Merge: file creds take precedence (kube creds don't overwrite existing keys)
	for k, v := range kubeCreds {
		if _, exists := fileCreds[k]; !exists {
			fileCreds[k] = v
		}
	}

	repoURL := git.NormalizeGitURL("https://github.com/org/overlap-repo")
	repo := fileCreds[repoURL]
	assert.Equal(t, "file-user", repo.Username, "file creds should take precedence over kube creds")
	assert.Equal(t, "file-pass", repo.Password)
}
