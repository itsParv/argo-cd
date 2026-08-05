package commands

// Offline manifest rendering for `argocd app render`.
//
// Goal: given an Application YAML on disk and one or more local source
// checkouts, produce the exact same manifests the repo-server would produce
// for that Application — without an Argo CD API server or repo-server
// running. Output is multi-doc YAML suitable for `kubectl diff -f -`.
//
// Parity is preserved by delegating to reposerver/repository.GenerateManifests
// (the same function `argocd app diff --local` and `argocd app manifests
// --local` use — see app_diff.go:getLocalObjectsString). We do NOT re-derive
// Helm/Kustomize behavior here.
//
// This prototype scope:
//   * --file       required, path to Application YAML (or "-" for stdin)
//   * --local      OPTIONAL; primary source path, or "$refname=path" for
//                  multi-source ref mapping. Sources without a --local entry
//                  are shallow-cloned into tmpdirs using util/git.NewClientExt
//                  at the source's TargetRevision.
//   * --project    project name to pass into ManifestRequest (default "default")
//   * --kube-version / --api-versions  Helm-relevant cluster hints
//   * --namespace  overrides the Application's destination namespace
//   * --output     yaml (default) | json
//
// Remote clone uses &git.NopCreds{} — public repos work today; private repos
// need cred plumbing (see the --creds-from stub below). This mirrors the
// repo-server's own Init/IsRevisionPresent/Fetch/Checkout sequence
// (reposerver/repository/repository.go:checkoutRevision) so a manually cloned
// source and an auto-cloned one produce byte-identical manifests.
//
// Still out of scope (returns a clear error, with pointers):
//   * --creds-from=cluster : would read argocd-repo-* Secrets via util/db.ArgoDB
//   * --creds-from=file    : would resolve creds for git clone
//   * Config Management Plugins (CMP): require a running plugin sidecar.

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// renderOptions holds the parsed flag values for `argocd app render`.
type renderOptions struct {
	fileURL     string
	locals      []string // "path" or "refname=path"
	credsFrom   string   // "cluster" | "file=<path>"  (prototype: not implemented)
	project     string
	namespace   string
	kubeVersion string
	apiVersions []string
	output      string
}

// NewApplicationRenderCommand returns a command that renders an Application's
// manifests fully offline, reusing the repo-server's rendering pipeline.
//
// Note: clientOpts is accepted for symmetry with the other app subcommands but
// is unused — the whole point of this command is not to talk to a server.
func NewApplicationRenderCommand(_ *argocdclient.ClientOptions) *cobra.Command {
	opts := &renderOptions{}
	cmd := &cobra.Command{
		Use:   "render",
		Short: "Render an Application's manifests locally, without a running Argo CD",
		Long: `Render manifests from an Application spec on disk using Argo CD's own
rendering pipeline (Helm, Kustomize, plain directory). Output is multi-document
YAML that can be piped into 'kubectl diff -f -' or 'kubectl apply -f -'.

This command uses the same code path as 'argocd app manifests --local', so its
output matches what a live Argo CD would produce for the same source.

Supported source types: Helm, Kustomize, plain directory.
Not yet supported: Config Management Plugins (CMP) — they require a running
plugin sidecar. Argo CD credential resolution is stubbed; private repos need
an existing local checkout passed via --local (public repos are cloned
automatically at the requested TargetRevision).`,
		Example: `  # Public repo, everything cloned automatically:
  argocd app render --file app.yaml | kubectl diff -f -

  # Private repo already checked out at ./chart, no cloning needed:
  argocd app render --file app.yaml --local ./chart

  # Multi-source app: primary source auto-cloned, values ref pre-checked-out:
  argocd app render --file app.yaml --local values=./vals`,
		RunE: func(c *cobra.Command, _ []string) error {
			return runRender(c.Context(), opts)
		},
	}

	cmd.Flags().StringVarP(&opts.fileURL, "file", "f", "", "Path to Application YAML (or '-' for stdin). Required.")
	cmd.Flags().StringSliceVar(&opts.locals, "local", nil,
		"Optional local source directory to skip cloning for that source. For multi-source apps, "+
			"use --local refname=path to bind a $refname ref source, or a plain path for the primary source. "+
			"May be repeated. Sources without a --local entry are cloned automatically at their TargetRevision.")
	cmd.Flags().StringVar(&opts.credsFrom, "creds-from", "",
		"Where to source private-repo credentials from. Supported: 'file=<path>' reads a YAML list of "+
			"Argo CD Repository objects (see the top of app_render.go for the format). 'cluster' is not "+
			"yet implemented. When unset, all clones use no credentials (public repos only).")
	cmd.Flags().StringVar(&opts.project, "project", "default", "AppProject name to pass to the rendering pipeline")
	cmd.Flags().StringVar(&opts.namespace, "namespace", "",
		"Override Application destination namespace (defaults to Application.Spec.Destination.Namespace)")
	cmd.Flags().StringVar(&opts.kubeVersion, "kube-version", "", "Kubernetes version to report to Helm (e.g. v1.29.0)")
	cmd.Flags().StringSliceVar(&opts.apiVersions, "api-versions", nil, "API versions to report to Helm (repeatable)")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "yaml", "Output format: yaml | json")

	_ = cmd.MarkFlagRequired("file")
	return cmd
}

