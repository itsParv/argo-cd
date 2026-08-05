package commands

import (
	"context"
	"fmt"
	"os"
	"strconv"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/common"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	apppathutil "github.com/argoproj/argo-cd/v3/util/app/path"
	"github.com/argoproj/argo-cd/v3/util/config"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/templates"
)

// repoCredsFile is the YAML schema for the --repo-creds-file flag.
type repoCredsFile struct {
	Repositories []argoappv1.Repository `json:"repositories"`
}

// NewApplicationRenderCommand returns a new instance of an `argocd app render` command
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	var (
		fileURL            string
		localPath          string
		repoCredsPath      string
		kubeVersion        string
		apiVersions        []string
		noKubeCredsFallback bool
		argocdNamespace    string
	)
	command := &cobra.Command{
		Use:   "render",
		Short: "Render manifests from an Application YAML file offline",
		Long: `Render manifests from an Application YAML file without requiring a running ArgoCD server.

This command reads an Application resource from a local YAML file, clones the referenced
source repositories (or uses a local path), and renders the manifests using the same
pipeline that ArgoCD uses internally (Helm template, Kustomize build, or plain YAML).

The output is valid multi-document YAML that can be piped directly into kubectl diff or kubectl apply.`,
		Example: templates.Examples(`
  # Render manifests from an Application YAML using a local checkout
  argocd app render -f app.yaml --local-path /path/to/repo

  # Render manifests by auto-cloning the repo at the specified revision
  argocd app render -f app.yaml

  # Render with private repo credentials
  argocd app render -f app.yaml --repo-creds-file creds.yaml

  # Render and diff against a live cluster
  argocd app render -f app.yaml --local-path /path/to/repo | kubectl diff -f -

  # Render a Helm app with a specific Kubernetes version
  argocd app render -f helm-app.yaml --local-path /path/to/chart --kube-version 1.28.0
		`),
		Run: func(c *cobra.Command, args []string) {
			ctx := c.Context()

			if fileURL == "" {
				c.HelpFunc()(c, args)
				log.Fatal("--file is required")
			}

			// 1. Load the Application from file
			app, err := loadApplicationFromFile(fileURL)
			errors.CheckError(err)

			// 2. Load repo credentials if provided
			repoCreds, err := loadRepoCreds(repoCredsPath)
			errors.CheckError(err)

			// 2b. Fall back to loading creds from ArgoCD repository secrets in the cluster
			if repoCredsPath == "" && !noKubeCredsFallback {
				kubeCreds, err := loadRepoCredsFromKube(ctx, argocdNamespace)
				if err != nil {
					log.Debugf("Could not load repo credentials from cluster: %v", err)
				} else {
					for k, v := range kubeCreds {
						if _, exists := repoCreds[k]; !exists {
							repoCreds[k] = v
						}
					}
				}
			}

			// 3. Get all sources
			sources := app.Spec.GetSources()
			if len(sources) == 0 {
				log.Fatal("Application has no sources defined")
			}
			hasMultipleSources := app.Spec.HasMultipleSources()

			// 4. Build refSources map and gitRepoPaths from ref-only sources
			var cleanups []func()
			defer func() {
				for _, fn := range cleanups {
					fn()
				}
			}()

			refSources := make(map[string]*argoappv1.RefTarget)
			// gitRepoPaths maps normalized repo URLs to their local checkout paths.
			// This is required for resolving $ref/path value files in multi-source apps.
			gitRepoPaths := utilio.NewRandomizedTempPaths("")
			if hasMultipleSources {
				for i := range sources {
					src := &sources[i]
					if !isRefOnlySource(src) {
						continue
					}
					repo := findRepoForSource(src.RepoURL, repoCreds)
					repoRoot, cleanup, err := resolveSourceRoot(ctx, src, repo, localPath)
					if err != nil {
						log.Fatalf("Failed to resolve ref source %q: %v", src.Ref, err)
					}
					if cleanup != nil {
						cleanups = append(cleanups, cleanup)
					}
					refSources[src.Ref] = &argoappv1.RefTarget{
						Repo:           *repo,
						TargetRevision: src.TargetRevision,
					}
					gitRepoPaths.Add(git.NormalizeGitURL(src.RepoURL), repoRoot)
				}
			}

			// 5. Render manifests for each non-ref source
			var allManifests []string
			for i := range sources {
				src := &sources[i]
				if isRefOnlySource(src) {
					continue
				}

				repo := findRepoForSource(src.RepoURL, repoCreds)
				repoRoot, cleanup, err := resolveSourceRoot(ctx, src, repo, localPath)
				if err != nil {
					log.Fatalf("Failed to resolve source %d (%s): %v", i, src.RepoURL, err)
				}
				if cleanup != nil {
					cleanups = append(cleanups, cleanup)
				}

				appPath, err := apppathutil.Path(repoRoot, src.Path)
				if err != nil {
					log.Fatalf("Failed to resolve app path %q in repo root: %v", src.Path, err)
				}

				manifests, err := renderSource(ctx, app, *src, repo, repoRoot, appPath, refSources, hasMultipleSources, kubeVersion, apiVersions, gitRepoPaths)
				if err != nil {
					log.Fatalf("Failed to render source %d (%s): %v", i, src.RepoURL, err)
				}
				allManifests = append(allManifests, manifests...)
			}

			// 6. Output as kubectl-compatible YAML
			for _, m := range allManifests {
				obj, err := argoappv1.UnmarshalToUnstructured(m)
				errors.CheckError(err)
				yamlBytes, err := yaml.Marshal(obj)
				errors.CheckError(err)
				fmt.Println("---")
				fmt.Printf("%s", yamlBytes)
			}
		},
	}

	command.Flags().StringVarP(&fileURL, "file", "f", "", "Path to the Application YAML file (required)")
	command.Flags().StringVar(&localPath, "local-path", "", "Use this local directory as the repo root instead of cloning")
	command.Flags().StringVar(&repoCredsPath, "repo-creds-file", "", "Path to YAML file with repository credentials")
	command.Flags().StringVar(&kubeVersion, "kube-version", "1.31.0", "Kubernetes version to use for Helm/Kustomize rendering")
	command.Flags().StringSliceVar(&apiVersions, "api-versions", nil, "Kubernetes API versions to pass to Helm for template capabilities")
	command.Flags().BoolVar(&noKubeCredsFallback, "no-kube-creds-fallback", false, "Do not fall back to reading repository credentials from ArgoCD secrets in the cluster")
	command.Flags().StringVar(&argocdNamespace, "argocd-namespace", "argocd", "Namespace where ArgoCD repository secrets are stored (used for kube creds fallback)")

	return command
}

