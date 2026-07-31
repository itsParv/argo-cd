package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// preparedSource is one entry produced by prepareSources — the resolved
// local filesystem paths for a single Application source plus the
// Repository (with credentials filled in) used to reach it.
type preparedSource struct {
	// Source is a pointer into the original Application spec.  Not copied so
	// caller mutations are visible to the manifest generator downstream.
	Source *v1alpha1.ApplicationSource
	// RepoRoot is the absolute path to the checked-out repository root.
	// For Helm chart sources (Chart set, Path unset) this is empty because
	// helm resolves the chart itself at runtime.
	RepoRoot string
	// AppPath is the absolute path inside RepoRoot to the application
	// directory.  Equal to RepoRoot when Source.Path is empty or ".".
	AppPath string
	// Repo is the resolved Repository (with credentials applied) used to
	// clone/pull this source.
	Repo *v1alpha1.Repository
	// isRefOnly is true when the source only provides a `ref` for other
	// sources to consume — it is not rendered directly.
	isRefOnly bool
}

// prepareSources walks the Application's sources, resolves credentials for
// each, checks out ref sources into a shared TempPaths, and clones each
// non-ref git source into its own tempdir.  It returns per-source prepared
// state plus the RefTarget map needed by apiclient.ManifestRequest.
//
// The caller is responsible for invoking the returned cleanup function to
// release the tempdirs.  Cleanup is safe to call multiple times.
//
// If --local-repo-root is set and the Application has exactly one source,
// that path is used verbatim as RepoRoot without cloning.
func prepareSources(
	ctx context.Context,
	app *v1alpha1.Application,
	creds *renderCredsProvider,
	localRepoRoot string,
	revisionOverride string,
) ([]preparedSource, v1alpha1.RefTargetRevisionMapping, utilio.TempPaths, func(), error) {
	sources := app.Spec.GetSources()
	if len(sources) == 0 {
		return nil, nil, nil, func() {}, errors.New("application has no sources")
	}

	var createdDirs []string
	cleanup := func() {
		for _, d := range createdDirs {
			_ = os.RemoveAll(d)
		}
		createdDirs = nil
	}

	// Fresh root under os.TempDir for TempPaths -- reposerver uses one
	// long-lived paths dir; we scope ours to this single render.
	pathsRoot, err := os.MkdirTemp("", "argocd-render-refs-")
	if err != nil {
		return nil, nil, nil, cleanup, fmt.Errorf("create refs tempdir: %w", err)
	}
	createdDirs = append(createdDirs, pathsRoot)
	gitRepoPaths := utilio.NewRandomizedTempPaths(pathsRoot)

	// Build revisions slice aligned with sources so GetRefSources can honour
	// per-source revision overrides.  A blank slot means "use the source's
	// own TargetRevision"; --revision at CLI level overrides all sources.
	revisions := make([]string, len(sources))
	for i := range sources {
		if revisionOverride != "" {
			revisions[i] = revisionOverride
		}
	}

	// util/argo.GetRefSources matches the signature of our provider's
	// GetRepository method exactly, so we can pass it as the lookup func.
	refSources, err := argo.GetRefSources(ctx, sources, app.Spec.Project, creds.GetRepository, revisions)
	if err != nil {
		return nil, nil, gitRepoPaths, cleanup, fmt.Errorf("resolve ref sources: %w", err)
	}

	// Checkout each ref target into TempPaths, keyed by normalised repo URL,
	// mirroring reposerver's runManifestGenAsync convention.
	for refKey, refTarget := range refSources {
		normalized := git.NormalizeGitURL(refTarget.Repo.Repo)
		if existing := gitRepoPaths.GetPathIfExists(normalized); existing != "" {
			continue
		}
		dst, err := gitRepoPaths.GetPath(normalized)
		if err != nil {
			return nil, nil, gitRepoPaths, cleanup, fmt.Errorf("allocate ref path for %s: %w", refKey, err)
		}
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return nil, nil, gitRepoPaths, cleanup, fmt.Errorf("mkdir ref path for %s: %w", refKey, err)
		}
		if err := cloneRevision(ctx, &refTarget.Repo, refTarget.TargetRevision, dst); err != nil {
			return nil, nil, gitRepoPaths, cleanup, fmt.Errorf("clone ref source %s (%s@%s): %w", refKey, refTarget.Repo.Repo, refTarget.TargetRevision, err)
		}
	}

	// Prepare each non-ref source: clone into its own tempdir (or use
	// --local-repo-root if applicable) and record the appPath.
	useLocal := localRepoRoot != "" && len(sources) == 1
	prepared := make([]preparedSource, 0, len(sources))
	for i := range sources {
		src := &sources[i]
		p := preparedSource{Source: src}

		// Fill in creds so later steps can hit private helm/oci repos.
		repo, err := creds.GetRepository(ctx, src.RepoURL, app.Spec.Project)
		if err != nil {
			return nil, refSources, gitRepoPaths, cleanup, fmt.Errorf("resolve creds for %s: %w", src.RepoURL, err)
		}
		p.Repo = repo

		// A ref-only source doesn't render on its own.
		if src.Ref != "" && isRefOnlySource(src) {
			p.isRefOnly = true
			prepared = append(prepared, p)
			continue
		}

		// Helm chart sources have no git checkout — helm resolves the chart
		// itself against the registry using the Repo/RepoCreds slices later
		// passed via apiclient.ManifestRequest.
		if src.Chart != "" && src.Path == "" {
			prepared = append(prepared, p)
			continue
		}

		var repoRoot string
		switch {
		case useLocal:
			abs, err := filepath.Abs(localRepoRoot)
			if err != nil {
				return nil, refSources, gitRepoPaths, cleanup, fmt.Errorf("resolve --local-repo-root: %w", err)
			}
			repoRoot = abs
		default:
			dst, err := os.MkdirTemp("", "argocd-render-src-")
			if err != nil {
				return nil, refSources, gitRepoPaths, cleanup, fmt.Errorf("create source tempdir: %w", err)
			}
			createdDirs = append(createdDirs, dst)
			revision := src.TargetRevision
			if revisionOverride != "" {
				revision = revisionOverride
			}
			if err := cloneRevision(ctx, repo, revision, dst); err != nil {
				return nil, refSources, gitRepoPaths, cleanup, fmt.Errorf("clone source %s: %w", src.RepoURL, err)
			}
			repoRoot = dst
		}
		p.RepoRoot = repoRoot
		p.AppPath = joinAppPath(repoRoot, src.Path)
		prepared = append(prepared, p)
	}

	return prepared, refSources, gitRepoPaths, cleanup, nil
}

