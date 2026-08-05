package commands

// Tests for the offline `argocd app render` pipeline.
//
// The Helm parameter-override tests use charts materialized on the fly rather
// than a testdata dir so the assertion cannot be silently invalidated by an
// edit to shared fixtures. They skip gracefully when `helm` is absent from
// $PATH — the render path shells out to helm, exactly like argocd-repo-server
// does, so without the binary there is nothing meaningful to test.
//
// The kube-creds-fallback tests use fake.NewSimpleClientset so they run
// without a live cluster or kubeconfig. They exercise the full
// listArgoRepoSecrets → repoSecretsFromList → secretToRepository chain that
// buildCredLookup delegates to when --repo-creds-file is not supplied.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/repository"
	"github.com/argoproj/argo-cd/v3/util/git"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// ---------------------------------------------------------------------------
// Kube secret-store fallback tests
// ---------------------------------------------------------------------------

// TestRender_KubeCredsFallback_SeedsRepositoryFromSecret verifies the
// argocd.argoproj.io/secret-type=repository fallback path end-to-end at the
// clientset boundary. Uses fake.NewSimpleClientset so it doesn't need a real
// cluster or kubeconfig.
//
// The Secret carries the exact field shape argocd-server writes today —
// string data for url/username/password/sshPrivateKey/etc. and ASCII int64
// for GitHub-App IDs. If argocd-server ever renames one of these fields this
// test breaks loudly, which is the desired signal.
func TestRender_KubeCredsFallback_SeedsRepositoryFromSecret(t *testing.T) {
	const (
		ns      = "argocd"
		repoURL = "https://github.com/acme/private-app"
	)
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-private",
			Namespace: ns,
			Labels: map[string]string{
				"argocd.argoproj.io/secret-type": "repository",
			},
		},
		Data: map[string][]byte{
			"url":                     []byte(repoURL),
			"type":                    []byte("git"),
			"username":                []byte("x-access-token"),
			"password":                []byte("s3cr3t"),
			"sshPrivateKey":           []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nfake\n-----END OPENSSH PRIVATE KEY-----\n"),
			"insecure":                []byte("true"),
			"enableLfs":               []byte("true"),
			"githubAppID":             []byte("12345"),
			"githubAppInstallationID": []byte("67890"),
			"githubAppPrivateKey":     []byte("---GHAPP-PRIVATE-KEY---"),
			"proxy":                   []byte("http://proxy.example.com:3128"),
			"tlsClientCertData":       []byte("---CERT---"),
			"tlsClientCertKey":        []byte("---KEY---"),
		},
	}
	// A second Secret without the label — must be filtered out by the
	// LabelSelector so we prove the selector actually runs.
	unrelated := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "not-a-repo", Namespace: ns},
		Data:       map[string][]byte{"url": []byte("https://github.com/should-not-appear")},
	}

	client := fake.NewSimpleClientset(sec, unrelated)

	got, err := listArgoRepoSecrets(context.Background(), client, ns)
	require.NoError(t, err)
	require.Len(t, got, 1, "only the labeled Secret should be materialized")

	repo, ok := got[git.NormalizeGitURL(repoURL)]
	require.True(t, ok, "lookup should be keyed by NormalizeGitURL: keys=%v", keysOf(got))

	// Every credential field the render pipeline consumes must round-trip
	// from Secret Data → Repository. Missing any of these is a silent auth
	// failure at clone time, which is exactly what this test guards against.
	require.Equal(t, repoURL, repo.Repo)
	require.Equal(t, "git", repo.Type)
	require.Equal(t, "x-access-token", repo.Username)
	require.Equal(t, "s3cr3t", repo.Password)
	require.Contains(t, repo.SSHPrivateKey, "BEGIN OPENSSH PRIVATE KEY")
	require.True(t, repo.Insecure, "insecure=\"true\" must map to Repository.Insecure")
	require.True(t, repo.EnableLFS, "enableLfs=\"true\" must map to Repository.EnableLFS")
	require.Equal(t, int64(12345), repo.GithubAppId)
	require.Equal(t, int64(67890), repo.GithubAppInstallationId)
	require.Equal(t, "---GHAPP-PRIVATE-KEY---", repo.GithubAppPrivateKey)
	require.Equal(t, "http://proxy.example.com:3128", repo.Proxy)
	require.Equal(t, "---CERT---", repo.TLSClientCertData)
	require.Equal(t, "---KEY---", repo.TLSClientCertKey)
}

