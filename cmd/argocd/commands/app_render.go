package commands

// argocd app render — fully offline manifest generation for CI.
//
// Reads an Argo CD Application YAML from disk, clones every referenced git
// source into a temp workspace, and drives the repo-server's GenerateManifests
// function in-process. No argocd-server, no repo-server, no cluster required.
// Output is multi-doc YAML that can be piped straight into `kubectl diff -f -`.
//
// Handled: Helm (values files, inline values, valuesObject, parameters),
// Kustomize, multi-source apps with $-ref value files, and private git repos
// via a --repo-creds-file or a kubeconfig-based Secret fallback.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// offlineCredsFile is the on-disk schema for --repo-creds-file. It maps a git
// or Helm repo URL to the credentials Argo CD would normally read from a
// Kubernetes Secret. Only the fields relevant to authenticating a clone are
// exposed; TLS, GitHub-App, GCP, and Azure paths piggyback on the standard
// v1alpha1.Repository fields via GetGitCreds.
type offlineCredsFile struct {
	Repositories []offlineRepoCreds `json:"repositories"`
}

type offlineRepoCreds struct {
	URL                 string `json:"url"`
	Type                string `json:"type,omitempty"` // git|helm; defaults to git
	Username            string `json:"username,omitempty"`
	Password            string `json:"password,omitempty"`
	SSHPrivateKey       string `json:"sshPrivateKey,omitempty"`
	Insecure            bool   `json:"insecure,omitempty"`
	EnableLFS           bool   `json:"enableLfs,omitempty"`
	TLSClientCertData   string `json:"tlsClientCertData,omitempty"`
	TLSClientCertKey    string `json:"tlsClientCertKey,omitempty"`
	GithubAppPrivateKey string `json:"githubAppPrivateKey,omitempty"`
	GithubAppID         int64  `json:"githubAppID,omitempty"`
	GithubAppInstID     int64  `json:"githubAppInstallationID,omitempty"`
	Proxy               string `json:"proxy,omitempty"`
	NoProxy             string `json:"noProxy,omitempty"`
}

// credLookup is the resolver contract used by the render pipeline. It hides
// the difference between "creds from a file" and "creds from a live kube
// context reading argocd-* Secrets"; both are pre-materialized as
// *v1alpha1.Repository so downstream code has one path.
type credLookup func(repoURL string) *argoappv1.Repository

// NewApplicationRenderCommand returns `argocd app render`. Kept next to
// NewApplicationManifestsCommand in app.go so the two commands (server-side
// and offline) sit side-by-side in `--help`.
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	var (
		appFile          string
		credsFile        string
		argocdNamespace  string
		kubeContext      string
		kubeVersion      string
		apiVersions      []string
		valueFilesSchemes []string
		disableKubeFallback bool
	)
	cmd := &cobra.Command{
		Use:   "render",
		Short: "Render manifests for an Application YAML fully offline",
		Long: `Render manifests for an Application YAML using Argo CD's rendering
pipeline in-process, without contacting an Argo CD server. The output is
multi-doc YAML suitable for piping to 'kubectl diff -f -' or committing as
a golden file in CI.

Credentials for private repos are resolved in this order:
  1. --repo-creds-file (URL -> {username,password,sshPrivateKey,...})
  2. Live kube context: argocd-repo-* Secrets in --argocd-namespace
     (skipped when --no-kube-creds-fallback is set or no context exists).

The command handles Helm sources (valueFiles, inline values, valuesObject,
parameters), Kustomize sources, and multi-source Applications including
$-prefixed value-file refs.`,
		Example: `  # Render a single-source Helm application, diff against the cluster
  argocd app render --file app.yaml | kubectl diff -f -

  # Multi-source app with a private repo, no kube access in CI
  argocd app render --file app.yaml \
    --repo-creds-file .argocd-creds.yaml \
    --no-kube-creds-fallback`,
		Run: func(c *cobra.Command, args []string) {
			if appFile == "" {
				log.Fatal("--file is required")
			}
			out, err := renderApplicationOffline(c.Context(), renderOpts{
				appFile:             appFile,
				credsFile:           credsFile,
				argocdNamespace:     argocdNamespace,
				kubeContext:         kubeContext,
				kubeVersion:         kubeVersion,
				apiVersions:         apiVersions,
				valueFilesSchemes:   valueFilesSchemes,
				disableKubeFallback: disableKubeFallback,
			})
			errors.CheckError(err)
			_, _ = os.Stdout.Write(out)
		},
	}
	cmd.Flags().StringVarP(&appFile, "file", "f", "", "Path to the Application YAML to render")
	cmd.Flags().StringVar(&credsFile, "repo-creds-file", "", "Path to a YAML file mapping repo URLs to credentials")
	cmd.Flags().StringVar(&argocdNamespace, "argocd-namespace", "argocd", "Namespace to read argocd-repo-* Secrets from when falling back to a live kube context")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "kubeconfig context to use for the Secret fallback (default: current context)")
	cmd.Flags().StringVar(&kubeVersion, "kube-version", "", "Kubernetes version reported to Helm/Kustomize (e.g. 1.30.0)")
	cmd.Flags().StringArrayVar(&apiVersions, "api-versions", nil, "Kubernetes API versions reported to Helm (repeat flag). Example: --api-versions apps/v1 --api-versions networking.k8s.io/v1")
	cmd.Flags().StringArrayVar(&valueFilesSchemes, "value-file-schemes", []string{"http", "https"}, "Allowed URL schemes for remote Helm value files")
	cmd.Flags().BoolVar(&disableKubeFallback, "no-kube-creds-fallback", false, "Do not attempt to read repo Secrets from a live kube context")
	return cmd
}