// isRefOnlySource returns true when the source only carries a `ref` and
// declares no renderable content of its own.  Such sources exist purely so
// other sources can $ref/... into them.
func isRefOnlySource(src *v1alpha1.ApplicationSource) bool {
	if src == nil {
		return false
	}
	return src.Path == "" && src.Chart == "" &&
		(src.Helm == nil || (len(src.Helm.ValueFiles) == 0 && src.Helm.Values == "" && src.Helm.ValuesObject == nil)) &&
		src.Kustomize == nil &&
		src.Directory == nil &&
		src.Plugin == nil
}

// joinAppPath returns the absolute path to the application directory
// inside repoRoot.  A blank or "." path collapses to repoRoot itself.
func joinAppPath(repoRoot, path string) string {
	if path == "" || path == "." {
		return repoRoot
	}
	return filepath.Join(repoRoot, path)
}

// cloneRevision performs an offline-friendly shallow clone-and-checkout of
// repo@revision into dst.  It uses git.NewClientExt so the caller controls
// the clone directory (matching reposerver's convention for TempPaths).
//
// A NoopCredsStore is used because credentials come pre-resolved on the
// Repository and are consumed inline via repo.GetGitCreds — no long-lived
// credential ledger is needed for a single-shot render.
func cloneRevision(ctx context.Context, repo *v1alpha1.Repository, revision, dst string) error {
	if repo == nil || repo.Repo == "" {
		return errors.New("nil or empty Repository")
	}
	creds := repo.GetGitCreds(git.NoopCredsStore{})
	client, err := git.NewClientExt(repo.Repo, dst, creds, repo.Insecure, repo.EnableLFS, repo.Proxy, repo.NoProxy)
	if err != nil {
		return fmt.Errorf("git client: %w", err)
	}
	if err := client.Init(); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if err := client.Fetch(ctx, revision, repo.Depth); err != nil {
		return fmt.Errorf("git fetch: %w", err)
	}
	resolved, err := client.LsRemote(revision)
	if err != nil {
		// Fall back to using the raw revision string; Checkout handles both
		// commit shas and refs.
		resolved = revision
	}
	if _, err := client.Checkout(ctx, resolved, false, true); err != nil {
		return fmt.Errorf("git checkout %s: %w", revision, err)
	}
	return nil
}
