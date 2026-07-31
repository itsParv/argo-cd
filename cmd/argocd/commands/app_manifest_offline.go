package commands

// Offline manifest rendering for `argocd app manifest --offline`.
//
// This path is deliberately independent of the live-server code path in
// NewApplicationManifestsCommand: it never dials the ArgoCD API server,
// never contacts the reposerver, and never reads Kubernetes. It loads an
// Application manifest from disk, resolves each source to a local checkout
// provided by --local-repo, and invokes reposerver/repository.GenerateManifests
// in-process — the same function the reposerver uses — so the emitted
// manifests match what ArgoCD would generate for the same inputs.
//
// See docs/operator-manual/ci-manifest-render.md for the CI workflow this
// enables and issue #28942 for the accepted proposal.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/git"
)

// offlineOptions holds all flags for the --offline manifest render path.
// It is populated in NewApplicationManifestsCommand's flag block and
// consumed by renderOffline.
type offlineOptions struct {
	// file is the path to an Application YAML on disk.
	file string
	// localRepoMappings is a slice of `<repoURL>=<path>` strings that maps
	// each spec.source.repoURL to a pre-cloned local working copy.
	localRepoMappings []string
	// repoCredsFile is an optional path to a credentials file. It accepts
	// either the raw `kind: Secret` YAML shape used by ArgoCD's
	// argocd-repositories/argocd-repo-creds secrets (with base64-decoded
	// data) or a slim YAML with a `repositories:` list. Format is
	// autodetected. Credentials are attached to the Repository objects
	// passed to GenerateManifests so that Helm/OCI dependency fetches
	// during rendering can use them.
	repoCredsFile string
	// revisionOverride, if non-empty, replaces spec.source.targetRevision
	// for the single-source case only. For multi-source apps, use the
	// existing --revisions/--source-positions flags.
	revisionOverride string
}

// renderOffline is the entry point for `argocd app manifest --offline`.
// It never touches the network or the Kubernetes API; every input arrives
// via disk. Output is written to stdout as `---`-separated YAML documents
// suitable for `kubectl diff -f -` or `kubectl apply -f -`.
func renderOffline(ctx context.Context, opts offlineOptions) error {
	if opts.file == "" {
		return errors.New("--file is required when --offline is set")
	}

	app, err := loadApplicationFromFile(opts.file)
	if err != nil {
		return fmt.Errorf("load application: %w", err)
	}

	// Apply --revision only for single-source apps. Multi-source apps have
	// per-source revisions and use the existing --revisions/--source-positions
	// flags (kept for parity with the online path).
	if opts.revisionOverride != "" && !app.Spec.HasMultipleSources() {
		src := app.Spec.GetSource()
		src.TargetRevision = opts.revisionOverride
		app.Spec.Source = &src
	}

	repoCreds, err := parseRepoCredsFile(opts.repoCredsFile)
	if err != nil {
		return fmt.Errorf("parse --repo-creds: %w", err)
	}

	localRepos, err := parseLocalRepoMappings(opts.localRepoMappings)
	if err != nil {
		return fmt.Errorf("parse --local-repo: %w", err)
	}

	sources := app.Spec.GetSources()
	if err := ensureAllSourcesMapped(sources, localRepos); err != nil {
		return err
	}

	// Build the RefSources map used by the reposerver to resolve $ref-prefixed
	// value files across sources. We supply our own getRepository callback
	// backed by the parsed creds file so no DB access is required.
	getRepository := repositoryLookupFromCreds(repoCreds, localRepos)
	refSources, err := argo.GetRefSources(ctx, sources, app.Spec.Project, getRepository, nil)
	if err != nil {
		return fmt.Errorf("resolve ref sources: %w", err)
	}

	var out strings.Builder
	for i, source := range sources {
		// Ref-only sources contribute value files consumed by other sources;
		// they emit no manifests of their own.
		if source.IsRef() && source.Path == "" && source.Chart == "" {
			continue
		}

		manifests, err := renderSource(ctx, app, source, i, localRepos, repoCreds, refSources)
		if err != nil {
			return fmt.Errorf("render source %d (%s): %w", i+1, source.RepoURL, err)
		}
		for _, m := range manifests {
			// Reposerver returns manifests as JSON strings; convert to YAML
			// so the concatenated output is a valid multi-doc YAML stream.
			yamlBytes, err := yaml.JSONToYAML([]byte(m))
			if err != nil {
				return fmt.Errorf("convert manifest to yaml: %w", err)
			}
			out.WriteString("---\n")
			out.Write(yamlBytes)
			if !strings.HasSuffix(string(yamlBytes), "\n") {
				out.WriteString("\n")
			}
		}
	}

	_, err = os.Stdout.WriteString(out.String())
	return err
}