// loadApplicationFromFile reads an Application resource from a YAML file.
func loadApplicationFromFile(fileURL string) (*argoappv1.Application, error) {
	data, err := os.ReadFile(fileURL)
	if err != nil {
		return nil, fmt.Errorf("error reading application file %q: %w", fileURL, err)
	}

	var app argoappv1.Application
	err = config.Unmarshal(data, &app)
	if err != nil {
		return nil, fmt.Errorf("error parsing application YAML from %q: %w", fileURL, err)
	}

	if app.Spec.Source == nil && len(app.Spec.Sources) == 0 && app.Spec.SourceHydrator == nil {
		return nil, fmt.Errorf("application %q has no sources defined", fileURL)
	}

	return &app, nil
}

// loadRepoCreds loads repository credentials from a YAML file.
// Returns an empty map if no file is provided.
func loadRepoCreds(path string) (map[string]*argoappv1.Repository, error) {
	result := make(map[string]*argoappv1.Repository)
	if path == "" {
		return result, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("error reading repo credentials file %q: %w", path, err)
	}

	var credsFile repoCredsFile
	err = yaml.Unmarshal(data, &credsFile)
	if err != nil {
		return nil, fmt.Errorf("error parsing repo credentials file %q: %w", path, err)
	}

	for i := range credsFile.Repositories {
		repo := &credsFile.Repositories[i]
		normalizedURL := git.NormalizeGitURL(repo.Repo)
		result[normalizedURL] = repo
	}

	return result, nil
}

// findRepoForSource looks up credentials for a source's repo URL.
// Returns a Repository with at least the Repo URL set.
func findRepoForSource(repoURL string, creds map[string]*argoappv1.Repository) *argoappv1.Repository {
	normalizedURL := git.NormalizeGitURL(repoURL)
	if repo, ok := creds[normalizedURL]; ok {
		return repo
	}
	// Fall back to a repo with no credentials (public repo)
	return &argoappv1.Repository{Repo: repoURL}
}

