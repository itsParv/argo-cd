package commands

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/common"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	apppathutil "github.com/argoproj/argo-cd/v3/util/app/path"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/cli"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	"github.com/argoproj/argo-cd/v3/util/helm"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

// defaultRenderNamespace is the namespace used to look up Argo CD settings/credentials when the current
// kubeconfig context does not select one.
const defaultRenderNamespace = "argocd"

// renderOptions holds the flags for the `argocd app render` command.
type renderOptions struct {
	fileURL        string
	revisions      []string
	output         string
	username       string
	password       string
	sshKeyFile     string
	insecure       bool
	kubeVersion    string
	apiVersions    []string
	sourcePosition int
	offline        bool
}

// NewApplicationRenderCommand renders an Application's manifests fully offline, without contacting a
// running Argo CD API server or repo-server. It clones the source repositories itself and invokes the
// exact same rendering entrypoint the repo-server uses (repository.GenerateManifests), so the output
// matches what `argocd app manifests` produces against a live server and what Argo CD would deploy.
func NewApplicationRenderCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	var (
		opts         renderOptions
		clientConfig clientcmd.ClientConfig
	)
	command := &cobra.Command{
		Use:   "render",
		Short: "Render an application's manifests locally, without a running Argo CD",
		Long: `Render the manifests for an Application defined in a local YAML file without contacting a
running Argo CD API server or repo-server. Repositories are cloned locally and rendered through Argo CD's
own rendering pipeline, so the output is identical to what "argocd app manifests" returns against a live
server. The result is a valid multi-document YAML stream suitable for piping into "kubectl diff -f -".

When a kubeconfig for the cluster running Argo CD is reachable, repository credentials are resolved from
the Argo CD secret store (the "argocd" namespace). For a fully hermetic CI environment, pass --offline
together with per-repo credentials via flags/env instead.`,
		Example: `  # Render an application defined in a local file
  argocd app render --file app.yaml

  # Pipe the rendered manifests straight into kubectl diff
  argocd app render --file app.yaml | kubectl diff -f -

  # Render fully offline (no cluster access) with credentials for a private repo
  argocd app render --file app.yaml --offline --username "$GIT_USER" --password "$GIT_TOKEN"

  # Render only a single source of a multi-source application (1-based)
  argocd app render --file app.yaml --source-position 1`,
		Run: func(c *cobra.Command, _ []string) {
			ctx := c.Context()

			apps, err := readAppsForRender(opts.fileURL)
			errors.CheckError(err)
			if len(apps) == 0 {
				errors.CheckError(fmt.Errorf("no application found in %q", opts.fileURL))
			}
			if len(apps) > 1 {
				errors.CheckError(fmt.Errorf("file %q contains %d applications; render operates on a single application", opts.fileURL, len(apps)))
			}
			app := apps[0]

			renderCtx, err := newRenderContext(ctx, &opts, clientConfig)
			errors.CheckError(err)

			manifests, err := renderApp(ctx, app, &opts, renderCtx)
			errors.CheckError(err)

			out, err := formatRenderOutput(manifests, opts.output)
			errors.CheckError(err)
			fmt.Print(out)
		},
	}
	clientConfig = cli.AddKubectlFlagsToCmd(command)
	command.Flags().StringVarP(&opts.fileURL, "file", "f", "", "Path to a YAML file (or '-' for stdin) containing the Application to render")
	command.Flags().StringArrayVar(&opts.revisions, "revision", nil, "Override the target revision for the source at the same position (repeatable for multi-source apps)")
	command.Flags().StringVarP(&opts.output, "output", "o", "yaml", "Output format. One of: yaml|json")
	command.Flags().StringVar(&opts.username, "username", "", "Username for private repositories (overrides credentials from the Argo CD secret store)")
	command.Flags().StringVar(&opts.password, "password", "", "Password/token for private repositories (overrides credentials from the Argo CD secret store)")
	command.Flags().StringVar(&opts.sshKeyFile, "ssh-key-file", "", "Path to an SSH private key file for private repositories")
	command.Flags().BoolVar(&opts.insecure, "insecure", false, "Skip server certificate and host key verification for the cloned repositories")
	command.Flags().StringVar(&opts.kubeVersion, "kube-version", "", "Kubernetes version used for capability-aware rendering (e.g. Helm .Capabilities)")
	command.Flags().StringArrayVar(&opts.apiVersions, "api-versions", nil, "Kubernetes API versions used for capability-aware rendering (repeatable)")
	command.Flags().IntVar(&opts.sourcePosition, "source-position", 0, "Render only the source at this 1-based position (0 renders all sources)")
	command.Flags().BoolVar(&opts.offline, "offline", false, "Do not contact the cluster; resolve credentials and settings from flags/defaults only")
	if err := command.MarkFlagRequired("file"); err != nil {
		panic(err)
	}
	return command
}