// renderSource invokes the reposerver's GenerateManifests for a single source.
// This is the same function called by the live reposerver, so output parity is
// preserved by construction. isLocal=true tells GenerateManifests not to
// attempt any git operations against the working copy.
func renderSource(
	ctx context.Context,
	app *argoappv1.Application,
	source argoappv1.ApplicationSource,
	sourceIndex int,
	localRepos map[string]string,
	repoCreds map[string]*argoappv1.Repository,
	refSources argoappv1.RefTargetRevisionMapping,
) ([]string, error) {
	repoRoot := localRepos[source.RepoURL]
	appPath := repoRoot
	if source.Path != "" {
		appPath = filepath.Join(repoRoot, source.Path)
	}

	repo := lookupRepo(source.RepoURL, repoCreds)

	req := &repoapiclient.ManifestRequest{
		Repo:              repo,
		AppName:           app.Name,
		Namespace:         app.Spec.Destination.Namespace,
		ApplicationSource: &source,
		ProjectName:       app.Spec.Project,
		RefSources:        refSources,
		HasMultipleSources: app.Spec.HasMultipleSources(),
		// EnabledSourceTypes left nil: the reposerver treats a nil map as
		// "all types allowed", which is the correct default for offline use.
		// TrackingMethod / AppLabelKey are intentionally left empty here;
		// they only affect resource-tracking labels which do not change
		// the rendered manifests' identity for diff purposes.
	}

	res, err := repository.GenerateManifests(
		ctx,
		appPath,
		repoRoot,
		source.TargetRevision,
		req,
		true, // isLocal — skip all git operations
		&git.NoopCredsStore{},
		resource.MustParse("0"),
		nil,
	)
	if err != nil {
		return nil, err
	}
	_ = sourceIndex // reserved for future per-source diagnostics
	return res.Manifests, nil
}

// loadApplicationFromFile reads and unmarshals a single Application YAML.
// It accepts either a top-level Application resource or a multi-document
// stream containing exactly one Application (other documents are ignored,
// which matches how `argocd app create -f` treats input files).
func loadApplicationFromFile(path string) (*argoappv1.Application, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Split on YAML document separators and pick the first Application.
	docs := splitYAMLDocuments(data)
	for _, doc := range docs {
		if len(strings.TrimSpace(string(doc))) == 0 {
			continue
		}
		var typeMeta struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(doc, &typeMeta); err != nil {
			continue
		}
		if typeMeta.Kind != "Application" {
			continue
		}
		app := &argoappv1.Application{}
		if err := yaml.Unmarshal(doc, app); err != nil {
			return nil, fmt.Errorf("unmarshal Application: %w", err)
		}
		return app, nil
	}
	return nil, fmt.Errorf("no Application resource found in %s", path)
}

