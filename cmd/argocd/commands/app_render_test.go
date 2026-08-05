package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/common"
	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/askpass"
	"github.com/argoproj/argo-cd/v3/util/db"
	settingsutil "github.com/argoproj/argo-cd/v3/util/settings"
)

// requireBinary skips the test when the given executable is not on PATH. Offline rendering
// shells out to the real helm/kustomize binaries, exactly like the repo-server does.
func requireBinary(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%q not found in PATH; skipping (offline render requires the real binary)", name)
	}
}

// runGit runs a git command in dir and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, string(out))
}

// writeFile writes content to dir/rel, creating parent dirs.
func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

// initGitRepo creates a git repo in a fresh temp dir, applies files, commits, and returns the
// repo path (usable as a file:// URL) so tests can render from it without any network access.
func initGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "checkout", "-b", "main")
	for rel, content := range files {
		writeFile(t, dir, rel, content)
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "init")
	return dir
}

// renderAppForTest renders an application against a fake ArgoCD client seeded with the minimal
// argocd-cm/argocd-secret plus any extra objects, and returns the rendered objects.
func renderAppForTest(t *testing.T, app *argoappv1.Application, namespace string, extra ...runtime.Object) []*unstructured.Unstructured {
	t.Helper()
	objs := []runtime.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "argocd-cm",
			Namespace: namespace,
			Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
		}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "argocd-secret", Namespace: namespace}},
	}
	objs = append(objs, extra...)
	kubeClient := fake.NewSimpleClientset(objs...)
	opts := &renderOptions{argocdNamespace: namespace, output: "yaml"}
	rendered, err := renderApplication(t.Context(), app, opts, kubeClient)
	require.NoError(t, err)
	return rendered
}

func TestRenderKustomizeSource(t *testing.T) {
	requireBinary(t, "kustomize")
	repo := initGitRepo(t, map[string]string{
		"kustomize/kustomization.yaml": "resources:\n- deployment.yaml\n",
		"kustomize/deployment.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-deploy
spec:
  replicas: 1
  selector:
    matchLabels:
      app: my
  template:
    metadata:
      labels:
        app: my
    spec:
      containers:
      - name: c
        image: nginx:1.25
`,
	})

	app := &argoappv1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "kust-app", Namespace: "argocd"},
		Spec: argoappv1.ApplicationSpec{
			Project: "default",
			Source: &argoappv1.ApplicationSource{
				RepoURL:        "file://" + repo,
				Path:           "kustomize",
				TargetRevision: "main",
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}

	objs := renderAppForTest(t, app, "argocd")
	require.Len(t, objs, 1)
	assert.Equal(t, "Deployment", objs[0].GetKind())
	assert.Equal(t, "my-deploy", objs[0].GetName())
}

func TestRenderHelmSourceWithInlineValues(t *testing.T) {
	requireBinary(t, "helm")
	repo := initGitRepo(t, map[string]string{
		"chart/Chart.yaml":  "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/values.yaml": "replicas: 1\nimage: nginx:1.24\n",
		"chart/templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-demo
spec:
  replicas: {{ .Values.replicas }}
  template:
    spec:
      containers:
      - name: c
        image: {{ .Values.image }}
`,
	})

	app := &argoappv1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "helm-app", Namespace: "argocd"},
		Spec: argoappv1.ApplicationSpec{
			Project: "default",
			Source: &argoappv1.ApplicationSource{
				RepoURL:        "file://" + repo,
				Path:           "chart",
				TargetRevision: "main",
				Helm: &argoappv1.ApplicationSourceHelm{
					Values: "replicas: 3\n",
				},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}

	objs := renderAppForTest(t, app, "argocd")
	require.Len(t, objs, 1)
	deploy := objs[0]
	assert.Equal(t, "Deployment", deploy.GetKind())
	replicas, found, err := unstructured.NestedInt64(deploy.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(3), replicas, "inline Helm values should override chart defaults")
}