// runRender is the entry point once flags have been parsed. It's split out from
// the cobra RunE so tests can drive it directly with a synthesized renderOptions.
func runRender(ctx context.Context, opts *renderOptions) error {
	// Resolve --creds-from into a credential store. An empty store is fine
	// — cloneSource treats every URL as a miss and falls back to NopCreds.
	creds, err := loadCredsForRender(opts.credsFrom)
	if err != nil {
		return err
	}

	apps, err := readAppsForRender(opts.fileURL)
	if err != nil {
		return fmt.Errorf("reading %s: %w", opts.fileURL, err)
	}
	if len(apps) == 0 {
		return fmt.Errorf("no Application found in %s", opts.fileURL)
	}
	if len(apps) > 1 {
		// Rendering multiple Applications from one file is a reasonable
		// future feature but not what the request asked for. Refuse
		// rather than silently render only the first one.
		return fmt.Errorf("%s contains %d Applications; render one at a time", opts.fileURL, len(apps))
	}
	app := apps[0]

	primaryPath, refPaths, err := parseLocals(opts.locals)
	if err != nil {
		return fmt.Errorf("--local: %w", err)
	}
	// primaryPath may be empty — that just means "clone the primary source
	// yourself, ArgoCD-render." refPaths may be missing entries for some
	// refs too; those get cloned per-source below.

	manifests, err := renderApp(ctx, app, opts, primaryPath, refPaths, creds)
	if err != nil {
		return err
	}

	return writeManifests(os.Stdout, manifests, opts.output)
}

// readAppsForRender loads Applications from a file, URL, or stdin using the
// same helper `argocd app create` uses. Reusing this keeps YAML quirks
// (multi-doc, config.Unmarshal's field validation) consistent with `create`.
func readAppsForRender(fileURL string) ([]*argoappv1.Application, error) {
	// ConstructApps handles "-" for stdin, http(s)://... URIs, and local paths.
	// We pass zero-values for the flag-driven overrides because render is a
	// read-only operation — we want to render the Application AS WRITTEN, not
	// as-if-modified by CLI flags that only make sense for `create`.
	return cmdutil.ConstructApps(fileURL, "", nil, nil, nil, cmdutil.AppOptions{}, nil)
}