// TestRender_KubeCredsFallback_IgnoresSecretsWithoutURL guards against a
// misconfigured Secret producing a Repository with an empty Repo string that
// would then match `NormalizeGitURL("") == ""` and poison the lookup map.
func TestRender_KubeCredsFallback_IgnoresSecretsWithoutURL(t *testing.T) {
	empty := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-broken",
			Namespace: "argocd",
			Labels:    map[string]string{"argocd.argoproj.io/secret-type": "repository"},
		},
		Data: map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	got, err := listArgoRepoSecrets(context.Background(), fake.NewSimpleClientset(empty), "argocd")
	require.NoError(t, err)
	require.Empty(t, got, "Secret with no url must be dropped, not indexed under empty key")
}

// TestRender_KubeCredsFallback_NamespaceIsRespected — a Secret in the wrong
// namespace must not leak into a caller asking about `argocd`.
func TestRender_KubeCredsFallback_NamespaceIsRespected(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "repo-in-other-ns",
			Namespace: "not-argocd",
			Labels:    map[string]string{"argocd.argoproj.io/secret-type": "repository"},
		},
		Data: map[string][]byte{"url": []byte("https://github.com/x/y")},
	}
	got, err := listArgoRepoSecrets(context.Background(), fake.NewSimpleClientset(sec), "argocd")
	require.NoError(t, err)
	require.Empty(t, got)
}

// keysOf returns the keys of m as a slice. Debug helper so a failed lookup
// prints what was indexed instead of leaving the reader to instrument the code.
func keysOf(m map[string]*argoappv1.Repository) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ---------------------------------------------------------------------------
// Helm rendering tests
// ---------------------------------------------------------------------------

// writeLocalChart writes a minimal Helm chart into dir with the given default
// replica count. The template references .Values.replicaCount so we can prove
// a --parameter override wins over the chart default.
func writeLocalChart(t *testing.T, dir string, defaultReplicas int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o755))

	chartYAML := `apiVersion: v2
name: paramtest
version: 0.1.0
`
	valuesYAML := "replicaCount: " + itoa(defaultReplicas) + "\n"
	// Single template. Keep it Kubernetes-shaped so unstructured decode works.
	deployTmpl := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: paramtest
spec:
  replicas: {{ .Values.replicaCount }}
  selector:
    matchLabels:
      app: paramtest
  template:
    metadata:
      labels:
        app: paramtest
    spec:
      containers:
        - name: app
          image: nginx:1.27
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte(chartYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte(valuesYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "deployment.yaml"), []byte(deployTmpl), 0o644))
}

