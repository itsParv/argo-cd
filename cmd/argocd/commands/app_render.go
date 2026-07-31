package commands

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/errors"
)

// renderOptions holds the flag values for `argocd app render`.
//
// The clientOpts parameter accepted by NewApplicationRenderCommand is unused
// inside render because the command is fully offline — it never talks to
// argocd-server. It is retained for signature consistency with the sibling
// application subcommands under cmd/argocd/commands/app.go.
type renderOptions struct {
	file            string
	repoCreds       string
	projectFile     string
	kubeVersion     string
	apiVersions     []string
	enableCMP       bool
	revision        string
	valuesFiles     []string
	output          string
	localRepoRoot   string
	argocdNamespace string
}

// NewApplicationRenderCommand returns the cobra command implementing
// `argocd app render --file <application.yaml>`.
//
// The command renders an Application's manifests fully offline (without
// argocd-server or argocd-repo-server) so the output can be piped into
// `kubectl diff -f -` in a clean CI environment.
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	opts := &renderOptions{}
	command := &cobra.Command{
		Use:   "render",
		Short: "Render an Application's manifests offline",
		Long: `Render an Application's Kubernetes manifests fully offline.

This command reads an Application spec from a local YAML file and produces
the same manifests that argocd-repo-server would render — without needing a
running Argo CD control plane. It is intended for CI use, particularly:

  argocd app render --file app.yaml | kubectl diff -f -

Credentials for private git and helm repositories are resolved from a
local YAML file (--repo-creds) first, then from argocd-cm and argocd-secret
in the specified namespace of the active kubeconfig context (--argocd-namespace)
as a fallback.

Multi-source Applications, Helm valueFiles, inline values, valuesObject,
parameters, fileParameters, and $ref/... references from another source are
all supported.`,
		Example: `  # Render an Application to stdout as YAML
  argocd app render --file myapp.yaml

  # Diff a rendered Application against a live cluster
  argocd app render --file myapp.yaml | kubectl diff -f -

  # Render using credentials from a local YAML file
  argocd app render --file myapp.yaml --repo-creds ./creds.yaml

  # Enable Config Management Plugin execution
  argocd app render --file myapp.yaml --enable-cmp`,
		Run: func(cmd *cobra.Command, _ []string) {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if err := runAppRender(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), opts); err != nil {
				errors.CheckError(err)
			}
		},
	}

	command.Flags().StringVar(&opts.file, "file", "", "Filename or URL to a YAML file containing an Application manifest (required)")
	command.Flags().StringVar(&opts.repoCreds, "repo-creds", "", "Path to a local YAML file with repository credentials (see docs/operator-manual/rendering-manifests-offline.md)")
	command.Flags().StringVar(&opts.projectFile, "project-file", "", "Path to a local YAML file containing the AppProject for validation (optional)")
	command.Flags().StringVar(&opts.kubeVersion, "kube-version", "", "Kubernetes server version to advertise to helm/kustomize (e.g. v1.28.0)")
	command.Flags().StringSliceVar(&opts.apiVersions, "api-versions", nil, "API versions to advertise to helm (repeatable, e.g. apps/v1/Deployment)")
	command.Flags().BoolVar(&opts.enableCMP, "enable-cmp", false, "Enable Config Management Plugin execution (runs plugin binaries locally)")
	command.Flags().StringVar(&opts.revision, "revision", "", "Revision override applied to every source that does not pin one explicitly")
	command.Flags().StringArrayVar(&opts.valuesFiles, "values-file", nil, "Extra Helm values files to inject into the first Helm source (repeatable)")
	command.Flags().StringVarP(&opts.output, "output", "o", "yaml", "Output format: yaml|json")
	command.Flags().StringVar(&opts.localRepoRoot, "local-repo-root", "", "Path to a local repository checkout to use instead of cloning; only valid for single-source Applications")
	command.Flags().StringVar(&opts.argocdNamespace, "argocd-namespace", "argocd", "Namespace to read argocd-cm and argocd-secret from when --repo-creds is not set")

	_ = command.MarkFlagRequired("file")
	return command
}

// runAppRender is the top-level entry point split out for testability.
func runAppRender(ctx context.Context, stdout, stderr io.Writer, opts *renderOptions) error {
	if opts.file == "" {
		return stderrors.New("--file is required")
	}
	switch opts.output {
	case "yaml", "json":
	default:
		return fmt.Errorf("--output must be one of yaml|json, got %q", opts.output)
	}

	// Load Applications from --file using the same loader other subcommands use.
	// An empty AppOptions and a fresh, unvisited FlagSet ensures no mutation of
	// the loaded Application spec beyond what the file itself declares.
	flags := pflag.NewFlagSet("render", pflag.ContinueOnError)
	apps, err := cmdutil.ConstructApps(opts.file, "", nil, nil, nil, cmdutil.AppOptions{}, flags)
	if err != nil {
		return fmt.Errorf("load Application from %s: %w", opts.file, err)
	}
	if len(apps) != 1 {
		return fmt.Errorf("expected exactly one Application in --file, got %d", len(apps))
	}
	app := apps[0]

	// Fail fast on non-Application kinds. ConstructApps already coerces to
	// Application, but we double-check the discriminating fields to reject
	// obvious mistakes early with a clear error.
	if app.Kind != "" && app.Kind != "Application" {
		return fmt.Errorf("expected kind Application in --file, got %q", app.Kind)
	}
	if app.Name == "" {
		return stderrors.New("application in --file is missing metadata.name")
	}
	if app.Spec.Source == nil && len(app.Spec.Sources) == 0 {
		return fmt.Errorf("application %q has neither spec.source nor spec.sources set", app.Name)
	}

	// If no explicit project file was provided, we can't validate the
	// Application against project restrictions. Warn on stderr so CI logs
	// make the tradeoff visible.
	var proj *v1alpha1.AppProject
	if opts.projectFile != "" {
		proj, err = loadAppProjectFromFile(opts.projectFile)
		if err != nil {
			return fmt.Errorf("load AppProject from %s: %w", opts.projectFile, err)
		}
	} else {
		_, _ = fmt.Fprintf(stderr, "warning: --project-file not set; skipping AppProject validation for Application %q\n", app.Name)
	}

	return renderAndWrite(ctx, stdout, stderr, app, proj, opts)
}

// loadAppProjectFromFile reads an AppProject YAML file from disk.
func loadAppProjectFromFile(path string) (*v1alpha1.AppProject, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	proj := &v1alpha1.AppProject{}
	if err := yamlUnmarshalStrict(data, proj); err != nil {
		return nil, fmt.Errorf("parse AppProject: %w", err)
	}
	if proj.Kind != "" && proj.Kind != "AppProject" {
		return nil, fmt.Errorf("expected kind AppProject in %s, got %q", path, proj.Kind)
	}
	return proj, nil
}
