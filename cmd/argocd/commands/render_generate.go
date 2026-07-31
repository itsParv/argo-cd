package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	cmpplugin "github.com/argoproj/argo-cd/v3/cmpserver/plugin"
	argocommon "github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/git"
)

// renderApplicationOffline is the top-level rendering pipeline for
// `argocd app render`.  It composes the credentials resolver, the git
// pre-clone helper, and reposerver's exported GenerateManifests entry
// point.  When --enable-cmp is set and a source declares a Plugin, the
// plugin is executed via cmpserver/plugin.RunLocal instead of going
// through GenerateManifests.
func renderApplicationOffline(ctx context.Context, app *v1alpha1.Application, proj *v1alpha1.AppProject, opts *renderOptions, stderr io.Writer) ([]*unstructured.Unstructured, error) {
	provider, err := newRenderCredsProvider(opts.repoCreds, opts.argocdNamespace)
	if err != nil {
		return nil, err
	}

	prepared, refSources, gitRepoPaths, cleanup, err := prepareSources(ctx, app, provider, opts.localRepoRoot, opts.revision)
	defer cleanup()
	if err != nil {
		return nil, err
	}

	helmRepos, helmRepoCreds := provider.GetHelmAndOCIRepos(ctx)

	// projectSourceRepos default to unrestricted ("*") when no --project-file
	// is supplied; reposerver requires a non-nil list to enable permission
	// checks in the helm resolver.
	projectSourceRepos := []string{"*"}
	projectName := ""
	if proj != nil {
		projectName = proj.Name
		if len(proj.Spec.SourceRepos) > 0 {
			projectSourceRepos = append([]string{}, proj.Spec.SourceRepos...)
		}
	}

	hasMultiple := app.Spec.HasMultipleSources()
	sources := app.Spec.GetSources()
	if len(prepared) != len(sources) {
		return nil, fmt.Errorf("internal error: prepared %d sources for %d spec sources", len(prepared), len(sources))
	}

	var combined []*unstructured.Unstructured
	for i, p := range prepared {
		if p.isRefOnly {
			continue
		}
		src := &sources[i]

		// CMP branch: if the source declares a plugin and enable-cmp is set,
		// try executing plugin.yaml locally.  If enable-cmp is not set for a
		// Plugin source, fail early with a clear message rather than falling
		// through to GenerateManifests (which would attempt Directory).
		if src.Plugin != nil {
			if !opts.enableCMP {
				return nil, fmt.Errorf("source %s uses a Config Management Plugin; re-run with --enable-cmp to execute plugin binaries locally", src.RepoURL)
			}
			pluginObjs, err := renderWithCMP(ctx, p, opts, stderr)
			if err != nil {
				return nil, fmt.Errorf("plugin render for %s: %w", src.RepoURL, err)
			}
			combined = append(combined, pluginObjs...)
			continue
		}

		// A Helm-chart source with no path resolves the chart at runtime; we
		// pass an empty appPath/repoRoot and let helmTemplate fetch the chart
		// tarball from p.Repo (already populated with creds).  For git and
		// kustomize sources p.RepoRoot / p.AppPath are populated by
		// prepareSources.
		revision := src.TargetRevision
		if opts.revision != "" {
			revision = opts.revision
		}

		req := &apiclient.ManifestRequest{
			Repo:               p.Repo,
			Revision:           revision,
			AppLabelKey:        argocommon.LabelKeyAppInstance,
			AppName:            app.Name,
			Namespace:          app.Spec.Destination.Namespace,
			ApplicationSource:  src,
			Repos:              helmRepos,
			HelmRepoCreds:      helmRepoCreds,
			KustomizeOptions:   &v1alpha1.KustomizeOptions{},
			KubeVersion:        opts.kubeVersion,
			ApiVersions:        opts.apiVersions,
			TrackingMethod:     string(v1alpha1.TrackingMethodAnnotationAndLabel),
			EnabledSourceTypes: enabledSourceTypesForRender(opts.enableCMP),
			HasMultipleSources: hasMultiple,
			RefSources:         refSources,
			ProjectSourceRepos: projectSourceRepos,
			ProjectName:        projectName,
		}

		// Merge --values-file overrides into the first Helm source we see.
		// Later sources are left untouched; use spec.sources[N].helm.valueFiles
		// for source-specific overrides.
		if len(opts.valuesFiles) > 0 && i == 0 && src.Helm != nil {
			src.Helm.ValueFiles = append(src.Helm.ValueFiles, opts.valuesFiles...)
		}

		resp, err := repository.GenerateManifests(
			ctx,
			p.AppPath,
			p.RepoRoot,
			revision,
			req,
			true,
			&git.NoopCredsStore{},
			resource.MustParse("0"),
			gitRepoPaths,
		)
		if err != nil {
			return nil, fmt.Errorf("render source %s (%s): %w", src.RepoURL, src.Path, err)
		}
		for _, m := range resp.Manifests {
			obj := &unstructured.Unstructured{}
			if err := json.Unmarshal([]byte(m), &obj.Object); err != nil {
				return nil, fmt.Errorf("parse rendered manifest: %w", err)
			}
			combined = append(combined, obj)
		}
	}

	return combined, nil
}

// enabledSourceTypesForRender returns the EnabledSourceTypes map handed to
// reposerver: Helm/Kustomize/Directory are always on; Plugin is gated by
// --enable-cmp because plugin execution runs untrusted binaries.
func enabledSourceTypesForRender(enableCMP bool) map[string]bool {
	return map[string]bool{
		"Helm":      true,
		"Kustomize": true,
		"Directory": true,
		"Plugin":    enableCMP,
	}
}

// renderWithCMP executes a Config Management Plugin locally when its
// plugin.yaml is present in the app directory.  It bypasses reposerver
// entirely — RunLocal is a thin wrapper over the plugin's Init + Generate
// commands defined in cmpserver/plugin.
func renderWithCMP(ctx context.Context, p preparedSource, _ *renderOptions, _ io.Writer) ([]*unstructured.Unstructured, error) {
	if p.AppPath == "" {
		return nil, errors.New("CMP source has no local app path (unsupported for Chart-only sources)")
	}
	pluginYAML := filepath.Join(p.AppPath, "plugin.yaml")
	if _, err := os.Stat(pluginYAML); err != nil {
		return nil, fmt.Errorf("plugin.yaml not found at %s: %w", pluginYAML, err)
	}
	cfg, err := cmpplugin.ReadPluginConfig(p.AppPath)
	if err != nil {
		return nil, fmt.Errorf("read plugin.yaml: %w", err)
	}
	manifests, err := cmpplugin.RunLocal(ctx, cfg, p.AppPath, nil)
	if err != nil {
		return nil, fmt.Errorf("run plugin: %w", err)
	}
	out := make([]*unstructured.Unstructured, 0, len(manifests))
	for _, m := range manifests {
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON([]byte(m)); err != nil {
			// Some plugins emit YAML instead of JSON; fall back to a lenient
			// path via the yaml adapter used elsewhere in the file.
			if uerr := yamlUnmarshalStrict([]byte(m), &obj.Object); uerr != nil {
				return nil, fmt.Errorf("parse plugin manifest as json (%v) or yaml: %w", err, uerr) //nolint:errorlint // json err is contextual, yaml err is the primary cause
			}
		}
		out = append(out, obj)
	}
	return out, nil
}
