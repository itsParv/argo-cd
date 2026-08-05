package commands

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/askpass"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	settingsutil "github.com/argoproj/argo-cd/v3/util/settings"
)

// renderOptions holds the flags for the `argocd app render` command.
type renderOptions struct {
	files           []string
	secretsDir      string
	kubeConfig      string
	kubeContext     string
	argocdNamespace string
	kubeVersion     string
	apiVersions     []string
	projectOverride string
	output          string
}

// NewApplicationRenderCommand returns a new instance of an `argocd app render` command.
//
// Unlike `argocd app manifests`, this command renders manifests fully offline: it does not
// talk to an ArgoCD API server or repo-server. It reads an Application manifest from a local
// file, resolves repository credentials from ArgoCD's secret store (either a live cluster via
// kubeconfig or a directory of exported secrets), clones each source, and runs ArgoCD's real
// manifest generation pipeline in-process. The result is byte-for-byte what ArgoCD would
// deploy, printed as a multi-document YAML stream suitable for `kubectl diff`.
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	opts := &renderOptions{}
	command := &cobra.Command{
		Use:   "render",
		Short: "Render an application's manifests locally without a running ArgoCD server",
		Long: `Render an application's manifests fully offline using ArgoCD's rendering pipeline.

The command reads one or more Application manifests from local files and renders the same
manifests that 'argocd app manifests' would produce against a live server, but without
requiring an ArgoCD API server or repo-server. Repository credentials are read from ArgoCD's
secret store, git sources are cloned at their target revision, and Helm/Kustomize sources are
rendered in-process.

The output is a multi-document YAML stream that can be piped directly into 'kubectl diff':

    argocd app render -f my-app.yaml --secrets-dir ./exported-secrets | kubectl diff -f -

Credentials are resolved either from a directory of exported ArgoCD secrets (--secrets-dir,
preferred) or from a live cluster via the current kubeconfig context.

Note: rendered Secret manifests are printed with their data intact (so 'kubectl diff' is
meaningful). Handle the output accordingly. Config Management Plugin (CMP) sources are not
supported offline.`,
		Example: `  # Render an app using credentials exported from the cluster
  argocd app render -f my-app.yaml --secrets-dir ./secrets

  # Render an app reading credentials from the live cluster and diff against it
  argocd app render -f my-app.yaml -n argocd | kubectl diff -f -

  # Pin the Kubernetes version used by Helm .Capabilities
  argocd app render -f my-app.yaml --secrets-dir ./secrets --kube-version 1.30.0`,
		Run: func(c *cobra.Command, _ []string) {
			ctx := c.Context()
			if len(opts.files) == 0 {
				errors.CheckError(stderrors.New("at least one --file is required"))
			}

			kubeClient, err := buildRenderKubeClient(opts)
			errors.CheckError(err)

			var rendered []*unstructured.Unstructured
			for _, file := range opts.files {
				app, err := loadApplicationFromFile(file)
				errors.CheckError(err)
				objs, err := renderApplication(ctx, app, opts, kubeClient)
				errors.CheckError(err)
				rendered = append(rendered, objs...)
			}

			printRenderedObjects(rendered, opts.output)
		},
	}
	command.Flags().StringArrayVarP(&opts.files, "file", "f", nil, "Path to an Application manifest to render. May be repeated to render multiple applications.")
	command.Flags().StringVar(&opts.secretsDir, "secrets-dir", "", "Directory (or file) of exported ArgoCD Secrets/ConfigMaps used to resolve repository credentials. Preferred over --kubeconfig when set.")
	command.Flags().StringVar(&opts.kubeConfig, "kubeconfig", "", "Path to a kubeconfig used to read ArgoCD credentials from a live cluster. Only used when --secrets-dir is empty.")
	command.Flags().StringVar(&opts.kubeContext, "context", "", "Kubeconfig context to use. Only used when --secrets-dir is empty.")
	command.Flags().StringVarP(&opts.argocdNamespace, "argocd-namespace", "n", "argocd", "Namespace where ArgoCD is installed (holds argocd-cm, argocd-secret and repository secrets).")
	command.Flags().StringVar(&opts.kubeVersion, "kube-version", "", "Kubernetes version reported to Helm .Capabilities and Kustomize. Defaults to the tooling default.")
	command.Flags().StringSliceVar(&opts.apiVersions, "api-versions", nil, "Comma-separated list of Kubernetes API versions reported to Helm .Capabilities.")
	command.Flags().StringVar(&opts.projectOverride, "project", "", "Override the project used for repository credential resolution. Defaults to the application's spec.project.")
	command.Flags().StringVarP(&opts.output, "output", "o", "yaml", "Output format. One of: yaml|json.")
	return command
}

