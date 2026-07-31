package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/templates"
)

// NewApplicationRenderCommand returns a new instance of an `argocd app render` command
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	var (
		appFile       string
		repoCredsFile string
		kubeVersion   string
		apiVersions   []string
	)
	command := &cobra.Command{
		Use:   "render",
		Short: "Render manifests of an application from a local YAML file, fully offline",
		Long: `Render manifests for an ArgoCD Application from a local YAML file without
requiring a running ArgoCD server. This command uses ArgoCD's internal rendering
pipeline (Helm, Kustomize, plain YAML) to produce the same manifests that ArgoCD
would deploy. The output is valid YAML that can be piped directly into kubectl diff.

Supports:
  - Helm and Kustomize source types
  - Multi-source applications
  - Helm value files and inline value overrides from the Application spec
  - Private git repos using credentials from a repo-creds file`,
		Example: templates.Examples(`
  # Render manifests from a local Application YAML file
  argocd app render --file my-app.yaml

  # Read Application YAML from stdin
  cat my-app.yaml | argocd app render --file -

  # Use repo credentials for private repos
  argocd app render --file my-app.yaml --repo-creds-file creds.yaml

  # Specify Kubernetes version for Helm/Kustomize rendering
  argocd app render --file my-app.yaml --kube-version 1.28.0

  # Pipe into kubectl diff
  argocd app render --file my-app.yaml | kubectl diff -f -
		`),
		Run: func(c *cobra.Command, args []string) {
			ctx := c.Context()

			if appFile == "" {
				c.HelpFunc()(c, args)
				os.Exit(1)
			}

			// Parse Application YAML
			apps, err := readApplicationsFromFileOrStdin(appFile)
			errors.CheckError(err)

			if len(apps) == 0 {
				log.Fatal("No applications found in the provided file")
			}

			// Load repo credentials if provided
			repoCreds, err := loadRepoCreds(repoCredsFile)
			errors.CheckError(err)

			for _, app := range apps {
				manifests, err := renderApplicationManifests(ctx, app, repoCreds, kubeVersion, apiVersions)
				errors.CheckError(err)

				for _, m := range manifests {
					fmt.Println("---")
					yamlBytes, err := yaml.Marshal(m)
					errors.CheckError(err)
					fmt.Printf("%s", yamlBytes)
				}
			}
		},
	}
	command.Flags().StringVarP(&appFile, "file", "f", "", "Path to the Application YAML file (use '-' for stdin)")
	command.Flags().StringVar(&repoCredsFile, "repo-creds-file", "", "Path to a YAML file containing repository credentials (list of ArgoCD Repository objects)")
	command.Flags().StringVar(&kubeVersion, "kube-version", "", "Kubernetes version to use for Helm/Kustomize rendering (e.g. 1.28.0)")
	command.Flags().StringArrayVar(&apiVersions, "api-versions", []string{}, "Kubernetes API versions to pass to Helm/Kustomize for rendering")
	return command
}

// readApplicationsFromFileOrStdin reads Application objects from a file path or stdin
func readApplicationsFromFileOrStdin(fileURL string) ([]*argoappv1.Application, error) {
	var data []byte
	var err error

	if fileURL == "-" {
		data, err = os.ReadFile("/dev/stdin")
		if err != nil {
			return nil, fmt.Errorf("error reading from stdin: %w", err)
		}
	} else {
		data, err = os.ReadFile(fileURL)
		if err != nil {
			return nil, fmt.Errorf("error reading file %s: %w", fileURL, err)
		}
	}

	return parseApplicationYAML(data)
}

// parseApplicationYAML splits a multi-document YAML into Application objects
func parseApplicationYAML(data []byte) ([]*argoappv1.Application, error) {
	// Split multi-doc YAML
	docs := splitYAMLDocuments(data)
	var apps []*argoappv1.Application

	for _, doc := range docs {
		if len(doc) == 0 {
			continue
		}
		var app argoappv1.Application
		if err := yaml.Unmarshal(doc, &app); err != nil {
			return nil, fmt.Errorf("error unmarshaling Application YAML: %w", err)
		}
		// Validate that this actually looks like an Application
		if app.Kind != "" && app.Kind != "Application" {
			log.Warnf("Skipping non-Application resource of kind %q", app.Kind)
			continue
		}
		apps = append(apps, &app)
	}

	return apps, nil
}

// splitYAMLDocuments splits a byte slice into individual YAML documents
func splitYAMLDocuments(data []byte) [][]byte {
	var docs [][]byte
	var current []byte

	lines := splitLines(data)
	for _, line := range lines {
		if string(line) == "---" {
			if len(current) > 0 {
				docs = append(docs, current)
				current = nil
			}
			continue
		}
		current = append(current, line...)
		current = append(current, '\n')
	}
	if len(current) > 0 {
		docs = append(docs, current)
	}
	return docs
}

// splitLines splits data into lines, preserving the content of each line (without newline chars)
func splitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			line := data[start:i]
			// Trim trailing \r for Windows-style line endings
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			lines = append(lines, line)
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