// isRefOnlySource returns true if a source is a ref-only source
// (used only to provide value files to other sources in multi-source apps).
func isRefOnlySource(src *argoappv1.ApplicationSource) bool {
	return src.Ref != "" && src.Path == "" && src.Chart == ""
}

// resolveSourceRoot returns the local filesystem root for a source.
// If localPath is provided, it is used directly. Otherwise, the repo is cloned to a temp dir.
// Returns the repo root path and an optional cleanup function.
func resolveSourceRoot(ctx context.Context, src *argoappv1.ApplicationSource, repo *argoappv1.Repository, localPath string) (string, func(), error) {
	if localPath != "" {
		return localPath, nil, nil
	}

	return cloneRepo(ctx, repo, src.TargetRevision)
}

// cloneRepo clones a git repository to a temporary directory at the specified revision.
// It resolves symbolic refs (e.g. HEAD, branch names) to commit SHAs via LsRemote before
// fetching, matching the reposerver's newClientResolveRevision flow.
// Returns the repo root, a cleanup function, and any error.
func cloneRepo(ctx context.Context, repo *argoappv1.Repository, revision string) (string, func(), error) {
	tmpDir, err := os.MkdirTemp("", "argocd-render-*")
	if err != nil {
		return "", nil, fmt.Errorf("error creating temp dir: %w", err)
	}
	cleanup := func() {
		if removeErr := os.RemoveAll(tmpDir); removeErr != nil {
			log.Warnf("Failed to clean up temp dir %s: %v", tmpDir, removeErr)
		}
	}

	creds := repo.GetGitCreds(&git.NoopCredsStore{})

	gitClient, err := git.NewClientExt(repo.Repo, tmpDir, creds, repo.IsInsecure(), repo.IsLFSEnabled(), repo.Proxy, repo.NoProxy)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("error creating git client for %s: %w", repo.Repo, err)
	}

	err = gitClient.Init()
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("error initializing git repo %s: %w", repo.Repo, err)
	}

	// Resolve symbolic refs (HEAD, branch names, semver constraints) to a concrete
	// commit SHA — this mirrors the reposerver's newClientResolveRevision() flow.
	resolvedRevision, err := gitClient.LsRemote(revision)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("error resolving revision %q from %s: %w", revision, repo.Repo, err)
	}

	err = gitClient.Fetch(ctx, resolvedRevision, repo.Depth)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("error fetching revision %q from %s: %w", resolvedRevision, repo.Repo, err)
	}

	_, err = gitClient.Checkout(ctx, resolvedRevision, false, true)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("error checking out revision %q from %s: %w", resolvedRevision, repo.Repo, err)
	}

	return tmpDir, cleanup, nil
}

// renderSource renders manifests for a single source using ArgoCD's GenerateManifests pipeline.
func renderSource(
	ctx context.Context,
	app *argoappv1.Application,
	source argoappv1.ApplicationSource,
	repo *argoappv1.Repository,
	repoRoot string,
	appPath string,
	refSources map[string]*argoappv1.RefTarget,
	hasMultipleSources bool,
	kubeVersion string,
	apiVersions []string,
	gitRepoPaths utilio.TempPaths,
) ([]string, error) {
	appName := app.Name
	if appName == "" {
		appName = "render"
	}
	namespace := app.Spec.Destination.Namespace

	req := &apiclient.ManifestRequest{
		Repo:               repo,
		Revision:           source.TargetRevision,
		AppName:            appName,
		Namespace:          namespace,
		ApplicationSource:  &source,
		HasMultipleSources: hasMultipleSources,
		RefSources:         refSources,
		KubeVersion:        kubeVersion,
		ApiVersions:        apiVersions,
		ProjectName:        app.Spec.Project,
		// Enable all source types for offline rendering
		EnabledSourceTypes: map[string]bool{
			"Helm":      true,
			"Kustomize": true,
			"Directory": true,
			"Plugin":    true,
		},
	}

	res, err := repository.GenerateManifests(
		ctx,
		appPath,
		repoRoot,
		source.TargetRevision,
		req,
		true, // isLocal
		&git.NoopCredsStore{},
		resource.MustParse("0"), // no size limit
		gitRepoPaths,
	)
	if err != nil {
		return nil, err
	}

	return res.Manifests, nil
}