type renderOpts struct {
	appFile             string
	credsFile           string
	argocdNamespace     string
	kubeContext         string
	kubeVersion         string
	apiVersions         []string
	valueFilesSchemes   []string
	disableKubeFallback bool
}

// renderApplicationOffline is the pure entry point (no cobra deps) so it can be
// exercised by unit tests and by /workflows harnesses without spinning a CLI.
func renderApplicationOffline(ctx context.Context, opts renderOpts) ([]byte, error) {
	appBytes, err := os.ReadFile(opts.appFile)
	if err != nil {
		return nil, fmt.Errorf("read application file: %w", err)
	}
	app := &argoappv1.Application{}
	if err := yaml.Unmarshal(appBytes, app); err != nil {
		return nil, fmt.Errorf("parse application YAML: %w", err)
	}
	if app.Kind != "" && app.Kind != "Application" {
		return nil, fmt.Errorf("expected kind Application, got %q", app.Kind)
	}

	lookup, err := buildCredLookup(ctx, opts)
	if err != nil {
		return nil, err
	}

	sources := app.Spec.GetSources()
	if len(sources) == 0 {
		return nil, fmt.Errorf("application has no sources")
	}
	hasMultiple := app.Spec.HasMultipleSources()

	// Pre-clone every source (rendering *and* ref-only). Ref-only sources need
	// to live in gitRepoPaths so getResolvedValueFiles can find $ref/path.yaml.
	// Rendering sources need a real appPath to feed into GenerateManifests.
	workRoot, err := os.MkdirTemp("", "argocd-render-")
	if err != nil {
		return nil, fmt.Errorf("mkdir workspace: %w", err)
	}
	defer os.RemoveAll(workRoot)

	gitRepoPaths := utilio.NewRandomizedTempPaths(workRoot)
	cloned := map[string]string{} // normalized URL -> checkout dir

	for i := range sources {
		src := &sources[i]
		if src.RepoURL == "" || src.IsHelm() {
			// Helm chart repos are not git-clonable; helmTemplate handles them
			// via q.Repos + q.HelmRepoCreds. Skip cloning.
			continue
		}
		norm := git.NormalizeGitURL(src.RepoURL)
		if _, ok := cloned[norm]; ok {
			continue
		}
		dir, err := cloneOffline(ctx, src.RepoURL, src.TargetRevision, lookup(src.RepoURL), workRoot)
		if err != nil {
			return nil, fmt.Errorf("clone %s @ %s: %w", src.RepoURL, src.TargetRevision, err)
		}
		cloned[norm] = dir
		gitRepoPaths.Add(norm, dir)
	}

	// Build a RefSources map keyed by ref name -> RefTarget. Only meaningful
	// for multi-source apps but harmless to populate unconditionally.
	refSources := map[string]*argoappv1.RefTarget{}
	if hasMultiple {
		for i := range sources {
			src := sources[i]
			if src.Ref == "" {
				continue
			}
			refRepo := lookup(src.RepoURL)
			if refRepo == nil {
				refRepo = &argoappv1.Repository{Repo: src.RepoURL}
			}
			refSources["$"+src.Ref] = &argoappv1.RefTarget{
				Repo:           *refRepo,
				TargetRevision: src.TargetRevision,
				Chart:          src.Chart,
			}
		}
	}

	// Aggregate creds for helmTemplate's chart-repo path.
	repos, helmRepoCreds := aggregateHelmCreds(sources, lookup)

	var allManifests []string
	for i := range sources {
		src := sources[i]
		// Ref-only sources (no path, no chart) do not produce manifests.
		if src.Ref != "" && src.Path == "" && src.Chart == "" {
			continue
		}
		appPath, err := resolveAppPath(&src, cloned)
		if err != nil {
			return nil, err
		}
		repoRoot := appPath
		if !src.IsHelm() {
			repoRoot = cloned[git.NormalizeGitURL(src.RepoURL)]
			if repoRoot == "" {
				repoRoot = appPath
			}
		}
		repo := lookup(src.RepoURL)
		if repo == nil {
			repo = &argoappv1.Repository{Repo: src.RepoURL, Type: sourceRepoType(&src)}
		}
		req := &repoapiclient.ManifestRequest{
			Repo:               repo,
			Repos:              repos,
			HelmRepoCreds:      helmRepoCreds,
			AppLabelKey:        "app.kubernetes.io/instance",
			AppName:            app.Name,
			Namespace:          app.Spec.Destination.Namespace,
			ApplicationSource:  &src,
			KubeVersion:        opts.kubeVersion,
			ApiVersions:        opts.apiVersions,
			TrackingMethod:     string(argoappv1.TrackingMethodAnnotation),
			ProjectName:        app.Spec.Project,
			HasMultipleSources: hasMultiple,
			RefSources:         refSources,
			HelmOptions:        &argoappv1.HelmOptions{ValuesFileSchemes: opts.valueFilesSchemes},
		}
		res, err := repository.GenerateManifests(
			ctx,
			appPath,
			repoRoot,
			src.TargetRevision,
			req,
			false, // isLocal=false: we're using a real (though offline-cloned) checkout
			git.NoopCredsStore{},
			resource.MustParse("0"),
			gitRepoPaths,
		)
		if err != nil {
			return nil, fmt.Errorf("render source %d (%s): %w", i, src.RepoURL, err)
		}
		allManifests = append(allManifests, res.Manifests...)
	}

	return manifestsToYAMLStream(allManifests)
}