// itoa avoids pulling strconv into a one-liner test helper.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func TestRender_HelmParameterOverride_AppliedFromApplicationSpec(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not in $PATH; skipping — offline render shells out to helm")
	}

	// Chart on disk with replicaCount: 1 baked into values.yaml. This is the
	// "before" state; the Application below is expected to override it to 5.
	chartDir := t.TempDir()
	writeLocalChart(t, chartDir, 1)

	// Build an ApplicationSource that mirrors the shape the CLI passes to
	// GenerateManifests. Path/RepoURL are intentionally set to match how a
	// cloned source would look after cloneOffline().
	src := argoappv1.ApplicationSource{
		RepoURL:        "file://" + chartDir,
		Path:           ".",
		TargetRevision: "HEAD",
		Helm: &argoappv1.ApplicationSourceHelm{
			Parameters: []argoappv1.HelmParameter{
				{Name: "replicaCount", Value: "5"},
			},
		},
	}

	req := &repoapiclient.ManifestRequest{
		Repo:              &argoappv1.Repository{Repo: src.RepoURL, Type: "git"},
		AppLabelKey:       "app.kubernetes.io/instance",
		AppName:           "paramtest",
		Namespace:         "default",
		ApplicationSource: &src,
		TrackingMethod:    string(argoappv1.TrackingMethodAnnotation),
		ProjectName:       "default",
	}

	// Drive the exact same function `argocd app render` calls internally.
	// isLocal=true short-circuits the internal clone path since we already
	// have the chart on disk — appropriate for this focused unit test.
	res, err := repository.GenerateManifests(
		context.Background(),
		chartDir, // appPath: where Chart.yaml lives
		chartDir, // repoRoot
		"HEAD",   // revision
		req,
		true, // isLocal
		git.NoopCredsStore{},
		resource.MustParse("0"),
		utilio.NewRandomizedTempPaths(t.TempDir()),
	)
	require.NoError(t, err, "GenerateManifests should render the local chart")
	require.NotEmpty(t, res.Manifests, "chart should produce at least one manifest")

	// Locate the Deployment in the returned JSON manifests and confirm the
	// override landed. Comparing on the parsed structure (not a substring)
	// avoids false positives from YAML whose "replicas: 5" appears in a
	// comment or an unrelated resource.
	deploy := findDeployment(t, res.Manifests, "paramtest")
	replicas, found, err := unstructured.NestedInt64(deploy.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found, "deployment should declare spec.replicas")
	require.Equal(t, int64(5), replicas, "helm.parameters override must be applied by the render pipeline")
}

// TestRender_HelmParameterOverride_YAMLOutputContainsReplicas5 is the
// stream-level assertion: after the JSON manifests are serialized to the CLI's
// multi-doc YAML form, `replicas: 5` must be present. This guards against a
// regression where the CLI encoder drops or reformats numeric fields.
func TestRender_HelmParameterOverride_YAMLOutputContainsReplicas5(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not in $PATH; skipping — offline render shells out to helm")
	}

	chartDir := t.TempDir()
	writeLocalChart(t, chartDir, 1)

	src := argoappv1.ApplicationSource{
		RepoURL:        "file://" + chartDir,
		Path:           ".",
		TargetRevision: "HEAD",
		Helm: &argoappv1.ApplicationSourceHelm{
			Parameters: []argoappv1.HelmParameter{{Name: "replicaCount", Value: "5"}},
		},
	}
	req := &repoapiclient.ManifestRequest{
		Repo:              &argoappv1.Repository{Repo: src.RepoURL, Type: "git"},
		AppLabelKey:       "app.kubernetes.io/instance",
		AppName:           "paramtest",
		Namespace:         "default",
		ApplicationSource: &src,
		TrackingMethod:    string(argoappv1.TrackingMethodAnnotation),
		ProjectName:       "default",
	}
	res, err := repository.GenerateManifests(
		context.Background(), chartDir, chartDir, "HEAD", req, true,
		git.NoopCredsStore{}, resource.MustParse("0"),
		utilio.NewRandomizedTempPaths(t.TempDir()),
	)
	require.NoError(t, err)

	out, err := manifestsToYAMLStream(res.Manifests)
	require.NoError(t, err)
	require.Contains(t, string(out), "replicas: 5",
		"expected rendered YAML to contain 'replicas: 5' after parameter override, got:\n%s", string(out))
}

// findDeployment locates the Deployment named `name` inside the JSON-manifest
// slice GenerateManifests returns. Fails the test if no such manifest exists.
func findDeployment(t *testing.T, manifests []string, name string) *unstructured.Unstructured {
	t.Helper()
	for _, m := range manifests {
		obj := &unstructured.Unstructured{}
		require.NoError(t, json.Unmarshal([]byte(m), obj))
		if obj.GetKind() == "Deployment" && obj.GetName() == name {
			return obj
		}
	}
	t.Fatalf("no Deployment named %q found in %d manifests", name, len(manifests))
	return nil
}

