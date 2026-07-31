package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestParseApplicationYAML_SingleSource(t *testing.T) {
	yamlData := []byte(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: my-app
spec:
  project: default
  source:
    repoURL: https://github.com/example/repo.git
    targetRevision: HEAD
    path: manifests
  destination:
    server: https://kubernetes.default.svc
    namespace: my-namespace
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	require.Len(t, apps, 1)

	app := apps[0]
	assert.Equal(t, "my-app", app.Name)
	assert.Equal(t, "default", app.Spec.Project)
	assert.Equal(t, "https://github.com/example/repo.git", app.Spec.Source.RepoURL)
	assert.Equal(t, "HEAD", app.Spec.Source.TargetRevision)
	assert.Equal(t, "manifests", app.Spec.Source.Path)
	assert.Equal(t, "my-namespace", app.Spec.Destination.Namespace)
}

func TestParseApplicationYAML_MultiSource(t *testing.T) {
	yamlData := []byte(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: multi-source-app
spec:
  project: default
  sources:
    - repoURL: https://github.com/example/repo1.git
      targetRevision: main
      path: base
    - repoURL: https://github.com/example/repo2.git
      targetRevision: v1.0.0
      ref: values
    - repoURL: https://github.com/example/repo1.git
      targetRevision: main
      path: overlays/prod
      helm:
        valueFiles:
          - $values/values-prod.yaml
  destination:
    server: https://kubernetes.default.svc
    namespace: production
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	require.Len(t, apps, 1)

	app := apps[0]
	assert.Equal(t, "multi-source-app", app.Name)
	assert.True(t, app.Spec.HasMultipleSources())
	require.Len(t, app.Spec.Sources, 3)

	assert.Equal(t, "base", app.Spec.Sources[0].Path)
	assert.Equal(t, "values", app.Spec.Sources[1].Ref)
	assert.Equal(t, "overlays/prod", app.Spec.Sources[2].Path)
	require.NotNil(t, app.Spec.Sources[2].Helm)
	assert.Equal(t, []string{"$values/values-prod.yaml"}, app.Spec.Sources[2].Helm.ValueFiles)
}

func TestParseApplicationYAML_HelmWithOverrides(t *testing.T) {
	yamlData := []byte(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: helm-app
spec:
  project: default
  source:
    repoURL: https://github.com/example/charts.git
    targetRevision: main
    path: my-chart
    helm:
      releaseName: my-release
      valueFiles:
        - values.yaml
        - values-prod.yaml
      values: |
        replicaCount: 3
        image:
          tag: v2.0.0
      parameters:
        - name: service.type
          value: LoadBalancer
        - name: service.port
          value: "8080"
          forceString: true
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	require.Len(t, apps, 1)

	app := apps[0]
	require.NotNil(t, app.Spec.Source)
	require.NotNil(t, app.Spec.Source.Helm)

	helm := app.Spec.Source.Helm
	assert.Equal(t, "my-release", helm.ReleaseName)
	assert.Equal(t, []string{"values.yaml", "values-prod.yaml"}, helm.ValueFiles)
	assert.Contains(t, helm.Values, "replicaCount: 3")
	require.Len(t, helm.Parameters, 2)
	assert.Equal(t, "service.type", helm.Parameters[0].Name)
	assert.Equal(t, "LoadBalancer", helm.Parameters[0].Value)
	assert.True(t, helm.Parameters[1].ForceString)
}

func TestParseApplicationYAML_KustomizeSource(t *testing.T) {
	yamlData := []byte(`
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: kustomize-app
spec:
  project: default
  source:
    repoURL: https://github.com/example/repo.git
    targetRevision: main
    path: overlays/production
    kustomize:
      namePrefix: prod-
      images:
        - nginx:1.21
  destination:
    server: https://kubernetes.default.svc
    namespace: production
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	require.Len(t, apps, 1)

	app := apps[0]
	require.NotNil(t, app.Spec.Source.Kustomize)
	assert.Equal(t, "prod-", app.Spec.Source.Kustomize.NamePrefix)
	require.Len(t, app.Spec.Source.Kustomize.Images, 1)
}

func TestParseApplicationYAML_MultiDocument(t *testing.T) {
	yamlData := []byte(`---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: app-one
spec:
  project: default
  source:
    repoURL: https://github.com/example/repo1.git
    targetRevision: main
    path: app1
  destination:
    server: https://kubernetes.default.svc
    namespace: ns1
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: app-two
spec:
  project: default
  source:
    repoURL: https://github.com/example/repo2.git
    targetRevision: main
    path: app2
  destination:
    server: https://kubernetes.default.svc
    namespace: ns2
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	require.Len(t, apps, 2)
	assert.Equal(t, "app-one", apps[0].Name)
	assert.Equal(t, "app-two", apps[1].Name)
}

func TestParseApplicationYAML_SkipsNonApplicationKind(t *testing.T) {
	yamlData := []byte(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-an-app
data:
  key: value
`)
	apps, err := parseApplicationYAML(yamlData)
	require.NoError(t, err)
	assert.Empty(t, apps)
}

func TestParseApplicationYAML_EmptyInput(t *testing.T) {
	apps, err := parseApplicationYAML([]byte(""))
	require.NoError(t, err)
	assert.Empty(t, apps)
}

func TestLoadRepoCreds(t *testing.T) {
	// Create a temporary creds file
	tmpDir := t.TempDir()
	credsFile := filepath.Join(tmpDir, "creds.yaml")

	credsYAML := `repos:
  - repo: https://github.com/myorg/private-repo.git
    username: deploy-bot
    password: ghp_secrettoken123
  - repo: git@github.com:myorg/ssh-repo.git
    sshPrivateKey: |
      -----BEGIN OPENSSH PRIVATE KEY-----
      test-key-data
      -----END OPENSSH PRIVATE KEY-----
`
	err := os.WriteFile(credsFile, []byte(credsYAML), 0o600)
	require.NoError(t, err)

	creds, err := loadRepoCreds(credsFile)
	require.NoError(t, err)
	require.NotNil(t, creds)

	// Check HTTPS creds
	repo := lookupRepoCreds("https://github.com/myorg/private-repo.git", creds)
	assert.Equal(t, "deploy-bot", repo.Username)
	assert.Equal(t, "ghp_secrettoken123", repo.Password)

	// Check SSH creds
	repo = lookupRepoCreds("git@github.com:myorg/ssh-repo.git", creds)
	assert.Contains(t, repo.SSHPrivateKey, "test-key-data")
}

func TestLoadRepoCreds_EmptyPath(t *testing.T) {
	creds, err := loadRepoCreds("")
	require.NoError(t, err)
	assert.Nil(t, creds)
}

func TestLoadRepoCreds_FileNotFound(t *testing.T) {
	_, err := loadRepoCreds("/nonexistent/file.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error reading repo creds file")
}

func TestLookupRepoCreds_NilCreds(t *testing.T) {
	repo := lookupRepoCreds("https://github.com/example/repo.git", nil)
	assert.Equal(t, "https://github.com/example/repo.git", repo.Repo)
	// Should have no credentials set
	assert.Empty(t, repo.Username)
	assert.Empty(t, repo.Password)
	assert.Empty(t, repo.SSHPrivateKey)
}

func TestLookupRepoCreds_NoMatch(t *testing.T) {
	creds := map[string]*argoappv1.Repository{
		"https://github.com/other/repo.git": {
			Repo:     "https://github.com/other/repo.git",
			Username: "user",
			Password: "pass",
		},
	}

	repo := lookupRepoCreds("https://github.com/example/repo.git", creds)
	assert.Equal(t, "https://github.com/example/repo.git", repo.Repo)
	assert.Empty(t, repo.Username)
}

func TestSplitYAMLDocuments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{
			name:     "single document",
			input:    "key: value\n",
			expected: 1,
		},
		{
			name:     "two documents",
			input:    "key1: value1\n---\nkey2: value2\n",
			expected: 2,
		},
		{
			name:     "leading separator",
			input:    "---\nkey: value\n",
			expected: 1,
		},
		{
			name:     "empty",
			input:    "",
			expected: 0,
		},
		{
			name:     "multiple separators",
			input:    "---\na: 1\n---\nb: 2\n---\nc: 3\n",
			expected: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docs := splitYAMLDocuments([]byte(tt.input))
			assert.Len(t, docs, tt.expected)
		})
	}
}

func TestReadApplicationsFromFileOrStdin_File(t *testing.T) {
	tmpDir := t.TempDir()
	appFile := filepath.Join(tmpDir, "app.yaml")

	appYAML := `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app
spec:
  project: default
  source:
    repoURL: https://github.com/example/repo.git
    targetRevision: main
    path: manifests
  destination:
    server: https://kubernetes.default.svc
    namespace: default
`
	err := os.WriteFile(appFile, []byte(appYAML), 0o644)
	require.NoError(t, err)

	apps, err := readApplicationsFromFileOrStdin(appFile)
	require.NoError(t, err)
	require.Len(t, apps, 1)
	assert.Equal(t, "test-app", apps[0].Name)
}

func TestReadApplicationsFromFileOrStdin_FileNotFound(t *testing.T) {
	_, err := readApplicationsFromFileOrStdin("/nonexistent/app.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error reading file")
}