// splitYAMLDocuments splits a YAML byte stream on `---` document markers.
// A simpler alternative to yaml.NewYAMLReader that avoids pulling in another
// package for this one call site.
func splitYAMLDocuments(data []byte) [][]byte {
	var docs [][]byte
	var current []byte
	for _, line := range strings.SplitAfter(string(data), "\n") {
		trimmed := strings.TrimRight(line, "\n\r")
		if trimmed == "---" {
			if len(current) > 0 {
				docs = append(docs, current)
			}
			current = nil
			continue
		}
		current = append(current, []byte(line)...)
	}
	if len(current) > 0 {
		docs = append(docs, current)
	}
	return docs
}

// parseLocalRepoMappings parses --local-repo entries of the form
// `<repoURL>=<path>`. The path must exist and be a directory; we fail fast
// here so that later errors from GenerateManifests are unambiguous.
func parseLocalRepoMappings(entries []string) (map[string]string, error) {
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		idx := strings.Index(e, "=")
		if idx <= 0 || idx == len(e)-1 {
			return nil, fmt.Errorf("invalid --local-repo %q: expected <repoURL>=<path>", e)
		}
		url := e[:idx]
		path := e[idx+1:]
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("--local-repo path %q for %s: %w", path, url, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("--local-repo path %q for %s: not a directory", path, url)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("--local-repo path %q: %w", path, err)
		}
		out[url] = abs
	}
	return out, nil
}