// loadRepoCreds loads repository credentials from a YAML file
// The file should contain a list of ArgoCD Repository objects:
//
//	repos:
//	  - repo: https://github.com/myorg/myrepo
//	    username: user
//	    password: token
//	  - repo: git@github.com:myorg/other-repo
//	    sshPrivateKey: |
//	      -----BEGIN OPENSSH PRIVATE KEY-----
//	      ...
func loadRepoCreds(filePath string) (map[string]*argoappv1.Repository, error) {
	if filePath == "" {
		return nil, nil
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("error reading repo creds file %s: %w", filePath, err)
	}

	var credsFile struct {
		Repos []argoappv1.Repository `json:"repos" yaml:"repos"`
	}
	if err := yaml.Unmarshal(data, &credsFile); err != nil {
		return nil, fmt.Errorf("error unmarshaling repo creds file: %w", err)
	}

	result := make(map[string]*argoappv1.Repository, len(credsFile.Repos))
	for i := range credsFile.Repos {
		repo := &credsFile.Repos[i]
		normalizedURL := git.NormalizeGitURL(repo.Repo)
		result[normalizedURL] = repo
		// Also store by original URL for direct matching
		result[repo.Repo] = repo
	}
	return result, nil
}

// lookupRepoCreds finds repository credentials for a given repo URL
func lookupRepoCreds(repoURL string, creds map[string]*argoappv1.Repository) *argoappv1.Repository {
	if creds == nil {
		return &argoappv1.Repository{Repo: repoURL}
	}

	// Try exact match first
	if repo, ok := creds[repoURL]; ok {
		return repo
	}

	// Try normalized URL match
	normalizedURL := git.NormalizeGitURL(repoURL)
	if repo, ok := creds[normalizedURL]; ok {
		return repo
	}

	// No credentials found, return a repo with just the URL
	return &argoappv1.Repository{Repo: repoURL}
}

// renderApplicationManifests renders manifests for an Application using ArgoCD's internal rendering pipeline
func renderApplicationManifests(
	ctx context.Context,
	app *argoappv1.Application,
	repoCreds map[string]*argoappv1.Repository,
	kubeVersion string,
	apiVersions []string,
) ([]*unstructured.Unstructured, error) {
	sources := app.Spec.GetSources()
	if len(sources) == 0 {
		return nil, fmt.Errorf("application %q has no sources defined", app.Name)
	}

	hasMultipleSources := app.Spec.HasMultipleSources()

	// Build a map of ref sources for multi-source apps.
	// Ref sources are sources that have a Ref field set (used by other sources to
	// reference value files from a different repo).
	refSources := make(map[string]*argoappv1.RefTarget)

	// First pass: collect ref sources and clone their repos
	refRepoPaths := make(map[string]string) // ref name -> cloned repo path
	for i := range sources {
		src := &sources[i]
		if src.Ref != "" {
			repo := lookupRepoCreds(src.RepoURL, repoCreds)
			clonePath, err := cloneRepo(ctx, repo, src.TargetRevision)
			if err != nil {
				return nil, fmt.Errorf("error cloning ref source %q (%s): %w", src.Ref, src.RepoURL, err)
			}
			defer os.RemoveAll(clonePath) //nolint:errcheck

			refSources["$"+src.Ref] = &argoappv1.RefTarget{
				Repo:           *repo,
				TargetRevision: src.TargetRevision,
				Chart:          src.Chart,
			}
			refRepoPaths[src.Ref] = clonePath
		}
	}

	// Second pass: render manifests for each non-ref source
	var allManifests []*unstructured.Unstructured

	for i := range sources {
		src := &sources[i]

		// Skip ref-only sources (they provide values to other sources, not manifests)
		if src.IsRef() && src.Path == "" && !src.IsHelm() {
			continue
		}

		repo := lookupRepoCreds(src.RepoURL, repoCreds)

		manifests, err := renderSingleSource(ctx, app, src, repo, refSources, refRepoPaths, hasMultipleSources, kubeVersion, apiVersions)
		if err != nil {
			srcLabel := src.RepoURL
			if src.Name != "" {
				srcLabel = src.Name
			}
			return nil, fmt.Errorf("error rendering source %d (%s): %w", i+1, srcLabel, err)
		}
		allManifests = append(allManifests, manifests...)
	}

	return allManifests, nil
}