// loadApplicationFromFile reads and decodes an Application manifest from a local file.
func loadApplicationFromFile(path string) (*argoappv1.Application, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read application file %q: %w", path, err)
	}
	var app argoappv1.Application
	if err := yaml.Unmarshal(data, &app); err != nil {
		return nil, fmt.Errorf("failed to parse application file %q: %w", path, err)
	}
	if app.Kind != "" && app.Kind != "Application" {
		return nil, fmt.Errorf("file %q is not an Application manifest (kind=%q)", path, app.Kind)
	}
	if len(app.Spec.GetSources()) == 0 {
		return nil, fmt.Errorf("application %q has no sources to render", app.Name)
	}
	return &app, nil
}

// buildRenderKubeClient builds the Kubernetes client used to read ArgoCD credentials. When
// --secrets-dir is provided it constructs a fake clientset seeded from the exported secrets so
// the exact same db/settings code path is exercised offline. Otherwise it builds a real client
// from the kubeconfig.
func buildRenderKubeClient(opts *renderOptions) (kubernetes.Interface, error) {
	if opts.secretsDir != "" {
		return buildFakeClientFromSecrets(opts.secretsDir, opts.argocdNamespace)
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.kubeConfig != "" {
		loadingRules.ExplicitPath = opts.kubeConfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if opts.kubeContext != "" {
		overrides.CurrentContext = opts.kubeContext
	}
	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to build kube client config (provide --secrets-dir for fully offline rendering): %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build kube client: %w", err)
	}
	return clientset, nil
}

// buildFakeClientFromSecrets loads exported Secret/ConfigMap manifests into a fake clientset.
// The argocd-cm ConfigMap and argocd-secret Secret are seeded with empty defaults when absent so
// the settings manager does not fail resolving them.
func buildFakeClientFromSecrets(secretsDir, namespace string) (kubernetes.Interface, error) {
	objs, err := readSecretObjects(secretsDir, namespace)
	if err != nil {
		return nil, err
	}
	hasCM := false
	hasSecret := false
	for _, o := range objs {
		switch typed := o.(type) {
		case *corev1.ConfigMap:
			if typed.Name == "argocd-cm" {
				hasCM = true
			}
		case *corev1.Secret:
			if typed.Name == "argocd-secret" {
				hasSecret = true
			}
		}
	}
	if !hasCM {
		objs = append(objs, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-cm",
				Namespace: namespace,
				Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
			},
		})
	}
	if !hasSecret {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-secret",
				Namespace: namespace,
			},
		})
	}
	return fake.NewSimpleClientset(objs...), nil
}

// readSecretObjects reads all Secret and ConfigMap manifests from a file or directory of YAML.
func readSecretObjects(path, namespace string) ([]runtime.Object, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("failed to stat --secrets-dir %q: %w", path, err)
	}
	var paths []string
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read --secrets-dir %q: %w", path, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".json") {
				paths = append(paths, filepath.Join(path, name))
			}
		}
	} else {
		paths = []string{path}
	}

	var objs []runtime.Object
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("failed to read %q: %w", p, err)
		}
		decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
		for {
			raw := &unstructured.Unstructured{}
			if err := decoder.Decode(raw); err != nil {
				if stderrors.Is(err, io.EOF) {
					break
				}
				return nil, fmt.Errorf("failed to decode %q: %w", p, err)
			}
			if raw.Object == nil {
				continue
			}
			obj, err := convertSecretObject(raw, namespace)
			if err != nil {
				return nil, fmt.Errorf("failed to convert object in %q: %w", p, err)
			}
			if obj != nil {
				objs = append(objs, obj)
			}
		}
	}
	return objs, nil
}

