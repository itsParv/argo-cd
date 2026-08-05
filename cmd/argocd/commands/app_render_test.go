package commands

// Unit tests for `argocd app render`.
//
// We split the tests into:
//   - Pure-logic tests for parseLocals, writeManifests, credsStore.
//   - Integration tests that drive the real
//     reposerver/repository.GenerateManifests against fixtures on disk.
//     Plain-directory and git-clone paths run unconditionally; the
//     multi-source Helm test skips cleanly if `helm` isn't on $PATH.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	argoappv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// Thin aliases so the exec.* API is easy to spot when scanning the file.
// (Real code would just call exec.* inline; the aliases are a stylistic
// crutch here for readability of the git-fixture setup.)
var (
	execCommand  = exec.Command
	execLookPath = exec.LookPath
)

func TestParseLocals(t *testing.T) {
	t.Parallel()

	// Table-driven because the parsing rules are the kind of thing that
	// regresses silently when someone adds a new form.
	cases := []struct {
		name       string
		in         []string
		wantPri    string
		wantRefs   map[string]string
		wantErrSub string // if non-empty, expect an error containing this substring
	}{
		{
			name:     "empty",
			in:       nil,
			wantPri:  "",
			wantRefs: map[string]string{},
		},
		{
			name:     "single primary",
			in:       []string{"./chart"},
			wantPri:  "./chart",
			wantRefs: map[string]string{},
		},
		{
			name:     "primary plus one ref",
			in:       []string{"./svc", "values=./vals"},
			wantPri:  "./svc",
			wantRefs: map[string]string{"values": "./vals"},
		},
		{
			name:     "leading dollar on ref name is stripped",
			in:       []string{"$values=./vals"},
			wantPri:  "",
			wantRefs: map[string]string{"values": "./vals"},
		},
		{
			name:       "two primaries is an error",
			in:         []string{"./a", "./b"},
			wantErrSub: "more than one primary",
		},
		{
			name:       "duplicate ref is an error",
			in:         []string{"values=./a", "values=./b"},
			wantErrSub: "specified twice",
		},
		{
			name:       "malformed entry (empty name)",
			in:         []string{"=./vals"},
			wantErrSub: "malformed entry",
		},
		{
			name:       "malformed entry (empty path)",
			in:         []string{"values="},
			wantErrSub: "malformed entry",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pri, refs, err := parseLocals(tc.in)
			if tc.wantErrSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrSub)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantPri, pri)
			assert.Equal(t, tc.wantRefs, refs)
		})
	}
}

func TestWriteManifestsYAML(t *testing.T) {
	t.Parallel()
	// GenerateManifests returns JSON strings; writeManifests must produce
	// valid YAML documents separated by `---\n`. This is the property that
	// makes the output pipeable into `kubectl diff -f -`.
	in := []string{
		`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"},"data":{"k":"v"}}`,
		`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"b"},"stringData":{"password":"x"}}`,
	}
	var buf bytes.Buffer
	require.NoError(t, writeManifests(&buf, in, "yaml"))

	// Structural checks — parse the multi-doc stream back and verify the
	// documents survived. Using sigs.k8s.io/yaml would collapse to a single
	// doc, so we split manually.
	parts := strings.Split(buf.String(), "\n---\n")
	require.Len(t, parts, 2, "expected exactly one `---` separator between two docs")

	var cm map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(parts[0]), &cm))
	assert.Equal(t, "ConfigMap", cm["kind"])
	assert.Equal(t, "a", cm["metadata"].(map[string]any)["name"])

	var sec map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(parts[1]), &sec))
	assert.Equal(t, "Secret", sec["kind"])
}

func TestWriteManifestsJSON(t *testing.T) {
	t.Parallel()
	in := []string{
		`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}}`,
	}
	var buf bytes.Buffer
	require.NoError(t, writeManifests(&buf, in, "json"))

	// The JSON path should emit a real JSON array. We check for the leading
	// '[' — anything else means we accidentally emitted a stream of
	// individual objects, which downstream tools like `jq -e '.[0]'` would
	// choke on.
	assert.True(t, strings.HasPrefix(strings.TrimSpace(buf.String()), "["))
	assert.Contains(t, buf.String(), `"ConfigMap"`)
}

func TestWriteManifestsRejectsUnknownFormat(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := writeManifests(&buf, []string{`{}`}, "toml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown --output")
}