// renderContext carries the settings and credential resolution used while rendering. When the cluster is
// reachable (i.e. not --offline and a kubeconfig exists), it is populated from the Argo CD installation;
// otherwise sensible defaults are used so the command runs in a clean CI environment.
type renderContext struct {
	appLabelKey      string
	trackingMethod   string
	installationID   string
	kustomizeOptions *argoappv1.KustomizeOptions
	// getRepository resolves a repository (including credentials) for the given URL. It reads the Argo CD
	// secret store when a cluster is reachable, and always applies credential flag overrides on top.
	getRepository func(ctx context.Context, repoURL, project string) (*argoappv1.Repository, error)
}

func newRenderContext(ctx context.Context, opts *renderOptions, clientConfig clientcmd.ClientConfig) (*renderContext, error) {
	rc := &renderContext{
		appLabelKey:    common.LabelKeyAppInstance,
		trackingMethod: string(argoappv1.TrackingMethodAnnotation),
	}

	var argoDB db.ArgoDB
	if !opts.offline {
		if restConfig, err := clientConfig.ClientConfig(); err == nil {
			namespace, _, nsErr := clientConfig.Namespace()
			if nsErr != nil || namespace == "" {
				namespace = defaultRenderNamespace
			}
			kubeClientset, kerr := kubernetes.NewForConfig(restConfig)
			if kerr != nil {
				return nil, fmt.Errorf("failed to create kubernetes client: %w", kerr)
			}
			settingsMgr := settings.NewSettingsManager(ctx, kubeClientset, namespace)
			if v, serr := settingsMgr.GetAppInstanceLabelKey(); serr == nil {
				rc.appLabelKey = v
			}
			if v, serr := settingsMgr.GetTrackingMethod(); serr == nil && v != "" {
				rc.trackingMethod = v
			}
			if v, serr := settingsMgr.GetInstallationID(); serr == nil {
				rc.installationID = v
			}
			if v, serr := settingsMgr.GetKustomizeSettings(); serr == nil {
				rc.kustomizeOptions = v
			}
			argoDB = db.NewDB(namespace, settingsMgr, kubeClientset)
		}
	}

	rc.getRepository = func(ctx context.Context, repoURL, project string) (*argoappv1.Repository, error) {
		repo := &argoappv1.Repository{Repo: repoURL}
		if argoDB != nil {
			resolved, err := argoDB.GetRepository(ctx, repoURL, project)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve repository %q from the Argo CD secret store: %w", git.SanitizeRepoURL(repoURL), err)
			}
			repo = resolved
		}
		// Credential flags always override whatever the secret store returned so a clean CI run can
		// authenticate to private repositories without any cluster access.
		if opts.username != "" {
			repo.Username = opts.username
		}
		if opts.password != "" {
			repo.Password = opts.password
		}
		if opts.sshKeyFile != "" {
			key, err := os.ReadFile(opts.sshKeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed to read ssh key file %q: %w", opts.sshKeyFile, err)
			}
			repo.SSHPrivateKey = string(key)
		}
		if opts.insecure {
			repo.Insecure = true
		}
		return repo, nil
	}

	return rc, nil
}