// resolveAppPath returns the on-disk directory GenerateManifests should treat
// as the source root. For Helm chart repos this is the working root (helm pull
// happens inside helmTemplate). For git sources it is the checked-out repo
// plus source.Path.
func resolveAppPath(src *argoappv1.ApplicationSource, cloned map[string]string) (string, error) {
	if src.IsHelm() {
		// helmTemplate downloads the chart into appPath; give it a scratch dir.
		dir, err := os.MkdirTemp("", "helm-chart-")
		if err != nil {
			return "", err
		}
		return dir, nil
	}
	root, ok := cloned[git.NormalizeGitURL(src.RepoURL)]
	if !ok {
		return "", fmt.Errorf("no clone available for %s", src.RepoURL)
	}
	p := filepath.Join(root, src.Path)
	// Prevent path escapes (belt-and-suspenders; source.Path is user input).
	if rel, err := filepath.Rel(root, p); err != nil || rel == ".." || (len(rel) >= 3 && rel[:3] == "../") {
		return "", fmt.Errorf("source path %q escapes repo root", src.Path)
	}
	return p, nil
}

func sourceRepoType(src *argoappv1.ApplicationSource) string {
	if src.IsHelm() {
		return "helm"
	}
	return "git"
}

// aggregateHelmCreds collects one Repository entry and one RepoCreds entry per
// distinct Helm chart repo referenced by any source. This mirrors what the
// argocd-server would send in a ManifestRequest.
func aggregateHelmCreds(sources argoappv1.ApplicationSources, lookup credLookup) ([]*argoappv1.Repository, []*argoappv1.RepoCreds) {
	seen := map[string]bool{}
	var repos []*argoappv1.Repository
	var creds []*argoappv1.RepoCreds
	for i := range sources {
		src := sources[i]
		if !src.IsHelm() {
			continue
		}
		if seen[src.RepoURL] {
			continue
		}
		seen[src.RepoURL] = true
		r := lookup(src.RepoURL)
		if r == nil {
			r = &argoappv1.Repository{Repo: src.RepoURL, Type: "helm"}
		} else {
			// Force type=helm; a creds-file entry may omit it.
			r.Type = "helm"
		}
		repos = append(repos, r)
		creds = append(creds, &argoappv1.RepoCreds{
			URL:                 r.Repo,
			Username:            r.Username,
			Password:            r.Password,
			TLSClientCertData:   r.TLSClientCertData,
			TLSClientCertKey:    r.TLSClientCertKey,
			GithubAppPrivateKey: r.GithubAppPrivateKey,
			GithubAppId:         r.GithubAppId,
			GithubAppInstallationId: r.GithubAppInstallationId,
		})
	}
	return repos, creds
}