// convertSecretObject converts an unstructured manifest into a typed Secret or ConfigMap. Other
// kinds are ignored. The ArgoCD namespace is applied when the manifest omits it.
func convertSecretObject(raw *unstructured.Unstructured, namespace string) (runtime.Object, error) {
	if raw.GetNamespace() == "" {
		raw.SetNamespace(namespace)
	}
	data, err := raw.MarshalJSON()
	if err != nil {
		return nil, err
	}
	switch raw.GetKind() {
	case "Secret":
		secret := &corev1.Secret{}
		if err := yaml.Unmarshal(data, secret); err != nil {
			return nil, err
		}
		return secret, nil
	case "ConfigMap":
		cm := &corev1.ConfigMap{}
		if err := yaml.Unmarshal(data, cm); err != nil {
			return nil, err
		}
		return cm, nil
	default:
		return nil, nil
	}
}

// renderApplication renders all sources of a single application and returns the combined objects.
func renderApplication(ctx context.Context, app *argoappv1.Application, opts *renderOptions, kubeClient kubernetes.Interface) ([]*unstructured.Unstructured, error) {
	settingsMgr := settingsutil.NewSettingsManager(ctx, kubeClient, opts.argocdNamespace)
	argoDB := db.NewDB(opts.argocdNamespace, settingsMgr, kubeClient)

	appLabelKey, err := settingsMgr.GetAppInstanceLabelKey()
	if err != nil {
		return nil, fmt.Errorf("failed to read app instance label key: %w", err)
	}
	trackingMethod, err := settingsMgr.GetTrackingMethod()
	if err != nil {
		return nil, fmt.Errorf("failed to read tracking method: %w", err)
	}
	kustomizeOptions, err := settingsMgr.GetKustomizeSettings()
	if err != nil {
		return nil, fmt.Errorf("failed to read kustomize settings: %w", err)
	}

	// Start an in-process askpass server so cloning private HTTPS repositories works exactly as
	// it does in the repo-server (credentials are injected via GIT_ASKPASS rather than the env).
	sock := filepath.Join(os.TempDir(), "argocd-render-"+uuid.NewString()[:8]+".sock")
	if len(sock) > 100 {
		return nil, fmt.Errorf("askpass socket path is too long (%d chars): %s", len(sock), sock)
	}
	askpassServer := askpass.NewServer(sock)
	closer, err := askpassServer.Start(sock)
	if err != nil {
		return nil, fmt.Errorf("failed to start askpass server: %w", err)
	}
	defer func() { _ = closer.Close() }()

	project := app.Spec.Project
	if opts.projectOverride != "" {
		project = opts.projectOverride
	}

	sources := app.Spec.GetSources()
	hasMultiple := app.Spec.HasMultipleSources()

	refSources, err := argo.GetRefSources(ctx, sources, project, argoDB.GetRepository, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve ref sources: %w", err)
	}

	// gitRepoPaths must be populated with each cloned repo so that Helm value files referencing
	// $ref sources across sources can be resolved during manifest generation.
	tempPaths := utilio.NewRandomizedTempPaths(os.TempDir())
	var cleanupDirs []string
	defer func() {
		for _, d := range cleanupDirs {
			_ = os.RemoveAll(d)
		}
	}()

	var manifests []string
	for i := range sources {
		source := sources[i]
		if source.Plugin != nil {
			return nil, fmt.Errorf("source %d uses a Config Management Plugin, which is not supported by offline rendering", i+1)
		}

		repo, err := argoDB.GetRepository(ctx, source.RepoURL, project)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve repository %s: %w", git.SanitizeRepoURL(source.RepoURL), err)
		}

		root, err := os.MkdirTemp("", "argocd-render-src-")
		if err != nil {
			return nil, fmt.Errorf("failed to create temp dir: %w", err)
		}
		cleanupDirs = append(cleanupDirs, root)

		gitClient, err := git.NewClientExt(repo.Repo, root, repo.GetGitCreds(askpassServer), repo.IsInsecure(), repo.EnableLFS, repo.Proxy, repo.NoProxy)
		if err != nil {
			return nil, fmt.Errorf("failed to create git client for %s: %w", git.SanitizeRepoURL(source.RepoURL), err)
		}

		revision := source.TargetRevision
		if revision == "" {
			revision = "HEAD"
		}
		if err := checkoutRenderRevision(ctx, gitClient, revision, repo.Depth); err != nil {
			return nil, fmt.Errorf("failed to checkout %s at %s: %w", git.SanitizeRepoURL(source.RepoURL), revision, err)
		}
		tempPaths.Add(git.NormalizeGitURL(source.RepoURL), gitClient.Root())

		// Ref-only source: contributes files (e.g. value files) but produces no manifests.
		if hasMultiple && source.Path == "" && !source.IsOCI() && !source.IsHelm() && source.IsRef() {
			continue
		}
		// Multi-source entry with neither path nor chart produces nothing.
		if hasMultiple && source.Path == "" && source.Chart == "" {
			continue
		}

		appPath := filepath.Join(gitClient.Root(), source.Path)
		q := &repoapiclient.ManifestRequest{
			Repo:                            repo,
			Revision:                        revision,
			AppLabelKey:                     appLabelKey,
			AppName:                         app.InstanceName(opts.argocdNamespace),
			Namespace:                       app.Spec.Destination.Namespace,
			ApplicationSource:               &source,
			KustomizeOptions:                kustomizeOptions,
			KubeVersion:                     opts.kubeVersion,
			ApiVersions:                     opts.apiVersions,
			TrackingMethod:                  trackingMethod,
			ProjectName:                     project,
			HasMultipleSources:              hasMultiple,
			RefSources:                      refSources,
			AnnotationManifestGeneratePaths: app.GetAnnotation(argoappv1.AnnotationKeyManifestGeneratePaths),
		}

		res, err := repository.GenerateManifests(ctx, appPath, gitClient.Root(), revision, q, false, askpassServer, resource.MustParse("0"), tempPaths)
		if err != nil {
			return nil, fmt.Errorf("failed to render source %d (%s): %w", i+1, git.SanitizeRepoURL(source.RepoURL), err)
		}
		manifests = append(manifests, res.Manifests...)
	}

	objs := make([]*unstructured.Unstructured, 0, len(manifests))
	for _, m := range manifests {
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON([]byte(m)); err != nil {
			return nil, fmt.Errorf("failed to unmarshal rendered manifest: %w", err)
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

// checkoutRenderRevision clones/fetches and checks out a revision. It mirrors the repo-server's
// checkoutRevision (reposerver/repository/repository.go) but returns plain errors instead of gRPC
// status errors, since this runs inside the CLI.
func checkoutRenderRevision(ctx context.Context, gitClient git.Client, revision string, depth int64) error {
	if err := gitClient.Init(); err != nil {
		return fmt.Errorf("failed to initialize git repo: %w", err)
	}
	if !gitClient.IsRevisionPresent(ctx, revision) {
		if depth > 0 {
			if err := gitClient.Fetch(ctx, revision, depth); err != nil {
				return fmt.Errorf("failed to fetch: %w", err)
			}
		} else if err := gitClient.Fetch(ctx, "", depth); err != nil {
			return fmt.Errorf("failed to fetch: %w", err)
		}
	}
	if _, err := gitClient.Checkout(ctx, revision, false, true); err != nil {
		// The default fetch only pulls heads and origin refs; retry fetching the explicit revision.
		if ferr := gitClient.Fetch(ctx, revision, depth); ferr != nil {
			return fmt.Errorf("failed to checkout revision %s: %w", revision, err)
		}
		if _, err := gitClient.Checkout(ctx, "FETCH_HEAD", false, true); err != nil {
			return fmt.Errorf("failed to checkout FETCH_HEAD: %w", err)
		}
	}
	return nil
}

// printRenderedObjects writes the rendered objects to stdout in the requested format.
func printRenderedObjects(objs []*unstructured.Unstructured, output string) {
	// Warn once if any Secret is present, since offline rendering keeps their data intact.
	for _, obj := range objs {
		if obj.GetKind() == "Secret" && obj.GroupVersionKind().Group == "" {
			fmt.Fprintln(os.Stderr, "Warning: rendered output contains Secret manifests with their data intact; handle the output securely.")
			break
		}
	}

	switch output {
	case "json":
		out := make([]map[string]any, 0, len(objs))
		for _, obj := range objs {
			out = append(out, obj.Object)
		}
		data, err := json.MarshalIndent(out, "", "  ")
		errors.CheckError(err)
		fmt.Println(string(data))
	case "yaml", "":
		for _, obj := range objs {
			fmt.Println("---")
			data, err := yaml.Marshal(obj)
			errors.CheckError(err)
			fmt.Printf("%s", data)
		}
	default:
		errors.CheckError(fmt.Errorf("unknown output format %q (expected yaml or json)", output))
	}
}
