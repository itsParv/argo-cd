package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// yamlUnmarshalStrict is a thin wrapper so callers can swap strict/lax later.
func yamlUnmarshalStrict(data []byte, v any) error {
	return yaml.Unmarshal(data, v)
}

// writeManifests renders the object list to w in the requested format with a
// stable sort applied first.  The sort key is (namespace, apiVersion, kind, name)
// so that the output is deterministic across runs — required for CI-driven diffs.
func writeManifests(w io.Writer, objs []*unstructured.Unstructured, format string) error {
	sorted := make([]*unstructured.Unstructured, len(objs))
	copy(sorted, objs)
	sort.SliceStable(sorted, func(i, j int) bool {
		if a, b := sorted[i].GetNamespace(), sorted[j].GetNamespace(); a != b {
			return a < b
		}
		if a, b := sorted[i].GetAPIVersion(), sorted[j].GetAPIVersion(); a != b {
			return a < b
		}
		if a, b := sorted[i].GetKind(), sorted[j].GetKind(); a != b {
			return a < b
		}
		return sorted[i].GetName() < sorted[j].GetName()
	})

	switch format {
	case "yaml":
		for _, obj := range sorted {
			data, err := yaml.Marshal(obj.Object)
			if err != nil {
				return fmt.Errorf("marshal %s/%s: %w", obj.GetKind(), obj.GetName(), err)
			}
			if _, err := fmt.Fprintf(w, "---\n%s", data); err != nil {
				return err
			}
		}
		return nil
	case "json":
		payload := make([]map[string]any, 0, len(sorted))
		for _, obj := range sorted {
			payload = append(payload, obj.Object)
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
}

// renderAndWrite is the pipeline entry that later tasks fill in with real
// manifest generation.  The current implementation returns a friendly stub
// so the skeleton compiles and behaves in tests before Tasks 3-6 wire up
// credentials, cloning, GenerateManifests, and CMP.
func renderAndWrite(ctx context.Context, stdout, stderr io.Writer, app *v1alpha1.Application, proj *v1alpha1.AppProject, opts *renderOptions) error {
	objs, err := renderApplicationOffline(ctx, app, proj, opts, stderr)
	if err != nil {
		return err
	}
	return writeManifests(stdout, objs, opts.output)
}