// cloneOffline shallow-clones repoURL@revision into a new subdirectory of
// workRoot and returns that directory. Uses argo-cd's own git client so behavior
// (submodules, LFS, custom transports) matches what the repo-server would do.
func cloneOffline(ctx context.Context, repoURL, revision string, repo *argoappv1.Repository, workRoot string) (string, error) {
	if repo == nil {
		repo = &argoappv1.Repository{Repo: repoURL}
	}
	dir, err := os.MkdirTemp(workRoot, "src-")
	if err != nil {
		return "", err
	}
	client, err := git.NewClientExt(
		repoURL,
		dir,
		repo.GetGitCreds(git.NoopCredsStore{}),
		repo.IsInsecure(),
		repo.EnableLFS,
		repo.Proxy,
		"",
	)
	if err != nil {
		return "", err
	}
	if err := client.Init(); err != nil {
		return "", fmt.Errorf("git init: %w", err)
	}
	// Resolve tag/branch to a SHA up front so `Fetch` grabs the right ref.
	target := revision
	if target == "" {
		target = "HEAD"
	}
	sha, err := client.LsRemote(target)
	if err != nil {
		// LsRemote can't resolve raw SHAs on some servers; fall back to fetching
		// the ref name directly.
		sha = target
	}
	if err := client.Fetch(ctx, sha, 1); err != nil {
		// Retry without shallow depth: some servers reject depth on non-branches.
		if err2 := client.Fetch(ctx, sha, 0); err2 != nil {
			return "", fmt.Errorf("git fetch %s: %w", sha, err)
		}
	}
	if _, err := client.Checkout(ctx, sha, true, true); err != nil {
		return "", fmt.Errorf("git checkout %s: %w", sha, err)
	}
	return dir, nil
}

// buildCredLookup composes the two credential sources in the order documented
// on the CLI: file first, then live kube context. It returns a closure so
// callers stay decoupled from the source-of-truth choice.
func buildCredLookup(ctx context.Context, opts renderOpts) (credLookup, error) {
	fileCreds := map[string]*argoappv1.Repository{}
	if opts.credsFile != "" {
		raw, err := os.ReadFile(opts.credsFile)
		if err != nil {
			return nil, fmt.Errorf("read creds file: %w", err)
		}
		var parsed offlineCredsFile
		if err := yaml.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse creds file: %w", err)
		}
		for _, e := range parsed.Repositories {
			fileCreds[git.NormalizeGitURL(e.URL)] = &argoappv1.Repository{
				Repo:                    e.URL,
				Type:                    e.Type,
				Username:                e.Username,
				Password:                e.Password,
				SSHPrivateKey:           e.SSHPrivateKey,
				Insecure:                e.Insecure,
				EnableLFS:               e.EnableLFS,
				TLSClientCertData:       e.TLSClientCertData,
				TLSClientCertKey:        e.TLSClientCertKey,
				GithubAppPrivateKey:     e.GithubAppPrivateKey,
				GithubAppId:             e.GithubAppID,
				GithubAppInstallationId: e.GithubAppInstID,
				Proxy:                   e.Proxy,
			}
		}
	}

	// Kube fallback is lazy — only reach for it if the file doesn't answer.
	var kubeSecrets map[string]*argoappv1.Repository
	loadKube := func() {
		if kubeSecrets != nil || opts.disableKubeFallback {
			return
		}
		secrets, err := readArgoRepoSecrets(ctx, opts.kubeContext, opts.argocdNamespace)
		if err != nil {
			log.Debugf("kube fallback unavailable: %v", err)
			kubeSecrets = map[string]*argoappv1.Repository{}
			return
		}
		kubeSecrets = secrets
	}

	return func(repoURL string) *argoappv1.Repository {
		norm := git.NormalizeGitURL(repoURL)
		if r, ok := fileCreds[norm]; ok {
			return r
		}
		loadKube()
		if r, ok := kubeSecrets[norm]; ok {
			return r
		}
		return nil
	}, nil
}

