package commands

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	argocommon "github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/git"
)

// renderCredsFile is the on-disk YAML schema accepted by --repo-creds.
//
// The shape mirrors what argocd-cm historically documented for local
// bootstrapping: two top-level keys, `repositories` and
// `repositoryCredentials`, each a list of Repository / RepoCreds objects.
// Argo CD proper now stores these in Kubernetes Secrets, but a single YAML
// file remains the least-surprise way to hand credentials to a CLI running
// outside a cluster.
type renderCredsFile struct {
	Repositories          []*v1alpha1.Repository `json:"repositories,omitempty"`
	RepositoryCredentials []*v1alpha1.RepoCreds  `json:"repositoryCredentials,omitempty"`
}

// renderCredsProvider resolves repository credentials for
// `argocd app render`.  It composes two sources in a strict priority order:
//
//  1. A local YAML file (--repo-creds). Longest-prefix repoURL match wins.
//  2. argocd-managed Secrets in the argocd namespace of the active
//     kubeconfig context.  Only consulted when a URL is not matched by (1)
//     AND a kubeconfig is discoverable.
//
// When neither source matches a URL, a Repository with only the URL set is
// returned — the caller can then attempt an unauthenticated fetch and let
// git surface the real error.
type renderCredsProvider struct {
	fileRepos []*v1alpha1.Repository
	fileCreds []*v1alpha1.RepoCreds

	kubeClient kubernetes.Interface
	namespace  string

	// cache of secret-derived repos/creds; populated lazily on first kube hit.
	kubeRepos []*v1alpha1.Repository
	kubeCreds []*v1alpha1.RepoCreds
	kubeReady bool
}

// newRenderCredsProvider builds a provider by loading the optional file
// and preparing a lazily-initialised kubeconfig client.  The kubeconfig
// lookup is deferred so callers who only need file-based creds do not pay
// for a client-go config load.
func newRenderCredsProvider(credsFile, namespace string) (*renderCredsProvider, error) {
	p := &renderCredsProvider{namespace: namespace}
	if credsFile != "" {
		data, err := os.ReadFile(credsFile)
		if err != nil {
			return nil, fmt.Errorf("read --repo-creds file: %w", err)
		}
		var parsed renderCredsFile
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			return nil, fmt.Errorf("parse --repo-creds file: %w", err)
		}
		p.fileRepos = parsed.Repositories
		p.fileCreds = parsed.RepositoryCredentials
	}
	return p, nil
}

// ensureKubeClient lazily builds a Kubernetes client from the ambient
// kubeconfig.  Missing kubeconfig is not an error — callers should treat
// it as "no fallback available".
func (p *renderCredsProvider) ensureKubeClient() {
	if p.kubeReady {
		return
	}
	p.kubeReady = true
	loading := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loading, overrides).ClientConfig()
	if err != nil {
		return
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return
	}
	p.kubeClient = client
}

// loadKubeRepos populates the cached kube-secret-derived slices on first
// use.  It is a no-op if the kube client is unavailable.
func (p *renderCredsProvider) loadKubeRepos(ctx context.Context) {
	p.ensureKubeClient()
	if p.kubeClient == nil {
		return
	}
	if p.kubeRepos != nil || p.kubeCreds != nil {
		return
	}
	selector := argocommon.LabelKeySecretType + "=" + argocommon.LabelValueSecretTypeRepository
	if secrets, err := p.kubeClient.CoreV1().Secrets(p.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector}); err == nil {
		for i := range secrets.Items {
			if repo := secretToRepoRender(&secrets.Items[i]); repo != nil {
				p.kubeRepos = append(p.kubeRepos, repo)
			}
		}
	}
	credsSelector := argocommon.LabelKeySecretType + "=" + argocommon.LabelValueSecretTypeRepoCreds
	if secrets, err := p.kubeClient.CoreV1().Secrets(p.namespace).List(ctx, metav1.ListOptions{LabelSelector: credsSelector}); err == nil {
		for i := range secrets.Items {
			if c := secretToRepoCredsRender(&secrets.Items[i]); c != nil {
				p.kubeCreds = append(p.kubeCreds, c)
			}
		}
	}
}