// renderSingleSource renders manifests for a single ApplicationSource
func renderSingleSource(
	ctx context.Context,
	app *argoappv1.Application,
	source *argoappv1.ApplicationSource,
	repo *argoappv1.Repository,
	refSources map[string]*argoappv1.RefTarget,
	refRepoPaths map[string]string,
	hasMultipleSources bool,
	kubeVersion string,
	apiVersions []string,
) ([]*unstructured.Unstructured, error) {
	// Clone the source repo
	repoRoot, err := cloneRepo(ctx, repo, source.TargetRevision)
	if err != nil {
		return nil, fmt.Errorf("error cloning repository %s: %w", repo.Repo, err)
	}
	defer os.RemoveAll(repoRoot) //nolint:errcheck

	// Determine the app path within the repo
	appPath := repoRoot
	if source.Path != "" {
		appPath = filepath.Join(repoRoot, source.Path)
	}

	// Validate the appPath exists
	if _, err := os.Stat(appPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("path %q does not exist in repository %s", source.Path, repo.Repo)
	}

	// Build TempPaths for ref sources (maps normalized repo URL -> cloned path)
	gitRepoPaths := utilio.NewRandomizedTempPaths(os.TempDir())
	for refName, refPath := range refRepoPaths {
		// RefSources are looked up by repo URL in the rendering pipeline
		if refTarget, ok := refSources["$"+refName]; ok {
			normalizedURL := git.NormalizeGitURL(refTarget.Repo.Repo)
			gitRepoPaths.Add(normalizedURL, refPath)
		}
	}

	// Use the app name, defaulting to metadata.name
	appName := app.Name
	if appName == "" {
		appName = "offline-render"
	}

	namespace := app.Spec.Destination.Namespace

	// Build the ManifestRequest — the same structure the reposerver uses
	manifestRequest := &repoapiclient.ManifestRequest{
		Repo:              repo,
		Revision:          source.TargetRevision,
		AppLabelKey:       "app.kubernetes.io/instance",
		AppName:           appName,
		Namespace:         namespace,
		ApplicationSource: source,
		KubeVersion:       kubeVersion,
		ApiVersions:       apiVersions,
		TrackingMethod:    "label",
		HasMultipleSources: hasMultipleSources,
		RefSources:        refSources,
		ProjectSourceRepos: []string{"*"},
		ProjectName:       app.Spec.Project,
		NoCache:           true,
		NoRevisionCache:   true,
		EnabledSourceTypes: map[string]bool{
			"Helm":      true,
			"Kustomize": true,
			"Directory": true,
			"Plugin":    true,
		},
	}

	// Call ArgoCD's GenerateManifests — the same function used by the reposerver
	res, err := repository.GenerateManifests(
		ctx,
		appPath,
		repoRoot,
		source.TargetRevision,
		manifestRequest,
		true, // isLocal
		&git.NoopCredsStore{},
		resource.MustParse("0"), // no size limit for offline rendering
		gitRepoPaths,
	)
	if err != nil {
		return nil, fmt.Errorf("error generating manifests: %w", err)
	}

	// Convert JSON manifests to unstructured objects
	var result []*unstructured.Unstructured
	for _, manifest := range res.Manifests {
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal([]byte(manifest), obj); err != nil {
			return nil, fmt.Errorf("error unmarshaling manifest: %w", err)
		}
		result = append(result, obj)
	}

	return result, nil
}

// cloneRepo clones a git repository to a temporary directory and checks out the specified revision.
// Uses the same fetch-then-checkout logic as ArgoCD's reposerver to handle branches, tags, and HEAD.
func cloneRepo(ctx context.Context, repo *argoappv1.Repository, revision string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "argocd-render-*")
	if err != nil {
		return "", fmt.Errorf("error creating temp directory: %w", err)
	}

	creds := repo.GetGitCreds(&git.NoopCredsStore{})

	gitClient, err := git.NewClientExt(
		repo.Repo,
		tmpDir,
		creds,
		repo.IsInsecure(),
		repo.EnableLFS,
		repo.Proxy,
		repo.NoProxy,
	)
	if err != nil {
		os.RemoveAll(tmpDir) //nolint:errcheck
		return "", fmt.Errorf("error creating git client for %s: %w", repo.Repo, err)
	}

	err = gitClient.Init()
	if err != nil {
		os.RemoveAll(tmpDir) //nolint:errcheck
		return "", fmt.Errorf("error initializing git repo: %w", err)
	}

	// Fetch with no explicit revision first to get all refs (branches, tags).
	// This mirrors the reposerver's checkoutRevision logic.
	err = gitClient.Fetch(ctx, "", 0)
	if err != nil {
		os.RemoveAll(tmpDir) //nolint:errcheck
		return "", fmt.Errorf("error fetching repository %s: %w", repo.Repo, err)
	}

	_, err = gitClient.Checkout(ctx, revision, false, false)
	if err != nil {
		// Checkout failed — the revision might be a specific ref not in the default refspec.
		// Try fetching the exact revision and checking out FETCH_HEAD (same fallback as reposerver).
		log.Infof("Failed to checkout revision %s, fetching it explicitly: %v", revision, err)
		err = gitClient.Fetch(ctx, revision, 0)
		if err != nil {
			os.RemoveAll(tmpDir) //nolint:errcheck
			return "", fmt.Errorf("error fetching revision %s: %w", revision, err)
		}
		_, err = gitClient.Checkout(ctx, "FETCH_HEAD", false, false)
		if err != nil {
			os.RemoveAll(tmpDir) //nolint:errcheck
			return "", fmt.Errorf("error checking out revision %s: %w", revision, err)
		}
	}

	return tmpDir, nil
}