func TestRenderApp_PlainDirectory(t *testing.T) {
	// Integration-ish: builds a real Application in memory pointing at a
	// tmpdir of raw YAML, and drives renderApp end-to-end through
	// reposerver/repository.GenerateManifests. This verifies the wiring
	// (ManifestRequest shape, HasMultipleSources flag, output slice) without
	// depending on kustomize/helm binaries.
	dir := t.TempDir()
	// A single manifest is enough to prove the pipeline runs; the byte-for-
	// byte correctness of the rendered output is the responsibility of
	// GenerateManifests's own test suite.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cm.yaml"), []byte(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: hello
data:
  greeting: world
`), 0o644))

	app := &argoappv1.Application{
		Spec: argoappv1.ApplicationSpec{
			Source: &argoappv1.ApplicationSource{
				RepoURL: "https://example.com/x.git",
				Path:    ".",
				Directory: &argoappv1.ApplicationSourceDirectory{
					Recurse: false,
				},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}
	app.Name = "unit"

	manifests, err := renderApp(t.Context(), app, &renderOptions{project: "default"}, dir, nil, nil)
	require.NoError(t, err)
	require.Len(t, manifests, 1, "expected one manifest from the single-file fixture")

	// GenerateManifests returns JSON; verify by parsing.
	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(manifests[0]), &parsed))
	assert.Equal(t, "ConfigMap", parsed["kind"])
	assert.Equal(t, "hello", parsed["metadata"].(map[string]any)["name"])
}

func TestRenderApp_UnknownRefLocalIsAnError(t *testing.T) {
	t.Parallel()
	// The inverse of the old ref-mismatch test: if the user passes
	// --local foo=... but the Application declares no ref named "foo",
	// that's almost certainly a typo and should fail loudly. Missing refs
	// on the app side are now cloned automatically, so that case is fine.
	app := &argoappv1.Application{
		Spec: argoappv1.ApplicationSpec{
			Sources: argoappv1.ApplicationSources{
				{RepoURL: "https://example.com/main.git", Path: "."},
				{RepoURL: "https://example.com/vals.git", Ref: "values"},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}
	_, err := renderApp(t.Context(), app, &renderOptions{project: "default"}, "/tmp/anywhere", map[string]string{"typo": "/tmp/x"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no ref source named "typo"`)
}

func TestRenderApp_CloneFromFileURL(t *testing.T) {
	// Verifies the remote-clone path end-to-end without needing network
	// access: create a real git repo on disk, point the Application at it
	// via a file:// URL with no --local, and let renderApp clone it into
	// a tmpdir and render.
	//
	// Mirrors the pattern used by reposerver/repository/repository_test.go
	// (e.g. line 3388) which uses file:// URLs to exercise the git client
	// hermetically.
	if _, err := execLookPath("git"); err != nil {
		t.Skip("git not on PATH; can't exercise remote clone")
	}

	srcRepo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := execCommand("git", args...)
		cmd.Dir = srcRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(srcRepo, "cm.yaml"), []byte(`
apiVersion: v1
kind: ConfigMap
metadata:
  name: from-clone
data:
  origin: file-url
`), 0o644))
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial")

	app := &argoappv1.Application{
		Spec: argoappv1.ApplicationSpec{
			Source: &argoappv1.ApplicationSource{
				RepoURL:        "file://" + srcRepo,
				Path:           ".",
				TargetRevision: "main",
				Directory:      &argoappv1.ApplicationSourceDirectory{Recurse: false},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}
	app.Name = "clone-test"

	// No --local: forces the clone path.
	manifests, err := renderApp(t.Context(), app, &renderOptions{project: "default"}, "", nil, nil)
	require.NoError(t, err)
	require.Len(t, manifests, 1, "expected one manifest from the cloned repo")

	var parsed map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(manifests[0]), &parsed))
	assert.Equal(t, "ConfigMap", parsed["kind"])
	assert.Equal(t, "from-clone", parsed["metadata"].(map[string]any)["name"])
}

func TestLoadCredsForRender(t *testing.T) {
	t.Parallel()
	// The three well-defined branches of the flag parser. Anything else is
	// an unrecognized value and should error out — silently doing nothing
	// would let a user's typo look like "creds didn't work."
	t.Run("empty is empty store", func(t *testing.T) {
		t.Parallel()
		s, err := loadCredsForRender("")
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Nil(t, s.Lookup("https://anything"))
	})
	t.Run("cluster is still stubbed", func(t *testing.T) {
		t.Parallel()
		_, err := loadCredsForRender("cluster")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not implemented")
	})
	t.Run("unrecognized value is rejected", func(t *testing.T) {
		t.Parallel()
		_, err := loadCredsForRender("env")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unrecognized")
	})
	t.Run("file= with empty path", func(t *testing.T) {
		t.Parallel()
		_, err := loadCredsForRender("file=")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires a path")
	})
}