// GetRepository resolves credentials for the given repoURL, matching the
// signature used by argo.GetRefSources so this provider can be passed
// directly as the repo lookup function.
//
// Resolution order:
//  1. Exact/normalised match in the file's `repositories` list.
//  2. Longest-prefix match in the file's `repositoryCredentials` list.
//  3. Same, but against Secrets pulled from the argocd namespace.
//  4. Fallback: bare Repository with only the URL set.
func (p *renderCredsProvider) GetRepository(ctx context.Context, repoURL, _ string) (*v1alpha1.Repository, error) {
	if repo := matchRepository(p.fileRepos, repoURL); repo != nil {
		return applyCreds(repo, matchRepoCreds(p.fileCreds, repoURL)), nil
	}
	if creds := matchRepoCreds(p.fileCreds, repoURL); creds != nil {
		return applyCreds(&v1alpha1.Repository{Repo: repoURL}, creds), nil
	}
	p.loadKubeRepos(ctx)
	if repo := matchRepository(p.kubeRepos, repoURL); repo != nil {
		return applyCreds(repo, matchRepoCreds(p.kubeCreds, repoURL)), nil
	}
	if creds := matchRepoCreds(p.kubeCreds, repoURL); creds != nil {
		return applyCreds(&v1alpha1.Repository{Repo: repoURL}, creds), nil
	}
	return &v1alpha1.Repository{Repo: repoURL}, nil
}

// GetHelmAndOCIRepos returns every helm/oci-typed repository and repo-cred
// known to the provider, in a stable order.  These are passed unfiltered
// into apiclient.ManifestRequest so helm can resolve chart dependencies
// against private registries.
func (p *renderCredsProvider) GetHelmAndOCIRepos(ctx context.Context) ([]*v1alpha1.Repository, []*v1alpha1.RepoCreds) {
	p.loadKubeRepos(ctx)
	var repos []*v1alpha1.Repository
	var creds []*v1alpha1.RepoCreds
	for _, r := range append(append([]*v1alpha1.Repository{}, p.fileRepos...), p.kubeRepos...) {
		if r == nil {
			continue
		}
		t := strings.ToLower(r.Type)
		if t == "helm" || t == "oci" {
			repos = append(repos, r)
		}
	}
	for _, c := range append(append([]*v1alpha1.RepoCreds{}, p.fileCreds...), p.kubeCreds...) {
		if c == nil {
			continue
		}
		t := strings.ToLower(c.Type)
		if t == "helm" || t == "oci" {
			creds = append(creds, c)
		}
	}
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].Repo < repos[j].Repo })
	sort.SliceStable(creds, func(i, j int) bool { return creds[i].URL < creds[j].URL })
	return repos, creds
}

// matchRepository returns the entry whose URL matches the argument, using
// the same git.SameURL semantics ArgoDB uses server-side.  Nil on no match.
func matchRepository(repos []*v1alpha1.Repository, repoURL string) *v1alpha1.Repository {
	for _, r := range repos {
		if r == nil {
			continue
		}
		if git.SameURL(r.Repo, repoURL) {
			return r.DeepCopy()
		}
	}
	return nil
}

// matchRepoCreds does a longest-prefix match against the repo URL — mirror
// of the algorithm util/db uses for credential template resolution.
func matchRepoCreds(creds []*v1alpha1.RepoCreds, repoURL string) *v1alpha1.RepoCreds {
	normalized := git.NormalizeGitURL(repoURL)
	if normalized == "" {
		normalized = repoURL
	}
	var best *v1alpha1.RepoCreds
	bestLen := -1
	for _, c := range creds {
		if c == nil {
			continue
		}
		credURL := git.NormalizeGitURL(c.URL)
		if credURL == "" {
			credURL = c.URL
		}
		if credURL == "" {
			continue
		}
		if strings.HasPrefix(normalized, credURL) && len(credURL) > bestLen {
			best = c
			bestLen = len(credURL)
		}
	}
	if best == nil {
		return nil
	}
	return best.DeepCopy()
}

// applyCreds overlays a RepoCreds template onto a Repository, only filling
// fields that the Repository itself leaves empty.  Repository-level values
// always win — this matches how argocd-repo-server merges credentials.
func applyCreds(repo *v1alpha1.Repository, creds *v1alpha1.RepoCreds) *v1alpha1.Repository {
	if repo == nil {
		return nil
	}
	if creds == nil {
		return repo
	}
	if repo.Username == "" {
		repo.Username = creds.Username
	}
	if repo.Password == "" {
		repo.Password = creds.Password
	}
	if repo.SSHPrivateKey == "" {
		repo.SSHPrivateKey = creds.SSHPrivateKey
	}
	if repo.TLSClientCertData == "" {
		repo.TLSClientCertData = creds.TLSClientCertData
	}
	if repo.TLSClientCertKey == "" {
		repo.TLSClientCertKey = creds.TLSClientCertKey
	}
	if repo.GithubAppPrivateKey == "" {
		repo.GithubAppPrivateKey = creds.GithubAppPrivateKey
	}
	if repo.GithubAppId == 0 {
		repo.GithubAppId = creds.GithubAppId
	}
	if repo.GithubAppInstallationId == 0 {
		repo.GithubAppInstallationId = creds.GithubAppInstallationId
	}
	if repo.GitHubAppEnterpriseBaseURL == "" {
		repo.GitHubAppEnterpriseBaseURL = creds.GitHubAppEnterpriseBaseURL
	}
	if repo.Proxy == "" {
		repo.Proxy = creds.Proxy
	}
	if repo.NoProxy == "" {
		repo.NoProxy = creds.NoProxy
	}
	if repo.GCPServiceAccountKey == "" {
		repo.GCPServiceAccountKey = creds.GCPServiceAccountKey
	}
	if repo.BearerToken == "" {
		repo.BearerToken = creds.BearerToken
	}
	if !repo.ForceHttpBasicAuth {
		repo.ForceHttpBasicAuth = creds.ForceHttpBasicAuth
	}
	if !repo.EnableOCI {
		repo.EnableOCI = creds.EnableOCI
	}
	if repo.Type == "" && creds.Type != "" {
		repo.Type = creds.Type
	}
	repo.InheritedCreds = true
	return repo
}