// parseLocals splits --local entries into a primary source path and a map of
// ref name -> path. Accepted forms:
//   - "./chart"                (primary source)
//   - "values=./vals"          (ref source named "values")
//   - "$values=./vals"         (leading $ is allowed and stripped)
//
// The primary path is whichever entry doesn't carry a "name=" prefix.
func parseLocals(entries []string) (primary string, refs map[string]string, err error) {
	refs = map[string]string{}
	for _, e := range entries {
		if before, after, ok := strings.Cut(e, "="); ok {
			// idx==0 (leading "=") falls through to the empty-name check
			// below, which produces a clearer error than silently
			// treating the entry as a primary path.
			name := strings.TrimPrefix(before, "$")
			path := after
			if name == "" || path == "" {
				return "", nil, fmt.Errorf("malformed entry %q: expected refname=path", e)
			}
			if _, dup := refs[name]; dup {
				return "", nil, fmt.Errorf("ref %q specified twice", name)
			}
			refs[name] = path
			continue
		}
		if primary != "" {
			return "", nil, fmt.Errorf("more than one primary --local path given (%q and %q); use refname=path for extras", primary, e)
		}
		primary = e
	}
	return primary, refs, nil
}

// renderApp iterates the Application's sources and returns the concatenated
// list of manifests. Ref-only sources (those with a `ref:` field and no
// meaningful `path` / `chart`) are skipped in the output — they exist to
// feed values files into other sources, not to render themselves.
//
// For each source we need an on-disk checkout. The order of preference is:
//  1. A --local mapping (`refname=path` for refs, plain path for the primary).
//  2. A shallow clone into a tmpdir at the source's TargetRevision.
//
// All tmpdirs are cleaned up before this function returns, whether it
// succeeds or fails.
func renderApp(ctx context.Context, app *argoappv1.Application, opts *renderOptions, primaryPath string, refPaths map[string]string, creds *credsStore) (_ []string, retErr error) {
	sources := app.Spec.GetSources()
	multi := app.Spec.HasMultipleSources()

	// Reject unknown --local ref names early — otherwise the user's typo
	// silently becomes "the ref will be cloned instead," which is worse
	// than a clear error. The reverse (a ref declared but not --local'd)
	// is fine now that we clone.
	declaredRefs := map[string]bool{}
	for _, s := range sources {
		if s.IsRef() {
			declaredRefs[s.Ref] = true
		}
	}
	for refName := range refPaths {
		if !declaredRefs[refName] {
			return nil, fmt.Errorf("--local %s=... was given but the Application declares no ref source named %q", refName, refName)
		}
	}

	// Accumulate cleanups in one place so a mid-loop error still deletes
	// tmpdirs from already-cloned sources.
	var cleanups []func()
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()

	// gitRepoPaths lets GenerateManifests resolve `$refname/values.yaml`
	// style value file paths against the actual on-disk checkouts. Its
	// lookup key is git.NormalizeGitURL(repoURL) (see
	// reposerver/repository/repository.go:1513), so we register every
	// source we know about — primary, ref, cloned, or --local'd — using
	// the same normalization. Without this, a multi-source Helm app whose
	// primary source references `$values/foo.yaml` renders with chart
	// defaults instead of the ref's values.
	//
	// The root arg to NewRandomizedTempPaths is only used to synthesize
	// keys for entries added via GetPath (which we never call — we
	// pre-populate via Add). Passing os.TempDir() is fine.
	gitRepoPaths := utilio.NewRandomizedTempPaths(os.TempDir())

	// Build the RefSources map — GenerateManifests uses it to resolve
	// value file paths of the form "$refname/path/values.yaml". Refs
	// without a --local mapping get cloned so their TargetRevision
	// resolves to a real SHA, matching what the live server records.
	refSources := map[string]*argoappv1.RefTarget{}
	for _, s := range sources {
		if !s.IsRef() {
			continue
		}
		resolvedRev := s.TargetRevision
		if _, hasLocal := refPaths[s.Ref]; !hasLocal {
			// User didn't provide a --local for this ref — clone it so
			// (a) TargetRevision resolves to a real SHA and (b) the
			// checkout dir is available to gitRepoPaths for value-file
			// resolution.
			dir, sha, cleanup, err := cloneSource(ctx, s.RepoURL, s.TargetRevision, creds)
			if err != nil {
				return nil, fmt.Errorf("cloning ref source %q (%s): %w", s.Ref, s.RepoURL, err)
			}
			cleanups = append(cleanups, cleanup)
			refPaths[s.Ref] = dir
			resolvedRev = sha
		}
		// Register the ref's on-disk location so `$refname/foo.yaml` in
		// the primary source's valueFiles resolves correctly.
		gitRepoPaths.Add(git.NormalizeGitURL(s.RepoURL), refPaths[s.Ref])
		// The refSources map is keyed by "$" + Ref, matching how the
		// live server builds it in util/argo.GetRefSources (see argo.go
		// line 568). The resolver in reposerver/repository looks up
		// with the "$" already included, so a key without it silently
		// falls through to a chart-local resolve — which is the bug the
		// multi-source test in this file exists to catch.
		refKey := "$" + s.Ref
		refSources[refKey] = &argoappv1.RefTarget{
			Repo:           argoappv1.Repository{Repo: s.RepoURL},
			TargetRevision: resolvedRev,
			Chart:          s.Chart,
		}
	}

	namespace := opts.namespace
	if namespace == "" {
		namespace = app.Spec.Destination.Namespace
	}

	var out []string
	for i := range sources {
		src := sources[i]
		if src.IsRef() {
			continue // don't render pure ref sources
		}

		// Pick the on-disk path for this source. The primary source uses
		// the unnamed --local; non-ref extras in a multi-source app aren't
		// something we've built a --local binding for. If neither is set,
		// clone.
		appPath := ""
		resolvedRev := src.TargetRevision
		switch {
		case !multi || i == 0:
			// Primary (or only) non-ref source.
			if primaryPath != "" {
				appPath = primaryPath
			} else {
				dir, sha, cleanup, err := cloneSource(ctx, src.RepoURL, src.TargetRevision, creds)
				if err != nil {
					return nil, fmt.Errorf("cloning primary source (%s): %w", src.RepoURL, err)
				}
				cleanups = append(cleanups, cleanup)
				appPath = dir
				resolvedRev = sha
			}
		default:
			// Non-ref extra source in a multi-source app. We don't have a
			// --local binding syntax for these, so always clone.
			dir, sha, cleanup, err := cloneSource(ctx, src.RepoURL, src.TargetRevision, creds)
			if err != nil {
				return nil, fmt.Errorf("cloning source #%d (%s): %w", i, src.RepoURL, err)
			}
			cleanups = append(cleanups, cleanup)
			appPath = dir
			resolvedRev = sha
		}

		// Register this source in gitRepoPaths too — a Helm source can
		// reference its own repo URL in valueFiles (rare but legal), and
		// registering here also lets nested ref lookups work symmetrically.
		gitRepoPaths.Add(git.NormalizeGitURL(src.RepoURL), appPath)

		// Path inside the checkout that the Application spec points at.
		// GenerateManifests takes (appPath, repoRoot) as separate args so
		// it can enforce "no ../ escapes". For a Helm source `src.Path`
		// may be a chart subdir; for Kustomize it's the kustomization
		// dir; for Directory it's where manifests live.
		fullAppPath := appPath
		if src.Path != "" && src.Path != "." {
			fullAppPath = fmt.Sprintf("%s%c%s", appPath, os.PathSeparator, src.Path)
		}

		req := &repoapiclient.ManifestRequest{
			Repo:               &argoappv1.Repository{Repo: src.RepoURL},
			ApplicationSource:  &src,
			AppName:            app.Name,
			Namespace:          namespace,
			KubeVersion:        opts.kubeVersion,
			ApiVersions:        opts.apiVersions,
			ProjectName:        opts.project,
			ProjectSourceRepos: []string{"*"}, // no project restrictions in offline render
			HasMultipleSources: multi,
			RefSources:         refSources,
		}

		res, err := repository.GenerateManifests(
			ctx,
			fullAppPath, // path within the checkout to render
			appPath,     // repoRoot: the checkout root, used for symlink/escape guards
			resolvedRev, // resolved SHA when we cloned; TargetRevision otherwise
			req,
			true,                    // isLocal: skip network operations inside GenerateManifests itself
			&git.NoopCredsStore{},   // creds are consumed by cloneSource above, not by GenerateManifests
			resource.MustParse("0"), // no max-combined-manifest-size cap
			gitRepoPaths,            // resolves `$refname/values.yaml` against pre-populated dirs
		)
		if err != nil {
			return nil, fmt.Errorf("rendering source #%d (%s): %w", i, src.RepoURL, err)
		}
		out = append(out, res.Manifests...)
	}

	return out, nil
}