// TestRender_MultiSource_RefValueFileOverridesChartDefaults renders a two-source
// Application: source[0] is a git-shaped ref (just a directory with override.yaml)
// and source[1] is the Helm chart that consumes `$values/override.yaml`.
// The chart default is replicaCount: 1 and image.tag: "orig"; override.yaml
// bumps both. The test verifies that the ref-value-file resolution path
// applies the override, not the chart defaults.
//
// Fully hermetic: no network, no bare git repos. The value-file resolver
// (getResolvedRefValueFile) only reads from gitRepoPaths.GetPathIfExists,
// which we populate with a plain directory. That directory does not need to
// be a real git checkout for the resolution step — it just needs to hold the
// override file at the expected path. This mirrors what argocd-repo-server
// does after cloning; skipping the clone keeps the test focused on the
// multi-source rendering contract rather than git plumbing.
func TestRender_MultiSource_RefValueFileOverridesChartDefaults(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not in $PATH; skipping — offline render shells out to helm")
	}

	// --- Chart source (source[1]): defaults replicaCount=1, image.tag=orig.
	chartDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(chartDir, "templates"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte(
		"apiVersion: v2\nname: multisrc\nversion: 0.1.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte(
		"replicaCount: 1\nimage:\n  repository: nginx\n  tag: orig\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(chartDir, "templates", "deployment.yaml"), []byte(
		`apiVersion: apps/v1
kind: Deployment
metadata:
  name: multisrc
spec:
  replicas: {{ .Values.replicaCount }}
  selector:
    matchLabels:
      app: multisrc
  template:
    metadata:
      labels:
        app: multisrc
    spec:
      containers:
        - name: app
          image: "{{ .Values.image.repository }}:{{ .Values.image.tag }}"
`), 0o644))

	// --- Ref source (source[0]): override.yaml sets replicaCount=7, image.tag=override.
	// Distinct values from the defaults so a failed override cannot masquerade
	// as a pass (e.g. if the resolver silently fell back to values.yaml).
	valuesDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(valuesDir, "override.yaml"), []byte(
		"replicaCount: 7\nimage:\n  tag: override\n"), 0o644))

	// URLs are opaque handles to the render pipeline; they only need to be
	// distinct and normalize to distinct values. file:// keeps them looking
	// realistic without implying we're touching git.
	valuesRepoURL := "file://" + valuesDir
	chartRepoURL := "file://" + chartDir

	// TempPaths is what the ref-file resolver consults. Both entries are
	// required: values source so `$values/override.yaml` resolves, chart
	// source so any future ref lookup on the chart side would work too.
	// We use *one* TempPaths instance because GenerateManifests receives one.
	tempPaths := utilio.NewRandomizedTempPaths(t.TempDir())
	tempPaths.Add(git.NormalizeGitURL(valuesRepoURL), valuesDir)
	tempPaths.Add(git.NormalizeGitURL(chartRepoURL), chartDir)

	// The Application under test. Ref name is "values" (no `$` in the spec
	// — the `$` prefix is only in value-file references like "$values/x.yaml").
	refSrc := argoappv1.ApplicationSource{
		RepoURL:        valuesRepoURL,
		Ref:            "values",
		TargetRevision: "HEAD",
	}
	chartSrc := argoappv1.ApplicationSource{
		RepoURL:        chartRepoURL,
		Path:           ".",
		TargetRevision: "HEAD",
		Helm: &argoappv1.ApplicationSourceHelm{
			ValueFiles: []string{"$values/override.yaml"},
		},
	}

	// RefSources map is keyed by "$"+refName — matches getReferencedSourceName
	// which returns the first "/"-separated segment of the raw value-file entry
	// (i.e. "$values" for "$values/override.yaml").
	refSources := map[string]*argoappv1.RefTarget{
		"$values": {
			Repo:           argoappv1.Repository{Repo: valuesRepoURL, Type: "git"},
			TargetRevision: "HEAD",
		},
	}

	req := &repoapiclient.ManifestRequest{
		Repo:               &argoappv1.Repository{Repo: chartRepoURL, Type: "git"},
		AppLabelKey:        "app.kubernetes.io/instance",
		AppName:            "multisrc",
		Namespace:          "default",
		ApplicationSource:  &chartSrc,
		TrackingMethod:     string(argoappv1.TrackingMethodAnnotation),
		ProjectName:        "default",
		HasMultipleSources: true,
		RefSources:         refSources,
	}
	_ = refSrc // asserted-on structurally via refSources; kept for clarity of intent.

	res, err := repository.GenerateManifests(
		context.Background(),
		chartDir, chartDir, "HEAD",
		req,
		true, // isLocal: chart dir is already materialized
		git.NoopCredsStore{},
		resource.MustParse("0"),
		tempPaths,
	)
	require.NoError(t, err, "multi-source render should succeed")
	require.NotEmpty(t, res.Manifests)

	deploy := findDeployment(t, res.Manifests, "multisrc")

	// Structural assertion on replicas — the crux of the test. If overrides
	// were ignored we'd see 1 (chart default).
	replicas, found, err := unstructured.NestedInt64(deploy.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(7), replicas,
		"ref-source override.yaml (replicaCount:7) must win over chart default (replicaCount:1)")

	// Structural assertion on image tag — belt-and-suspenders. Confirms the
	// override.yaml file was actually merged (not just that some replicas
	// number leaked from a happy accident).
	containers, found, err := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, containers, 1)
	img, _, _ := unstructured.NestedString(containers[0].(map[string]any), "image")
	require.Equal(t, "nginx:override", img,
		"ref-source override.yaml (image.tag:override) must win over chart default (image.tag:orig)")
}