// secretToRepoRender is a minimal reproduction of util/db.secretToRepository
// covering the fields that matter for offline rendering.  The upstream
// helper is package-private, so we recreate the essentials here rather than
// widening its API surface.
func secretToRepoRender(secret *corev1.Secret) *v1alpha1.Repository {
	if secret == nil || len(secret.Data) == 0 {
		return nil
	}
	repo := &v1alpha1.Repository{
		Repo:                       string(secret.Data["url"]),
		Username:                   string(secret.Data["username"]),
		Password:                   string(secret.Data["password"]),
		SSHPrivateKey:              string(secret.Data["sshPrivateKey"]),
		TLSClientCertData:          string(secret.Data["tlsClientCertData"]),
		TLSClientCertKey:           string(secret.Data["tlsClientCertKey"]),
		Type:                       string(secret.Data["type"]),
		Name:                       string(secret.Data["name"]),
		Project:                    string(secret.Data["project"]),
		Proxy:                      string(secret.Data["proxy"]),
		NoProxy:                    string(secret.Data["noProxy"]),
		GCPServiceAccountKey:       string(secret.Data["gcpServiceAccountKey"]),
		GithubAppPrivateKey:        string(secret.Data["githubAppPrivateKey"]),
		GitHubAppEnterpriseBaseURL: string(secret.Data["githubAppEnterpriseBaseUrl"]),
		BearerToken:                string(secret.Data["bearerToken"]),
	}
	if repo.Repo == "" {
		return nil
	}
	repo.Insecure = boolFromBytes(secret.Data["insecure"])
	repo.EnableLFS = boolFromBytes(secret.Data["enableLfs"])
	repo.EnableOCI = boolFromBytes(secret.Data["enableOCI"])
	repo.ForceHttpBasicAuth = boolFromBytes(secret.Data["forceHttpBasicAuth"])
	if v := int64FromBytes(secret.Data["githubAppID"]); v != 0 {
		repo.GithubAppId = v
	}
	if v := int64FromBytes(secret.Data["githubAppInstallationID"]); v != 0 {
		repo.GithubAppInstallationId = v
	}
	return repo
}

// secretToRepoCredsRender is the RepoCreds analogue of secretToRepoRender.
func secretToRepoCredsRender(secret *corev1.Secret) *v1alpha1.RepoCreds {
	if secret == nil || len(secret.Data) == 0 {
		return nil
	}
	creds := &v1alpha1.RepoCreds{
		URL:                        string(secret.Data["url"]),
		Username:                   string(secret.Data["username"]),
		Password:                   string(secret.Data["password"]),
		SSHPrivateKey:              string(secret.Data["sshPrivateKey"]),
		TLSClientCertData:          string(secret.Data["tlsClientCertData"]),
		TLSClientCertKey:           string(secret.Data["tlsClientCertKey"]),
		Type:                       string(secret.Data["type"]),
		Proxy:                      string(secret.Data["proxy"]),
		NoProxy:                    string(secret.Data["noProxy"]),
		GCPServiceAccountKey:       string(secret.Data["gcpServiceAccountKey"]),
		GithubAppPrivateKey:        string(secret.Data["githubAppPrivateKey"]),
		GitHubAppEnterpriseBaseURL: string(secret.Data["githubAppEnterpriseBaseUrl"]),
		BearerToken:                string(secret.Data["bearerToken"]),
	}
	if creds.URL == "" {
		return nil
	}
	creds.EnableOCI = boolFromBytes(secret.Data["enableOCI"])
	creds.ForceHttpBasicAuth = boolFromBytes(secret.Data["forceHttpBasicAuth"])
	if v := int64FromBytes(secret.Data["githubAppID"]); v != 0 {
		creds.GithubAppId = v
	}
	if v := int64FromBytes(secret.Data["githubAppInstallationID"]); v != 0 {
		creds.GithubAppInstallationId = v
	}
	return creds
}

func boolFromBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	v, err := strconv.ParseBool(strings.TrimSpace(string(b)))
	if err != nil {
		return false
	}
	return v
}

func int64FromBytes(b []byte) int64 {
	if len(b) == 0 {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}