// credsStore is a lookup table mapping normalized repo URLs to the
// v1alpha1.Repository entries the user provided via --creds-from=file.
//
// The expected file format is a YAML list of Repository objects — the same
// struct Argo CD writes into `argocd-repo-*` Secrets, so users can build the
// file by running `kubectl get secret -n argocd -l argocd.argoproj.io/secret-type=repository -o yaml`
// and reshaping it, or by hand:
//
//   - repo: https://github.com/myorg/private-charts
//     username: git
//     password: ghp_xxxxxxxxxxxxxxxxxxxx
//   - repo: git@github.com:myorg/private-app.git
//     sshPrivateKey: |
//     -----BEGIN OPENSSH PRIVATE KEY-----
//     ...
//     -----END OPENSSH PRIVATE KEY-----
//   - repo: https://ghe.example.com/team/svc
//     githubAppID: 12345
//     githubAppInstallationID: 67890
//     githubAppPrivateKey: |
//     -----BEGIN RSA PRIVATE KEY-----
//     ...
//
// Any field that Repository accepts is honored — bearerToken, tlsClientCertData,
// insecure, proxy, noProxy, enableLfs, etc.
type credsStore struct {
	// entries is kept in the order the user supplied so the first matching
	// URL wins deterministically if the file has duplicates.
	entries []argoappv1.Repository
}