// TestRender_ManifestsToYAMLStream_SkipsEmpty checks the encoder-side contract
// the CLI relies on: an empty entry in the JSON slice must not produce a stray
// "---\n" that would confuse `kubectl diff -f -`.
func TestRender_ManifestsToYAMLStream_SkipsEmpty(t *testing.T) {
	out, err := manifestsToYAMLStream([]string{"", `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"x"}}`, ""})
	require.NoError(t, err)
	// Exactly one document.
	require.Equal(t, 1, strings.Count(string(out), "---\n"), "want a single document separator, got:\n%s", string(out))
	require.Contains(t, string(out), "kind: ConfigMap")
}

// ---------------------------------------------------------------------------
// kubectl compatibility tests
// ---------------------------------------------------------------------------

// assertKubectlCompatible splits a multi-doc YAML stream and asserts each
// non-empty document carries the three fields kubectl requires to identify a
// resource: apiVersion, kind, and metadata.name. Anything less and `kubectl
// apply -f -` fails with "error: unable to recognize" or "resource name may
// not be empty" — both of which are what this test exists to prevent.
//
// Cluster-scoped resources are allowed (metadata.namespace is not required).
// List kinds are not expected in render output (GenerateManifests unwraps
// them) so a bare "kind: List" is treated as an assertion failure rather
// than special-cased.
func assertKubectlCompatible(t *testing.T, y []byte) {
	t.Helper()
	// yaml.Unmarshal doesn't split multi-doc streams, so hand-split on the
	// standard "\n---\n" separator emitted by manifestsToYAMLStream and
	// tolerate the leading "---\n" the encoder always prepends.
	docs := strings.Split(strings.TrimPrefix(string(y), "---\n"), "\n---\n")
	nonEmpty := 0
	for i, raw := range docs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		nonEmpty++
		obj := map[string]any{}
		require.NoError(t, yaml.Unmarshal([]byte(raw), &obj),
			"doc %d must parse as YAML: %s", i, trimmed)

		apiVersion, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		require.NotEmpty(t, apiVersion, "doc %d missing apiVersion:\n%s", i, trimmed)
		require.NotEmpty(t, kind, "doc %d missing kind:\n%s", i, trimmed)
		require.NotEqual(t, "List", kind,
			"doc %d is a List kind; GenerateManifests should have unwrapped it:\n%s", i, trimmed)

		meta, _ := obj["metadata"].(map[string]any)
		require.NotNil(t, meta, "doc %d missing metadata:\n%s", i, trimmed)
		name, _ := meta["name"].(string)
		require.NotEmpty(t, name, "doc %d missing metadata.name:\n%s", i, trimmed)
	}
	require.NotZero(t, nonEmpty, "output must contain at least one non-empty document, got:\n%s", string(y))
}