// loadRepoCredsFromKube reads ArgoCD repository secrets from the current kube context.
// It lists secrets with label argocd.argoproj.io/secret-type=repository in the given namespace
// and converts them to Repository objects using the same field mapping as the ArgoCD reposerver.
func loadRepoCredsFromKube(ctx context.Context, namespace string) (map[string]*argoappv1.Repository, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	restConfig, err := kubeConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("error loading kubeconfig: %w", err)
	}

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("error creating kubernetes client: %w", err)
	}

	return loadRepoCredsFromKubeClient(ctx, kubeClient, namespace)
}

// loadRepoCredsFromKubeClient reads ArgoCD repository secrets using the provided kubernetes client.
// Separated from loadRepoCredsFromKube to allow testing with a fake client.
func loadRepoCredsFromKubeClient(ctx context.Context, kubeClient kubernetes.Interface, namespace string) (map[string]*argoappv1.Repository, error) {
	labelSelector := fmt.Sprintf("%s=%s", common.LabelKeySecretType, common.LabelValueSecretTypeRepository)
	secrets, err := kubeClient.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("error listing repository secrets: %w", err)
	}

	result := make(map[string]*argoappv1.Repository)
	for i := range secrets.Items {
		repo := secretToRepo(&secrets.Items[i])
		if repo.Repo == "" {
			continue
		}
		normalizedURL := git.NormalizeGitURL(repo.Repo)
		result[normalizedURL] = repo
	}
	return result, nil
}

// secretToRepo converts a Kubernetes Secret with the ArgoCD repository secret format
// into a Repository object. This mirrors the field mapping in util/db/repository_secrets.go
// secretToRepository (which is unexported).
func secretToRepo(secret *corev1.Secret) *argoappv1.Repository {
	repo := &argoappv1.Repository{
		Name:                              string(secret.Data["name"]),
		Repo:                              string(secret.Data["url"]),
		Username:                          string(secret.Data["username"]),
		Password:                          string(secret.Data["password"]),
		BearerToken:                       string(secret.Data["bearerToken"]),
		SSHPrivateKey:                     string(secret.Data["sshPrivateKey"]),
		TLSClientCertData:                 string(secret.Data["tlsClientCertData"]),
		TLSClientCertKey:                  string(secret.Data["tlsClientCertKey"]),
		Type:                              string(secret.Data["type"]),
		GithubAppPrivateKey:               string(secret.Data["githubAppPrivateKey"]),
		GitHubAppEnterpriseBaseURL:        string(secret.Data["githubAppEnterpriseBaseUrl"]),
		Proxy:                             string(secret.Data["proxy"]),
		NoProxy:                           string(secret.Data["noProxy"]),
		Project:                           string(secret.Data["project"]),
		GCPServiceAccountKey:              string(secret.Data["gcpServiceAccountKey"]),
		AzureServicePrincipalClientId:     string(secret.Data["azureServicePrincipalClientId"]),
		AzureServicePrincipalClientSecret: string(secret.Data["azureServicePrincipalClientSecret"]),
		AzureServicePrincipalTenantId:     string(secret.Data["azureServicePrincipalTenantId"]),
		AzureActiveDirectoryEndpoint:      string(secret.Data["azureActiveDirectoryEndpoint"]),
	}

	repo.Insecure = secretBool(secret, "insecure")
	repo.InsecureIgnoreHostKey = secretBool(secret, "insecureIgnoreHostKey")
	repo.EnableLFS = secretBool(secret, "enableLfs")
	repo.EnableOCI = secretBool(secret, "enableOCI")
	repo.InsecureOCIForceHttp = secretBool(secret, "insecureOCIForceHttp")
	repo.ForceHttpBasicAuth = secretBool(secret, "forceHttpBasicAuth")
	repo.UseAzureWorkloadIdentity = secretBool(secret, "useAzureWorkloadIdentity")
	repo.GithubAppId = secretInt(secret, "githubAppID")
	repo.GithubAppInstallationId = secretInt(secret, "githubAppInstallationID")
	repo.Depth = secretInt(secret, "depth")

	return repo
}

func secretBool(secret *corev1.Secret, key string) bool {
	val, ok := secret.Data[key]
	if !ok {
		return false
	}
	b, _ := strconv.ParseBool(string(val))
	return b
}

func secretInt(secret *corev1.Secret, key string) int64 {
	val, ok := secret.Data[key]
	if !ok {
		return 0
	}
	i, _ := strconv.ParseInt(string(val), 10, 64)
	return i
}