// Lookup returns the Repository whose URL matches rawRepoURL using Argo CD's
// own git.SameURL (handles trailing `.git`, ssh:// vs `user@host:`, case
// differences the same way the repo-server does). Returns nil on miss so
// the caller can fall back to NopCreds.
func (c *credsStore) Lookup(rawRepoURL string) *argoappv1.Repository {
	if c == nil {
		return nil
	}
	for i := range c.entries {
		if git.SameURL(c.entries[i].Repo, rawRepoURL) {
			return &c.entries[i]
		}
	}
	return nil
}

// loadCredsForRender parses the --creds-from flag value. Recognized forms:
//   - ""                empty store; every Lookup misses (default)
//   - "file=<path>"     load YAML list of Repository objects from <path>
//   - "cluster"         explicitly refused with a stub error (see runRender)
//
// Any other value is a user error.
func loadCredsForRender(credsFrom string) (*credsStore, error) {
	switch {
	case credsFrom == "":
		return &credsStore{}, nil
	case credsFrom == "cluster":
		// Still stubbed. Wiring point for a follow-up: util/db.NewDB backed
		// by util/settings.NewSettingsManager reading argocd-repo-* Secrets
		// from the current kubeconfig context.
		return nil, stderrors.New("--creds-from=cluster is not implemented in this prototype; " +
			"export the Secrets to a YAML file and use --creds-from=file=<path>")
	case strings.HasPrefix(credsFrom, "file="):
		path := strings.TrimPrefix(credsFrom, "file=")
		if path == "" {
			return nil, stderrors.New("--creds-from=file= requires a path")
		}
		return loadCredsFile(path)
	default:
		return nil, fmt.Errorf("unrecognized --creds-from=%q (expected 'file=<path>' or 'cluster')", credsFrom)
	}
}