func TestRenderMultiSourceWithRefValueFile(t *testing.T) {
	requireBinary(t, "helm")
	valuesRepo := initGitRepo(t, map[string]string{
		"envs/prod.yaml": "replicas: 5\nimage: nginx:1.26\n",
	})
	chartRepo := initGitRepo(t, map[string]string{
		"chart/Chart.yaml":  "apiVersion: v2\nname: demo\nversion: 0.1.0\n",
		"chart/values.yaml": "replicas: 1\nimage: nginx:1.24\n",
		"chart/templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: multi-demo
spec:
  replicas: {{ .Values.replicas }}
  template:
    spec:
      containers:
      - name: c
        image: {{ .Values.image }}
`,
	})

	app := &argoappv1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-app", Namespace: "argocd"},
		Spec: argoappv1.ApplicationSpec{
			Project: "default",
			Sources: argoappv1.ApplicationSources{
				{
					RepoURL:        "file://" + valuesRepo,
					TargetRevision: "main",
					Ref:            "values",
				},
				{
					RepoURL:        "file://" + chartRepo,
					Path:           "chart",
					TargetRevision: "main",
					Helm: &argoappv1.ApplicationSourceHelm{
						ValueFiles: []string{"$values/envs/prod.yaml"},
					},
				},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}

	objs := renderAppForTest(t, app, "argocd")
	require.Len(t, objs, 1, "ref-only source must not emit manifests")
	deploy := objs[0]

	// The value file comes entirely from the $ref source, so both overridden values must reflect
	// it (replicas: 5, image: nginx:1.26) rather than the chart defaults (replicas: 1, nginx:1.24).
	replicas, found, err := unstructured.NestedInt64(deploy.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(5), replicas, "replicas should come from the $ref value file, not the chart default (1)")

	containers, found, err := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, containers, 1)
	container := containers[0].(map[string]any)
	assert.Equal(t, "nginx:1.26", container["image"], "image should come from the $ref value file, not the chart default (nginx:1.24)")
}

func TestReadSecretObjects(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "repo.yaml", `apiVersion: v1
kind: Secret
metadata:
  name: repo-my
  labels:
    argocd.argoproj.io/secret-type: repository
stringData:
  url: https://example.com/my.git
  username: user
  password: pass
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
data:
  application.instanceLabelKey: mykey
`)
	writeFile(t, dir, "ignored.txt", "not yaml")

	objs, err := readSecretObjects(dir, "argocd")
	require.NoError(t, err)
	require.Len(t, objs, 2)

	kinds := map[string]bool{}
	for _, o := range objs {
		switch typed := o.(type) {
		case *corev1.Secret:
			kinds["Secret"] = true
			assert.Equal(t, "argocd", typed.Namespace, "namespace should be defaulted")
		case *corev1.ConfigMap:
			kinds["ConfigMap"] = true
		}
	}
	assert.True(t, kinds["Secret"])
	assert.True(t, kinds["ConfigMap"])
}

func TestLoadApplicationFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.yaml")
	app := &argoappv1.Application{
		TypeMeta:   metav1.TypeMeta{Kind: "Application", APIVersion: "argoproj.io/v1alpha1"},
		ObjectMeta: metav1.ObjectMeta{Name: "a"},
		Spec: argoappv1.ApplicationSpec{
			Source: &argoappv1.ApplicationSource{RepoURL: "file:///tmp/x", Path: "."},
		},
	}
	data, err := yaml.Marshal(app)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))

	loaded, err := loadApplicationFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "a", loaded.Name)

	badPath := filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(badPath, []byte("kind: ConfigMap\n"), 0o644))
	_, err = loadApplicationFromFile(badPath)
	require.Error(t, err)
}

// httpsRepoSecret builds a repository Secret carrying HTTPS credentials for repoURL, matching the
// shape the ArgoCD secret store uses (label + url/username/password keys).
func httpsRepoSecret(name, namespace, repoURL, username, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
			},
		},
		Data: map[string][]byte{
			"url":      []byte(repoURL),
			"username": []byte(username),
			"password": []byte(password),
			"type":     []byte("git"),
		},
	}
}

// TestRenderResolvesHTTPSRepoCredentials seeds a repo-* Secret with HTTPS credentials and verifies
// that (a) rendering clones the repo end-to-end using the resolved repository, and (b) the exact
// credentials the git client would use during cloning are the seeded ones, observed through the
// askpass server (the same path a real git process queries for HTTPS auth). A file:// URL is used
// so no network is required.
func TestRenderResolvesHTTPSRepoCredentials(t *testing.T) {
	requireBinary(t, "kustomize")

	repo := initGitRepo(t, map[string]string{
		"kustomize/kustomization.yaml": "resources:\n- cm.yaml\n",
		"kustomize/cm.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: creds-demo
data:
  ok: "true"
`,
	})
	repoURL := "file://" + repo

	const (
		namespace = "argocd"
		username  = "git-user"
		password  = "s3cr3t-token"
	)
	repoSecret := httpsRepoSecret("repo-creds-demo", namespace, repoURL, username, password)

	app := &argoappv1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "creds-app", Namespace: namespace},
		Spec: argoappv1.ApplicationSpec{
			Project: "default",
			Source: &argoappv1.ApplicationSource{
				RepoURL:        repoURL,
				Path:           "kustomize",
				TargetRevision: "main",
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}

	// (a) End-to-end: the resolved-credential path clones and renders successfully.
	objs := renderAppForTest(t, app, namespace, repoSecret)
	require.Len(t, objs, 1)
	assert.Equal(t, "ConfigMap", objs[0].GetKind())
	assert.Equal(t, "creds-demo", objs[0].GetName())

	// (b) The credentials wired into the git client are exactly the seeded ones. We rebuild the
	// same db the command uses, resolve the repository, and inspect the git credentials the way a
	// real git process would: HTTPSCreds.Environ() registers the username/password with the askpass
	// server under a nonce, which the git-ask-pass helper then queries during cloning.
	kubeClient := fake.NewSimpleClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      "argocd-cm",
			Namespace: namespace,
			Labels:    map[string]string{"app.kubernetes.io/part-of": "argocd"},
		}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "argocd-secret", Namespace: namespace}},
		repoSecret,
	)
	settingsMgr := settingsutil.NewSettingsManager(t.Context(), kubeClient, namespace)
	argoDB := db.NewDB(namespace, settingsMgr, kubeClient)

	resolved, err := argoDB.GetRepository(t.Context(), repoURL, "default")
	require.NoError(t, err)
	assert.Equal(t, repoURL, resolved.Repo)
	assert.Equal(t, username, resolved.Username, "username should be resolved from the repo secret")
	assert.Equal(t, password, resolved.Password, "password should be resolved from the repo secret")

	sock := filepath.Join(t.TempDir(), "askpass.sock")
	askpassServer := askpass.NewServer(sock)
	closer, err := askpassServer.Start(sock)
	require.NoError(t, err)
	defer func() { _ = closer.Close() }()

	creds := resolved.GetGitCreds(askpassServer)
	credCloser, env, err := creds.Environ()
	require.NoError(t, err)
	defer func() { _ = credCloser.Close() }()

	// Extract the nonce the git client would pass to the askpass helper.
	var nonce string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, askpass.ASKPASS_NONCE_ENV+"="); ok {
			nonce = v
		}
	}
	require.NotEmpty(t, nonce, "HTTPS creds must register a nonce with the askpass server")

	resp, err := askpassServer.GetCredentials(t.Context(), &askpass.CredentialsRequest{Nonce: nonce})
	require.NoError(t, err)
	assert.Equal(t, username, resp.Username, "git client would receive the seeded username during cloning")
	assert.Equal(t, password, resp.Password, "git client would receive the seeded password during cloning")
}
