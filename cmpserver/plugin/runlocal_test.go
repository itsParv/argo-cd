package plugin

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunLocal_EchoDeployment exercises the exported RunLocal helper with a
// simple bash-based plugin.yaml.  The fixture emits a single Deployment
// manifest via a heredoc so we can assert the split-YAML round-trips.
//
// The test is skipped when /bin/bash is not on PATH so it stays green on
// CI images without a shell (bash-less container distros).
func TestRunLocal_EchoDeployment(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available on PATH; skipping RunLocal fixture test")
	}

	fixture := filepath.Join("testdata", "runlocal-echo")
	cfg, err := ReadPluginConfig(fixture)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	manifests, err := RunLocal(ctx, cfg, fixture, nil)
	require.NoError(t, err)
	require.Len(t, manifests, 1, "expected exactly one manifest from fixture")
	assert.Contains(t, manifests[0], `"kind":"Deployment"`)
	assert.Contains(t, manifests[0], `"name":"echoed"`)
}

// TestRunLocal_NilConfig rejects a nil config with a clear error.
func TestRunLocal_NilConfig(t *testing.T) {
	_, err := RunLocal(context.Background(), nil, ".", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil plugin config")
}
