package commands

import (
	"context"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// renderApplicationOffline is the top-level rendering pipeline for
// `argocd app render`.  It is composed in later tasks:
//
//	Task 3 wires the credentials resolver (renderCredsProvider).
//	Task 4 wires the pre-clone + refSources helper.
//	Task 5 fills this function with GenerateManifests invocation.
//	Task 6 layers optional CMP plugin execution on top.
//
// For the Task 2 skeleton it is intentionally a stub that returns an empty
// slice so the command wires end-to-end without generating anything.
func renderApplicationOffline(_ context.Context, _ *v1alpha1.Application, _ *v1alpha1.AppProject, _ *renderOptions, _ io.Writer) ([]*unstructured.Unstructured, error) {
	return nil, nil
}