func TestLoadCredsFile(t *testing.T) {
	t.Parallel()

	writeTmp := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "creds.yaml")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}

	t.Run("basic list loads", func(t *testing.T) {
		t.Parallel()
		path := writeTmp(t, `
- repo: https://github.com/myorg/private.git
  username: git
  password: ghp_abcdef
- repo: git@github.com:myorg/other.git
  sshPrivateKey: |
    -----BEGIN OPENSSH PRIVATE KEY-----
    fake
    -----END OPENSSH PRIVATE KEY-----
`)
		s, err := loadCredsFile(path)
		require.NoError(t, err)
		require.Len(t, s.entries, 2)
		assert.Equal(t, "ghp_abcdef", s.entries[0].Password)
		assert.Contains(t, s.entries[1].SSHPrivateKey, "OPENSSH")
	})

	t.Run("empty file is fine", func(t *testing.T) {
		t.Parallel()
		path := writeTmp(t, "")
		s, err := loadCredsFile(path)
		require.NoError(t, err)
		assert.Empty(t, s.entries)
	})

	t.Run("mapping (not list) is rejected with a clear message", func(t *testing.T) {
		t.Parallel()
		// Common user mistake: writing a single object instead of a list.
		// We catch it explicitly because yaml.Unmarshal into []Repository
		// silently produces one empty entry otherwise.
		path := writeTmp(t, `repo: https://x`)
		_, err := loadCredsFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list of Repository objects")
	})

	t.Run("entry with no repo field is rejected", func(t *testing.T) {
		t.Parallel()
		path := writeTmp(t, `
- username: git
  password: x
`)
		_, err := loadCredsFile(path)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no `repo:` field")
	})

	t.Run("missing file errors clearly", func(t *testing.T) {
		t.Parallel()
		_, err := loadCredsFile(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading")
	})
}

func TestCredsStoreLookup(t *testing.T) {
	t.Parallel()
	// Uses git.SameURL under the hood, so we don't need to re-verify every
	// URL-equivalence rule — just confirm the common cases work and that
	// misses return nil (not an empty struct).
	s := &credsStore{
		entries: []argoappv1.Repository{
			{Repo: "https://github.com/org/a.git", Username: "u", Password: "p"},
			{Repo: "git@github.com:org/b.git", SSHPrivateKey: "key"},
		},
	}

	// Exact match.
	got := s.Lookup("https://github.com/org/a.git")
	require.NotNil(t, got)
	assert.Equal(t, "p", got.Password)

	// Trailing .git equivalence — SameURL normalizes.
	got = s.Lookup("https://github.com/org/a")
	require.NotNil(t, got)
	assert.Equal(t, "u", got.Username)

	// Miss returns nil so cloneSource can fall back to NopCreds.
	assert.Nil(t, s.Lookup("https://github.com/org/nope"))

	// Nil receiver is safe — happens when --creds-from is unset and we
	// still call Lookup from cloneSource.
	var nilStore *credsStore
	assert.Nil(t, nilStore.Lookup("https://anything"))
}

func TestCloneSource_UsesCredsFromStore(t *testing.T) {
	// We can't unit-test the actual auth handshake without a private repo
	// server, but we CAN prove the store is threaded through end-to-end:
	// give cloneSource a creds file that matches the repo URL, run against
	// a public file:// repo, and verify (a) the clone succeeds, (b) stderr
	// mentions the creds match. If creds were being ignored, no match log
	// would appear.
	if _, err := execLookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}

	srcRepo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := execCommand("git", args...)
		cmd.Dir = srcRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	runGit("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(srcRepo, "x.yaml"),
		[]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"), 0o644))
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")

	url := "file://" + srcRepo
	creds := &credsStore{entries: []argoappv1.Repository{
		{Repo: url, Username: "git", Password: "would-not-be-used-for-file-url"},
	}}

	// Capture stderr so we can assert on the "using creds for ..." log line.
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr })

	dir, sha, cleanup, err := cloneSource(t.Context(), url, "main", creds)
	require.NoError(t, err)
	defer cleanup()
	assert.NotEmpty(t, dir)
	assert.NotEmpty(t, sha)

	require.NoError(t, w.Close())
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	assert.Contains(t, buf.String(), "using creds for "+url,
		"expected cloneSource to log that it matched creds from the store")
}