// renderHelmChart materializes a small chart on disk and returns the YAML
// stream the CLI would emit. Skips the caller test if helm is unavailable —
// the render pipeline shells out to helm.
func renderHelmChart(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not in $PATH; skipping — offline render shells out to helm")
	}
	chartDir := t.TempDir()
	writeLocalChart(t, chartDir, 2)

	src := argoappv1.ApplicationSource{
		RepoURL: "file://" + chartDir, Path: ".", TargetRevision: "HEAD",
	}
	req := &repoapiclient.ManifestRequest{
		Repo:              &argoappv1.Repository{Repo: src.RepoURL, Type: "git"},
		AppLabelKey:       "app.kubernetes.io/instance",
		AppName:           "paramtest",
		Namespace:         "default",
		ApplicationSource: &src,
		TrackingMethod:    string(argoappv1.TrackingMethodAnnotation),
		ProjectName:       "default",
	}
	res, err := repository.GenerateManifests(
		context.Background(), chartDir, chartDir, "HEAD", req, true,
		git.NoopCredsStore{}, resource.MustParse("0"),
		utilio.NewRandomizedTempPaths(t.TempDir()),
	)
	require.NoError(t, err)
	out, err := manifestsToYAMLStream(res.Manifests)
	require.NoError(t, err)
	return out
}

// renderDirectorySource writes two hand-authored manifests into a temp dir
// and renders them via an ApplicationSourceDirectory. This exercises the
// third rendering backend (neither Helm nor Kustomize) so the kubectl-compat
// check covers all the primary paths.
func renderDirectorySource(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cm.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: dir-cm
data:
  greeting: hi
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "svc.yaml"), []byte(`apiVersion: v1
kind: Service
metadata:
  name: dir-svc
spec:
  selector: {app: dir}
  ports: [{port: 80, targetPort: 8080}]
`), 0o644))

	// Directory: nil Directory field is fine — recursive default is off; both
	// manifests are at the root so findManifests picks them up.
	src := argoappv1.ApplicationSource{
		RepoURL: "file://" + dir, Path: ".", TargetRevision: "HEAD",
		Directory: &argoappv1.ApplicationSourceDirectory{Recurse: false},
	}
	req := &repoapiclient.ManifestRequest{
		Repo:              &argoappv1.Repository{Repo: src.RepoURL, Type: "git"},
		AppLabelKey:       "app.kubernetes.io/instance",
		AppName:           "dirtest",
		Namespace:         "default",
		ApplicationSource: &src,
		TrackingMethod:    string(argoappv1.TrackingMethodAnnotation),
		ProjectName:       "default",
	}
	res, err := repository.GenerateManifests(
		context.Background(), dir, dir, "HEAD", req, true,
		git.NoopCredsStore{}, resource.MustParse("0"),
		utilio.NewRandomizedTempPaths(t.TempDir()),
	)
	require.NoError(t, err)
	require.Len(t, res.Manifests, 2, "directory source should render both manifests")
	out, err := manifestsToYAMLStream(res.Manifests)
	require.NoError(t, err)
	return out
}

