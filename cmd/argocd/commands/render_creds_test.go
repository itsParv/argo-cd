package commands

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// TestNewRenderCredsProvider_ParseFile asserts a well-formed --repo-creds
// file is parsed into the expected slices.
func TestNewRenderCredsProvider_ParseFile(t *testing.T) {
	content := `repositories:
- repo: https://github.com/example/private.git
  username: alice
  password: token
  type: git
- repo: https://charts.example.com
  type: helm
  username: helmuser
  password: helmpass
repositoryCredentials:
- url: https://github.com/example
  username: default
  password: default-token
`
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	p, err := newRenderCredsProvider(path, "argocd")
	require.NoError(t, err)
	require.Len(t, p.fileRepos, 2)
	require.Len(t, p.fileCreds, 1)
	assert.Equal(t, "alice", p.fileRepos[0].Username)
	assert.Equal(t, "helm", p.fileRepos[1].Type)
	assert.Equal(t, "default", p.fileCreds[0].Username)
}

// TestGetRepository_ExactMatch returns the repo entry when the URL matches.
func TestGetRepository_ExactMatch(t *testing.T) {
	p := &renderCredsProvider{
		fileRepos: []*v1alpha1.Repository{
			{Repo: "https://github.com/example/private.git", Username: "alice", Password: "s3cret"},
		},
	}
	repo, err := p.GetRepository(context.Background(), "https://github.com/example/private.git", "default")
	require.NoError(t, err)
	assert.Equal(t, "alice", repo.Username)
	assert.Equal(t, "s3cret", repo.Password)
}

// TestGetRepository_LongestPrefix asserts longest-prefix creds win when the
// repo itself is not listed but a repo-cred prefix matches.
func TestGetRepository_LongestPrefix(t *testing.T) {
	p := &renderCredsProvider{
		fileCreds: []*v1alpha1.RepoCreds{
			{URL: "https://github.com", Username: "org", Password: "org-token"},
			{URL: "https://github.com/example", Username: "team", Password: "team-token"},
		},
	}
	repo, err := p.GetRepository(context.Background(), "https://github.com/example/nested.git", "default")
	require.NoError(t, err)
	// Longest matching prefix is https://github.com/example, so we expect team creds.
	assert.Equal(t, "team", repo.Username)
	assert.Equal(t, "team-token", repo.Password)
}

// TestGetRepository_NoMatchReturnsBareRepo returns a Repository with only
// the URL set when neither file nor kubeconfig fallback matches.
func TestGetRepository_NoMatchReturnsBareRepo(t *testing.T) {
	p := &renderCredsProvider{}
	repo, err := p.GetRepository(context.Background(), "https://public.example.com/oss.git", "default")
	require.NoError(t, err)
	assert.Equal(t, "https://public.example.com/oss.git", repo.Repo)
	assert.Empty(t, repo.Username)
	assert.Empty(t, repo.Password)
}

// TestGetHelmAndOCIRepos filters by type and returns a stable order.
func TestGetHelmAndOCIRepos(t *testing.T) {
	p := &renderCredsProvider{
		fileRepos: []*v1alpha1.Repository{
			{Repo: "https://z.example.com", Type: "helm"},
			{Repo: "https://a.example.com", Type: "helm"},
			{Repo: "https://git.example.com", Type: "git"}, // filtered out
			{Repo: "oci://registry.example.com", Type: "oci"},
		},
		fileCreds: []*v1alpha1.RepoCreds{
			{URL: "https://z-creds.example.com", Type: "helm"},
			{URL: "https://a-creds.example.com", Type: "helm"},
			{URL: "https://git-creds.example.com", Type: "git"}, // filtered out
		},
	}
	repos, creds := p.GetHelmAndOCIRepos(context.Background())
	require.Len(t, repos, 3)
	require.Len(t, creds, 2)
	// Repos sorted by URL.
	assert.Equal(t, "https://a.example.com", repos[0].Repo)
	assert.Equal(t, "https://z.example.com", repos[1].Repo)
	assert.Equal(t, "oci://registry.example.com", repos[2].Repo)
	assert.Equal(t, "https://a-creds.example.com", creds[0].URL)
	assert.Equal(t, "https://z-creds.example.com", creds[1].URL)
}

// TestApplyCreds overlays RepoCreds onto Repository, respecting existing
// Repository-level values (Repository wins).
func TestApplyCreds(t *testing.T) {
	repo := &v1alpha1.Repository{Repo: "https://example.com/x", Username: "override"}
	creds := &v1alpha1.RepoCreds{URL: "https://example.com", Username: "template", Password: "template-pw"}
	out := applyCreds(repo, creds)
	// Repository.Username wins because it was already set.
	assert.Equal(t, "override", out.Username)
	// Password was blank, so template value fills in.
	assert.Equal(t, "template-pw", out.Password)
	assert.True(t, out.InheritedCreds)
}