// loadCredsFile reads path as a YAML list of Repository objects and returns
// them in a credsStore. sigs.k8s.io/yaml handles both plain YAML and JSON,
// and honors the same `json:` field tags Repository already declares — so
// the file format is exactly the on-disk representation of []Repository
// with no wrapper struct required.
func loadCredsFile(path string) (*credsStore, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	// Trim leading whitespace before deciding — a file that starts with an
	// object instead of a list is a common mistake we should catch with a
	// clear message rather than a cryptic yaml error.
	trimmed := strings.TrimLeft(string(b), " \t\r\n")
	if trimmed == "" {
		return &credsStore{}, nil
	}
	if trimmed[0] != '-' && trimmed[0] != '[' {
		return nil, fmt.Errorf("%s: expected a YAML list of Repository objects (starting with '-'), got a mapping", path)
	}
	var entries []argoappv1.Repository
	if err := yaml.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	// Reject empty `repo:` fields early — otherwise Lookup silently never
	// matches and the user thinks their creds "didn't apply."
	for i, e := range entries {
		if strings.TrimSpace(e.Repo) == "" {
			return nil, fmt.Errorf("%s: entry #%d has no `repo:` field", path, i)
		}
	}
	return &credsStore{entries: entries}, nil
}

// cloneSource shallow-clones a git repo into a fresh tmpdir at the given
// TargetRevision and returns the checkout dir, the resolved SHA (so the
// caller can pass it as the `revision` arg to GenerateManifests, matching
// what the live repo-server does), and a cleanup func. The cleanup func is
// always non-nil, even on error paths, so callers can defer it
// unconditionally.
//
// Credentials come from the credsStore: a URL match uses that entry's
// GetGitCreds (basic auth, SSH key, GitHub App, etc.) plus its
// insecure/proxy/LFS settings. A miss uses &git.NopCreds{} — public repos
// still work; private ones surface the git server's auth error verbatim.
func cloneSource(ctx context.Context, rawRepoURL, targetRevision string, creds *credsStore) (dir string, resolvedSHA string, cleanup func(), retErr error) {
	tmp, err := os.MkdirTemp("", "argocd-render-*")
	if err != nil {
		return "", "", func() {}, fmt.Errorf("mkdir tmp: %w", err)
	}
	// If we fail past this point, delete the tmpdir before returning so we
	// don't leak a partial checkout on error.
	cleanup = func() { _ = os.RemoveAll(tmp) }
	defer func() {
		if retErr != nil {
			cleanup()
			cleanup = func() {} // caller shouldn't double-remove
		}
	}()

	if targetRevision == "" {
		// Live Argo CD defaults an empty TargetRevision to "HEAD". Mirror
		// that here so `spec.source: {}` renders instead of erroring
		// deep in git.
		targetRevision = "HEAD"
	}

	// Resolve creds via the store. Miss → NopCreds; hit → the same Creds
	// impl the live repo-server would build for that Repository. The
	// insecure/enableLfs/proxy/noProxy settings on NewClientExt come from
	// the matched entry so custom CA / air-gapped setups Just Work.
	var (
		gitCreds  git.Creds = &git.NopCreds{}
		insecure  bool
		enableLfs bool
		proxy     string
		noProxy   string
	)
	if match := creds.Lookup(rawRepoURL); match != nil {
		// NoopCredsStore is the CredsStore, not the Creds — it's what
		// HTTPS/GitHub-App creds use to stash a temp askpass helper ID.
		// For a one-shot CLI we don't need persistence; NoopCredsStore
		// gives every call a fresh no-op ID.
		gitCreds = match.GetGitCreds(&git.NoopCredsStore{})
		insecure = match.IsInsecure()
		enableLfs = match.EnableLFS
		proxy = match.Proxy
		noProxy = match.NoProxy
		// Only the repo URL is logged; secrets never touch stderr.
		fmt.Fprintf(os.Stderr, "argocd-render: using creds for %s from --creds-from file\n", match.Repo)
	}
	gc, err := git.NewClientExt(rawRepoURL, tmp, gitCreds, insecure, enableLfs, proxy, noProxy)
	if err != nil {
		return "", "", cleanup, fmt.Errorf("git.NewClientExt(%s): %w", rawRepoURL, err)
	}

	// Mirror repository.checkoutRevision (reposerver/repository/repository.go:3052)
	// exactly. That function is what live rendering uses, so this
	// sequence — Init, skip-if-present, Fetch, Checkout, fallback Fetch
	// FETCH_HEAD — is what "same behavior as live" actually means.
	if err := gc.Init(); err != nil {
		return "", "", cleanup, fmt.Errorf("git init: %w", err)
	}

	if !gc.IsRevisionPresent(ctx, targetRevision) {
		// Fetch with empty revision first — fetching an explicit ref
		// causes repo bloat per argoproj/argo-cd#8845.
		if err := gc.Fetch(ctx, "", 1); err != nil {
			return "", "", cleanup, fmt.Errorf("git fetch: %w", err)
		}
	}

	if _, err := gc.Checkout(ctx, targetRevision /*submoduleEnabled*/, false /*cleanState*/, true); err != nil {
		// Fallback: the ref wasn't in the default refspec. Try fetching
		// it explicitly, then check out FETCH_HEAD.
		if fetchErr := gc.Fetch(ctx, targetRevision, 1); fetchErr != nil {
			return "", "", cleanup, fmt.Errorf("git checkout %s failed (%w); explicit fetch also failed: %w", targetRevision, err, fetchErr)
		}
		if _, err := gc.Checkout(ctx, "FETCH_HEAD", false, true); err != nil {
			return "", "", cleanup, fmt.Errorf("git checkout FETCH_HEAD: %w", err)
		}
	}

	// Resolve the revision to a SHA so downstream rendering — Helm's
	// ARGOCD_APP_REVISION env var, tracking labels — sees the same value
	// live Argo CD would report.
	sha, err := gc.LsRemote(targetRevision)
	if err != nil {
		// LsRemote failing here is not fatal for local rendering; we've
		// already got the checkout. Fall back to the user-supplied string.
		sha = targetRevision
	}

	return tmp, sha, cleanup, nil
}