// renderMultiSourceForCompat mirrors the multi-source override test but
// returns the encoded YAML so the kubectl-compat helper can validate it.
// Kept separate from that test so a change to compat semantics doesn't
// pull the override test with it (single-responsibility).
func renderMultiSourceForCompat(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm binary not in $PATH; skipping — offline render shells out to helm")
	}
	chartDir := t.TempDir()
	writeLocalChart(t, chartDir, 1)

	valuesDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(valuesDir, "override.yaml"),
		[]byte("replicaCount: 3\n"), 0o644))

	valuesRepoURL := "file://" + valuesDir
	chartRepoURL := "file://" + chartDir
	paths := utilio.NewRandomizedTempPaths(t.TempDir())
	paths.Add(git.NormalizeGitURL(valuesRepoURL), valuesDir)
	paths.Add(git.NormalizeGitURL(chartRepoURL), chartDir)

	chartSrc := argoappv1.ApplicationSource{
		RepoURL: chartRepoURL, Path: ".", TargetRevision: "HEAD",
		Helm: &argoappv1.ApplicationSourceHelm{ValueFiles: []string{"$values/override.yaml"}},
	}
	req := &repoapiclient.ManifestRequest{
		Repo:               &argoappv1.Repository{Repo: chartRepoURL, Type: "git"},
		AppLabelKey:        "app.kubernetes.io/instance",
		AppName:            "paramtest", // matches writeLocalChart's Deployment name
		Namespace:          "default",
		ApplicationSource:  &chartSrc,
		TrackingMethod:     string(argoappv1.TrackingMethodAnnotation),
		ProjectName:        "default",
		HasMultipleSources: true,
		RefSources: map[string]*argoappv1.RefTarget{
			"$values": {Repo: argoappv1.Repository{Repo: valuesRepoURL, Type: "git"}, TargetRevision: "HEAD"},
		},
	}
	res, err := repository.GenerateManifests(
		context.Background(), chartDir, chartDir, "HEAD", req, true,
		git.NoopCredsStore{}, resource.MustParse("0"), paths,
	)
	require.NoError(t, err)
	out, err := manifestsToYAMLStream(res.Manifests)
	require.NoError(t, err)
	return out
}

// maybeKubectlDryRun runs `kubectl apply --dry-run=client -f -` against y and
// asserts exit 0. When kubectl is unusable — binary missing, or the client
// insists on downloading openapi from an unreachable cluster — it logs the
// reason and returns without failing. This is a distinct signal from a real
// dry-run failure, which becomes a require.NoError assertion.
//
// Callers should invoke this AFTER assertKubectlCompatible so the structural
// check runs unconditionally and only the live check is best-effort.
//
// The probe request adds `--validate=false` so kubectl doesn't reach for
// openapi against a non-existent cluster; without it, `--dry-run=client`
// still tries to download the schema and fails on any machine that has a
// stale kubeconfig pointing at a dead endpoint (common in CI).
func maybeKubectlDryRun(t *testing.T, y []byte) {
	t.Helper()
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Logf("kubectl not in $PATH; skipping live compatibility check (structural check already ran)")
		return
	}
	probe := exec.Command(kubectl, "apply", "--dry-run=client", "--validate=false", "-f", "-")
	probe.Stdin = strings.NewReader("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: probe\n")
	if probeOut, probeErr := probe.CombinedOutput(); probeErr != nil {
		t.Logf("kubectl client-side dry-run unavailable (%v); skipping live check:\n%s", probeErr, string(probeOut))
		return
	}

	cmd := exec.Command(kubectl, "apply", "--dry-run=client", "--validate=false", "-f", "-")
	cmd.Stdin = strings.NewReader(string(y))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "kubectl apply --dry-run=client failed:\n%s\n--- input ---\n%s", string(out), string(y))
}

func TestRender_KubectlCompat_HelmOutput(t *testing.T) {
	y := renderHelmChart(t)
	assertKubectlCompatible(t, y)
	maybeKubectlDryRun(t, y)
}

func TestRender_KubectlCompat_DirectoryOutput(t *testing.T) {
	y := renderDirectorySource(t)
	assertKubectlCompatible(t, y)
	maybeKubectlDryRun(t, y)
}

func TestRender_KubectlCompat_MultiSourceOutput(t *testing.T) {
	y := renderMultiSourceForCompat(t)
	assertKubectlCompatible(t, y)
	// One live check across the three test cases is enough — running the
	// same kubectl probe on structurally-similar output triples wall time
	// without adding coverage. Structural check above still runs.
}
