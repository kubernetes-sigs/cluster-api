/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/emicklei/go-restful/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inmemoryclient "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/runtime/client"
)

const (
	specField   = "spec"
	statusField = "status"
)

// isStatusEndpoint returns true if the request has been routed to the status subresource of a resource.
// Note: The route is used instead of the request URL because an object can be named "status".
func isStatusEndpoint(req *restful.Request) bool {
	return strings.HasSuffix(req.SelectedRoutePath(), "/{name}/status")
}

// hasStatus returns true if the kind has a status, like the kinds that have a status subresource in a real API server.
func hasStatus(scheme *runtime.Scheme, gvk schema.GroupVersionKind) (bool, error) {
	obj, err := scheme.New(gvk)
	if err != nil {
		return false, fmt.Errorf("failed to get the type of %s: %w", gvk, err)
	}

	t := reflect.TypeOf(obj)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false, nil
	}
	f, ok := t.FieldByName("Status")
	return ok && strings.Split(f.Tag.Get("json"), ",")[0] == statusField, nil
}

// readOnlyField returns the top level field a write request cannot change, like a real API server does:
//   - the main endpoint of a kind with a status cannot change the status;
//   - the status endpoint cannot change the spec.
//
// It returns an empty string if there is nothing to restrict, and a NotFound error if the request targets
// the status endpoint of a kind that does not have a status.
func (h *apiServerHandler) readOnlyField(req *restful.Request, gvk schema.GroupVersionKind) (string, error) {
	kindHasStatus, err := hasStatus(h.manager.GetScheme(), gvk)
	if err != nil {
		return "", err
	}

	if isStatusEndpoint(req) {
		if !kindHasStatus {
			return "", notFoundError(fmt.Sprintf("%s does not have a status subresource", gvk.Kind))
		}
		return specField, nil
	}
	if kindHasStatus {
		return statusField, nil
	}
	return "", nil
}

// restoreStoredField returns a copy of updated where the given top level field is the one of the stored object.
func restoreStoredField(ctx context.Context, reader inmemoryclient.Reader, scheme *runtime.Scheme, gvk schema.GroupVersionKind, updated client.Object, field string) (client.Object, error) {
	stored := &unstructured.Unstructured{}
	stored.SetAPIVersion(gvk.GroupVersion().String())
	stored.SetKind(gvk.Kind)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(updated), stored); err != nil {
		return nil, err
	}

	updatedContent, err := runtime.DefaultUnstructuredConverter.ToUnstructured(updated)
	if err != nil {
		return nil, fmt.Errorf("failed to convert %s %s to unstructured: %w", gvk.Kind, client.ObjectKeyFromObject(updated), err)
	}
	if storedValue, ok := stored.Object[field]; ok {
		updatedContent[field] = runtime.DeepCopyJSONValue(storedValue)
	} else {
		delete(updatedContent, field)
	}

	restored, err := scheme.New(gvk)
	if err != nil {
		return nil, fmt.Errorf("failed to get the type of %s: %w", gvk, err)
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(updatedContent, restored); err != nil {
		return nil, fmt.Errorf("failed to convert unstructured to %s %s: %w", gvk.Kind, client.ObjectKeyFromObject(updated), err)
	}
	return restored.(client.Object), nil
}

// removeFieldFromPatch drops the given top level field from a merge patch or a strategic merge patch.
func removeFieldFromPatch(patchData []byte, field string) ([]byte, error) {
	patch := map[string]any{}
	if err := json.Unmarshal(patchData, &patch); err != nil {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("failed to decode the patch: %v", err))
	}
	delete(patch, field)

	patchData, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the patch: %w", err)
	}
	return patchData, nil
}