// renderApp renders every (selected) source of the application and returns the resulting manifests as
// unstructured objects, in source order.
func renderApp(ctx context.Context, app *argoappv1.Application, opts *renderOptions, rc *renderContext) ([]*unstructured.Unstructured, error) {
	sources := app.Spec.GetSources()
	if len(sources) == 0 {
		return nil, fmt.Errorf("application %q has no sources", app.Name)
	}
	if opts.sourcePosition < 0 || opts.sourcePosition > len(sources) {
		return nil, fmt.Errorf("--source-position %d is out of range; application has %d source(s)", opts.sourcePosition, len(sources))
	}

	hasMultipleSources := app.Spec.HasMultipleSources()

	// Resolve ref sources so that value files referencing another source (e.g. "$values/foo.yaml") work.
	refSources, err := argo.GetRefSources(ctx, sources, app.Spec.Project, rc.getRepository, opts.revisions)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve ref sources: %w", err)
	}

	tempPaths := utilio.NewRandomizedTempPaths(os.TempDir())
	credsStore := git.NoopCredsStore{}

	var objs []*unstructured.Unstructured
	for i, source := range sources {
		if opts.sourcePosition != 0 && opts.sourcePosition != i+1 {
			continue
		}

		// A pure "ref" source (only provides files for other sources) produces no manifests of its own.
		if hasMultipleSources && source.Path == "" && source.Chart == "" && source.Ref != "" {
			continue
		}

		revision := source.TargetRevision
		if len(opts.revisions) > i && opts.revisions[i] != "" {
			revision = opts.revisions[i]
		}

		repo, err := rc.getRepository(ctx, source.RepoURL, app.Spec.Project)
		if err != nil {
			return nil, err
		}

		appPath, cleanup, err := checkoutSource(ctx, &source, repo, revision, credsStore)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare source %d: %w", i+1, err)
		}

		res, err := repository.GenerateManifests(ctx, appPath.appPath, appPath.repoRoot, revision, &repoapiclient.ManifestRequest{
			Repo:                            repo,
			AppLabelKey:                     rc.appLabelKey,
			AppName:                         app.InstanceName(""),
			Namespace:                       app.Spec.Destination.Namespace,
			ApplicationSource:               &source,
			KustomizeOptions:                rc.kustomizeOptions,
			KubeVersion:                     opts.kubeVersion,
			ApiVersions:                     opts.apiVersions,
			TrackingMethod:                  rc.trackingMethod,
			InstallationID:                  rc.installationID,
			ProjectName:                     app.Spec.Project,
			HasMultipleSources:              hasMultipleSources,
			RefSources:                      refSources,
			AnnotationManifestGeneratePaths: app.GetAnnotation(argoappv1.AnnotationKeyManifestGeneratePaths),
		}, false, credsStore, resource.MustParse("0"), tempPaths)
		cleanup()
		if err != nil {
			return nil, fmt.Errorf("failed to render source %d (%s): %w", i+1, git.SanitizeRepoURL(source.RepoURL), err)
		}

		sourceObjs, err := manifestsToUnstructured(res.Manifests)
		if err != nil {
			return nil, fmt.Errorf("failed to parse rendered manifests for source %d: %w", i+1, err)
		}
		objs = append(objs, sourceObjs...)
	}

	return objs, nil
}

// sourcePaths holds the local paths used by a rendered source.
type sourcePaths struct {
	repoRoot string
	appPath  string
}