// initFileRepo turns dir into a fresh git repo with one initial commit
// containing whatever files the caller has already written into it. Kept
// as a helper because both the multi-source test below and the existing
// clone test spin up file:// repos this way — and once you've done it
// twice, a helper is worth the four extra lines.
func initFileRepo(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		cmd := execCommand("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	runGit("init", "-q", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
}

func TestRenderApp_MultiSourceHelmWithRefValues(t *testing.T) {
	// The scenario this test locks down: an Application has two sources.
	//   sources[0]: a Helm chart at file://<chartRepo>
	//   sources[1]: ref="values" pointing at file://<valuesRepo>
	// The chart's default values.yaml has image.tag=default. The values
	// repo's prod-values.yaml overrides it to image.tag=from-ref, and the
	// chart source's helm.valueFiles list references $values/prod-values.yaml.
	//
	// The whole reason this test exists: without wiring
	// util/io.RandomizedTempPaths into GenerateManifests, the primary
	// source's $values-prefixed valueFiles would silently resolve to
	// nothing and rendering would use the chart's defaults. That would be
	// a correctness bug — the output wouldn't match what live Argo CD
	// deploys. So this test asserts on the actual template value in the
	// rendered manifest, not just "the render succeeded."
	if _, err := execLookPath("git"); err != nil {
		t.Skip("git not on PATH; skipping multi-source ref-values test")
	}
	if _, err := execLookPath("helm"); err != nil {
		// Helm is the pipeline dependency this specific test needs.
		// Existing tests exercise git-clone + plain-directory paths.
		t.Skip("helm not on PATH; skipping multi-source ref-values test")
	}

	// --- Fixture 1: the Helm chart repo. ---
	chartRepo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(chartRepo, "Chart.yaml"), []byte(`apiVersion: v2
name: demo
version: 0.1.0
`), 0o644))
	// Default that MUST be overridden — if this leaks into output, the
	// $values ref path silently didn't apply and the test should fail.
	require.NoError(t, os.WriteFile(filepath.Join(chartRepo, "values.yaml"), []byte(`
image:
  tag: default
`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(chartRepo, "templates"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chartRepo, "templates", "deploy.yaml"), []byte(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo
spec:
  replicas: 1
  selector:
    matchLabels: {app: demo}
  template:
    metadata:
      labels: {app: demo}
    spec:
      containers:
        - name: demo
          image: nginx:{{ .Values.image.tag }}
`), 0o644))
	initFileRepo(t, chartRepo)

	// --- Fixture 2: the values repo. Just one file, no chart. ---
	valuesRepo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(valuesRepo, "prod-values.yaml"), []byte(`
image:
  tag: from-ref
`), 0o644))
	initFileRepo(t, valuesRepo)

	// --- Application spec: primary=Helm chart, secondary=ref "values". ---
	// The ref name in valueFiles ("$values/...") must match the ref source's
	// spec.sources[i].ref field.
	app := &argoappv1.Application{
		Spec: argoappv1.ApplicationSpec{
			Sources: argoappv1.ApplicationSources{
				{
					RepoURL:        "file://" + chartRepo,
					Path:           ".",
					TargetRevision: "main",
					Helm: &argoappv1.ApplicationSourceHelm{
						ValueFiles: []string{"$values/prod-values.yaml"},
					},
				},
				{
					RepoURL:        "file://" + valuesRepo,
					TargetRevision: "main",
					Ref:            "values",
				},
			},
			Destination: argoappv1.ApplicationDestination{Namespace: "default"},
		},
	}
	app.Name = "multi-src-ref"

	// No --local for either source — both must be cloned by renderApp,
	// and their dirs must be registered in gitRepoPaths so
	// GenerateManifests can resolve $values/prod-values.yaml.
	manifests, err := renderApp(t.Context(), app, &renderOptions{project: "default"}, "", map[string]string{}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, manifests, "expected at least one manifest from the Helm chart")

	// The Deployment should carry the tag from the ref, not the chart
	// default. We assert on the actual image string rather than parsing
	// the whole manifest — clearer failure output when it regresses.
	var found bool
	for _, m := range manifests {
		if strings.Contains(m, `"image":"nginx:from-ref"`) || strings.Contains(m, "image: nginx:from-ref") {
			found = true
			break
		}
	}
	if !found {
		// Dump the manifests so a failure is diagnosable at a glance —
		// nothing worse than a "not found" assertion with no context.
		for i, m := range manifests {
			t.Logf("manifest[%d]: %s", i, m)
		}
		t.Fatalf("expected an image containing 'nginx:from-ref' (from the $values ref); got manifests above.\n" +
			"If you see 'nginx:default' the $values valueFile was ignored — check gitRepoPaths wiring.")
	}

	// Belt and suspenders: assert the default DIDN'T leak through. If both
	// values were somehow merged incorrectly, we'd see both strings; only
	// the ref value should win.
	for _, m := range manifests {
		assert.NotContains(t, m, "nginx:default",
			"chart default 'nginx:default' should have been overridden by the $values ref")
	}
}