// readArgoRepoSecrets is the CLI-side entry point: it constructs a Kubernetes
// clientset from the kubeconfig (respecting --kube-context) and delegates the
// listing + mapping to listArgoRepoSecrets. Split this way so tests can inject
// a fake clientset without touching disk or a real kube context.
func readArgoRepoSecrets(ctx context.Context, contextName, namespace string) (map[string]*argoappv1.Repository, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{}
	if contextName != "" {
		overrides.CurrentContext = contextName
	}
	restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, err
	}
	return listArgoRepoSecrets(ctx, client, namespace)
}

// repoSecretsFromList converts a slice of Secrets (already filtered to
// argocd.argoproj.io/secret-type=repository) into the normalized URL map used
// by buildCredLookup. Extracted so unit tests can exercise the mapping logic
// without a live kube context.
func repoSecretsFromList(secrets []corev1.Secret) map[string]*argoappv1.Repository {
	out := map[string]*argoappv1.Repository{}
	for i := range secrets {
		repo := secretToRepository(&secrets[i])
		if repo == nil || repo.Repo == "" {
			continue
		}
		out[git.NormalizeGitURL(repo.Repo)] = repo
	}
	return out
}

// listArgoRepoSecrets lists Secrets labeled argocd.argoproj.io/secret-type=repository
// in `namespace` using the provided client and materializes each into a
// *v1alpha1.Repository keyed by its normalized URL. Extracted from
// readArgoRepoSecrets so tests can inject a fake clientset without touching
// disk or a real kube context.
func listArgoRepoSecrets(ctx context.Context, client kubernetes.Interface, namespace string) (map[string]*argoappv1.Repository, error) {
	list, err := client.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "argocd.argoproj.io/secret-type=repository",
	})
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return nil, fmt.Errorf("no access to Secrets in %s: %w", namespace, err)
		}
		return nil, err
	}
	return repoSecretsFromList(list.Items), nil
}

// secretToRepository mirrors the field mapping argocd-server performs when it
// materializes a repo-Secret. Only string/int64 fields relevant to authentication
// are copied; anything else (connection state, timestamps) is not needed for
// rendering.
func secretToRepository(s *corev1.Secret) *argoappv1.Repository {
	if s == nil {
		return nil
	}
	get := func(k string) string { return string(s.Data[k]) }
	repo := &argoappv1.Repository{
		Repo:                get("url"),
		Type:                get("type"),
		Username:            get("username"),
		Password:            get("password"),
		SSHPrivateKey:       get("sshPrivateKey"),
		TLSClientCertData:   get("tlsClientCertData"),
		TLSClientCertKey:    get("tlsClientCertKey"),
		GithubAppPrivateKey: get("githubAppPrivateKey"),
		Proxy:               get("proxy"),
	}
	// int64 fields ship as ASCII in Secrets — best-effort parse; zero on error.
	if v := get("githubAppID"); v != "" {
		fmt.Sscanf(v, "%d", &repo.GithubAppId)
	}
	if v := get("githubAppInstallationID"); v != "" {
		fmt.Sscanf(v, "%d", &repo.GithubAppInstallationId)
	}
	if v := get("insecure"); v == "true" {
		repo.Insecure = true
	}
	if v := get("enableLfs"); v == "true" {
		repo.EnableLFS = true
	}
	return repo
}

// manifestsToYAMLStream turns the JSON-encoded manifests GenerateManifests
// returns into a single multi-doc YAML byte stream terminated with '---'.
// Empty manifests are skipped so kubectl doesn't see a stray null document.
func manifestsToYAMLStream(jsons []string) ([]byte, error) {
	var out []byte
	for _, m := range jsons {
		if m == "" {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal([]byte(m), obj); err != nil {
			return nil, fmt.Errorf("decode manifest: %w", err)
		}
		y, err := yaml.Marshal(obj.Object)
		if err != nil {
			return nil, fmt.Errorf("encode manifest to yaml: %w", err)
		}
		out = append(out, []byte("---\n")...)
		out = append(out, y...)
	}
	return out, nil
}