// checkoutSource clones/pulls the given source into a temporary directory and returns the repository root
// and the resolved application path within it. The returned cleanup function removes the temporary data.
func checkoutSource(ctx context.Context, source *argoappv1.ApplicationSource, repo *argoappv1.Repository, revision string, credsStore git.CredsStore) (sourcePaths, func(), error) {
	noop := func() {}

	if source.IsHelm() {
		// Helm/OCI chart pulled from a registry rather than a git repository.
		helmClient := helm.NewClient(repo.Repo, repo.GetHelmCreds(), repo.EnableOCI, repo.Proxy, repo.NoProxy)
		passCredentials := source.Helm != nil && source.Helm.PassCredentials
		chartPath, closer, err := helmClient.ExtractChart(ctx, source.Chart, revision, passCredentials, 0, true)
		if err != nil {
			return sourcePaths{}, noop, fmt.Errorf("failed to pull helm chart %q: %w", source.Chart, err)
		}
		return sourcePaths{repoRoot: chartPath, appPath: chartPath}, func() { utilio.Close(closer) }, nil
	}

	root, err := os.MkdirTemp("", "argocd-render-")
	if err != nil {
		return sourcePaths{}, noop, fmt.Errorf("failed to create temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(root) }

	gitClient, err := git.NewClientExt(repo.Repo, root, repo.GetGitCreds(credsStore), repo.IsInsecure(), repo.EnableLFS, repo.Proxy, repo.NoProxy)
	if err != nil {
		cleanup()
		return sourcePaths{}, noop, fmt.Errorf("failed to create git client: %w", err)
	}

	if err := checkoutRevisionLocal(ctx, gitClient, revision, repo.Depth); err != nil {
		cleanup()
		return sourcePaths{}, noop, err
	}

	appPath, err := apppathutil.Path(gitClient.Root(), source.Path)
	if err != nil {
		cleanup()
		return sourcePaths{}, noop, fmt.Errorf("failed to resolve app path: %w", err)
	}

	return sourcePaths{repoRoot: gitClient.Root(), appPath: appPath}, cleanup, nil
}

// checkoutRevisionLocal mirrors the repo-server's checkout sequence (init, fetch, checkout with a
// FETCH_HEAD fallback) so that the local render sees exactly the tree the repo-server would.
func checkoutRevisionLocal(ctx context.Context, gitClient git.Client, revision string, depth int64) error {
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
		// The default fetch only retrieves heads and origin refs; fall back to fetching the specific ref.
		if ferr := gitClient.Fetch(ctx, revision, depth); ferr != nil {
			return fmt.Errorf("failed to checkout revision %q: %w", revision, err)
		}
		if _, ferr := gitClient.Checkout(ctx, "FETCH_HEAD", false, true); ferr != nil {
			return fmt.Errorf("failed to checkout FETCH_HEAD for revision %q: %w", revision, ferr)
		}
	}
	return nil
}

// readAppsForRender reads one or more Applications from the given file/URI (or stdin when "-").
func readAppsForRender(fileURL string) ([]*argoappv1.Application, error) {
	return cmdutil.ReadAppsFromURI(fileURL)
}

// formatRenderOutput serializes the rendered objects as a multi-document YAML stream (default) or as a
// JSON list. The YAML form is directly consumable by "kubectl diff -f -" / "kubectl apply -f -".
func formatRenderOutput(objs []*unstructured.Unstructured, output string) (string, error) {
	switch output {
	case "", "yaml":
		var sb strings.Builder
		for _, obj := range objs {
			y, err := yaml.Marshal(obj.Object)
			if err != nil {
				return "", fmt.Errorf("failed to marshal object to yaml: %w", err)
			}
			sb.WriteString("---\n")
			sb.Write(y)
		}
		return sb.String(), nil
	case "json":
		items := make([]unstructured.Unstructured, 0, len(objs))
		for _, obj := range objs {
			items = append(items, *obj)
		}
		list := &unstructured.UnstructuredList{
			Object: map[string]any{"apiVersion": "v1", "kind": "List"},
			Items:  items,
		}
		b, err := list.MarshalJSON()
		if err != nil {
			return "", fmt.Errorf("failed to marshal objects to json: %w", err)
		}
		return string(b) + "\n", nil
	default:
		return "", fmt.Errorf("unknown output format %q; expected 'yaml' or 'json'", output)
	}
}