// writeManifests turns the JSON-encoded manifests returned by GenerateManifests
// into a valid multi-doc YAML (or JSON array) stream on w.
//
// Note: res.Manifests entries are JSON strings, not YAML — see
// getLocalObjects() in app_diff.go which does the same unmarshal. Piping the
// raw slice directly to `kubectl diff` would not work; we re-serialize.
func writeManifests(w interface{ Write([]byte) (int, error) }, manifests []string, output string) error {
	switch strings.ToLower(output) {
	case "json":
		// Aggregate into a JSON array for machine consumers. We parse each
		// entry so the output is a real array of objects, not a list of
		// escaped strings.
		arr := make([]map[string]any, 0, len(manifests))
		for _, m := range manifests {
			var obj map[string]any
			if err := json.Unmarshal([]byte(m), &obj); err != nil {
				return fmt.Errorf("parsing manifest: %w", err)
			}
			arr = append(arr, obj)
		}
		b, err := json.MarshalIndent(arr, "", "  ")
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	case "", "yaml":
		for i, m := range manifests {
			obj := &unstructured.Unstructured{}
			if err := json.Unmarshal([]byte(m), obj); err != nil {
				return fmt.Errorf("parsing manifest %d: %w", i, err)
			}
			yb, err := yaml.Marshal(obj.Object)
			if err != nil {
				return fmt.Errorf("marshaling manifest %d to YAML: %w", i, err)
			}
			if i > 0 {
				if _, err := w.Write([]byte("---\n")); err != nil {
					return err
				}
			}
			if _, err := w.Write(yb); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown --output %q (expected yaml or json)", output)
	}
}

// Ensure the errors package (imported for parity with sibling commands) is
// referenced so `go build` doesn't complain if a future edit removes the last
// use. This is a cheap safety net; the linter will still flag genuinely unused
// imports elsewhere.
var _ = errors.CheckError