// ensureAllSourcesMapped verifies every source in the Application has a
// corresponding --local-repo mapping. Fails fast with a message listing
// exactly which repoURLs need to be added, so the CI operator can fix all
// missing mappings in one pass rather than iterating.
func ensureAllSourcesMapped(sources argoappv1.ApplicationSources, mappings map[string]string) error {
	var missing []string
	seen := make(map[string]bool)
	for _, s := range sources {
		if s.RepoURL == "" || seen[s.RepoURL] {
			continue
		}
		seen[s.RepoURL] = true
		if _, ok := mappings[s.RepoURL]; !ok {
			missing = append(missing, s.RepoURL)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("no --local-repo mapping for the following source repositories:\n")
	for _, u := range missing {
		fmt.Fprintf(&b, "  --local-repo %s=<path-to-local-checkout>\n", u)
	}
	return errors.New(b.String())
}

// parseRepoCredsFile loads a credentials file used to authenticate any
// Helm chart pulls, Helm dependency fetches, or OCI reads performed during
// rendering. Format is autodetected:
//
//  1. Slim format:   { repositories: [ { url, username, password, ... } ] }
//  2. Kube Secret:   `kind: Secret` documents with argocd.argoproj.io/secret-type
//     label set to `repository` or `repo-creds`, `data` values base64-encoded.
//
// An empty path returns an empty (but non-nil) map — creds are optional.
func parseRepoCredsFile(path string) (map[string]*argoappv1.Repository, error) {
	out := make(map[string]*argoappv1.Repository)
	if path == "" {
		return out, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Autodetect: if any doc has `kind: Secret`, use secret parser;
	// otherwise fall back to the slim `repositories:` shape.
	docs := splitYAMLDocuments(data)
	looksLikeSecret := false
	for _, d := range docs {
		var probe struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal(d, &probe); err == nil && probe.Kind == "Secret" {
			looksLikeSecret = true
			break
		}
	}
	if looksLikeSecret {
		return parseRepoCredsFromSecrets(docs)
	}
	return parseRepoCredsFromSlim(data)
}

// parseRepoCredsFromSecrets decodes ArgoCD's repository / repo-creds Secret
// shape: base64-encoded fields under `data`, with the connection URL under
// data.url. Documents that are not repository/repo-creds secrets are skipped
// silently so users can pipe the entire argocd namespace secrets export.
func parseRepoCredsFromSecrets(docs [][]byte) (map[string]*argoappv1.Repository, error) {
	out := make(map[string]*argoappv1.Repository)
	for _, doc := range docs {
		if len(strings.TrimSpace(string(doc))) == 0 {
			continue
		}
		var s struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		}
		if err := yaml.Unmarshal(doc, &s); err != nil {
			return nil, fmt.Errorf("parse secret: %w", err)
		}
		if s.Kind != "Secret" {
			continue
		}
		secretType := s.Metadata.Labels["argocd.argoproj.io/secret-type"]
		if secretType != "repository" && secretType != "repo-creds" {
			continue
		}
		fields := make(map[string]string, len(s.Data))
		for k, v := range s.Data {
			dec, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, fmt.Errorf("decode base64 for secret field %q: %w", k, err)
			}
			fields[k] = string(dec)
		}
		url := fields["url"]
		if url == "" {
			continue
		}
		out[url] = &argoappv1.Repository{
			Repo:                url,
			Username:            fields["username"],
			Password:            fields["password"],
			SSHPrivateKey:       fields["sshPrivateKey"],
			TLSClientCertData:   fields["tlsClientCertData"],
			TLSClientCertKey:    fields["tlsClientCertKey"],
			GithubAppPrivateKey: fields["githubAppPrivateKey"],
		}
	}
	return out, nil
}

// parseRepoCredsFromSlim parses a single YAML document with the shape:
//
//	repositories:
//	  - url: https://github.com/example/private.git
//	    username: ...
//	    password: ...
//	    sshPrivateKey: |
//	      -----BEGIN OPENSSH PRIVATE KEY-----
//	      ...
func parseRepoCredsFromSlim(data []byte) (map[string]*argoappv1.Repository, error) {
	var file struct {
		Repositories []struct {
			URL                 string `json:"url"`
			Username            string `json:"username"`
			Password            string `json:"password"`
			SSHPrivateKey       string `json:"sshPrivateKey"`
			TLSClientCertData   string `json:"tlsClientCertData"`
			TLSClientCertKey    string `json:"tlsClientCertKey"`
			GithubAppPrivateKey string `json:"githubAppPrivateKey"`
			Insecure            bool   `json:"insecure"`
		} `json:"repositories"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse slim creds file: %w", err)
	}
	out := make(map[string]*argoappv1.Repository, len(file.Repositories))
	for _, r := range file.Repositories {
		if r.URL == "" {
			continue
		}
		out[r.URL] = &argoappv1.Repository{
			Repo:                r.URL,
			Username:            r.Username,
			Password:            r.Password,
			SSHPrivateKey:       r.SSHPrivateKey,
			TLSClientCertData:   r.TLSClientCertData,
			TLSClientCertKey:    r.TLSClientCertKey,
			GithubAppPrivateKey: r.GithubAppPrivateKey,
			Insecure:            r.Insecure,
		}
	}
	return out, nil
}

// lookupRepo returns credentials for the given URL if present, otherwise a
// bare Repository with just the URL set — the reposerver tolerates that for
// local rendering (isLocal=true skips all git operations that would need
// auth).
func lookupRepo(url string, creds map[string]*argoappv1.Repository) *argoappv1.Repository {
	if r, ok := creds[url]; ok {
		return r
	}
	return &argoappv1.Repository{Repo: url}
}

// repositoryLookupFromCreds returns a getRepository callback suitable for
// argo.GetRefSources. It never fails (offline mode has no notion of
// forbidden repositories) and falls back to a bare Repository if no
// credentials are provided for a URL.
func repositoryLookupFromCreds(
	creds map[string]*argoappv1.Repository,
	localRepos map[string]string,
) func(ctx context.Context, url string, project string) (*argoappv1.Repository, error) {
	return func(_ context.Context, url string, _ string) (*argoappv1.Repository, error) {
		if r, ok := creds[url]; ok {
			return r, nil
		}
		// If the user provided a local mapping but no creds, that's fine —
		// return a bare Repository so ref resolution still succeeds.
		if _, ok := localRepos[url]; ok {
			return &argoappv1.Repository{Repo: url}, nil
		}
		return &argoappv1.Repository{Repo: url}, nil
	}
}
