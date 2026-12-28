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
	"slices"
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
	specField     = "spec"
	statusField   = "status"
	metadataField = "metadata"

	resourceVersionField = "resourceVersion"
)

// isStatusEndpoint returns true if the request has been routed to the status subresource of a resource.
// Note: The route is used instead of the request URL because an object can be named "status".
func isStatusEndpoint(req *restful.Request) bool {
	return strings.HasSuffix(req.SelectedRoutePath(), "/{name}/status")
}

// hasStatus returns true if the kind has a status, like the kinds that have a status subresource in a real API server.
// Note: The kind must be registered in the scheme. This holds for every kind the server serves, because the create and
// update handlers also need its type; an unregistered kind returns an error instead of silently skipping the
// status handling.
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

// readOnlyFields returns the top level fields a write request cannot change, like a real API server does:
//   - the main endpoint of a kind with a status cannot change the status;
//   - the status endpoint cannot change the spec and the metadata (except for the resourceVersion, used for optimistic concurrency).
//
// It returns no fields if there is nothing to restrict, and a NotFound error if the request targets
// the status endpoint of a kind that does not have a status.
func (h *apiServerHandler) readOnlyFields(req *restful.Request, gvk schema.GroupVersionKind) ([]string, error) {
	kindHasStatus, err := hasStatus(h.manager.GetScheme(), gvk)
	if err != nil {
		return nil, err
	}

	if isStatusEndpoint(req) {
		if !kindHasStatus {
			return nil, notFoundError(fmt.Sprintf("%s does not have a status subresource", gvk.Kind))
		}
		return []string{specField, metadataField}, nil
	}
	if kindHasStatus {
		return []string{statusField}, nil
	}
	return nil, nil
}

// restoreStoredFields returns a copy of updated where the given top level fields are the ones of the stored object.
// Note: The resourceVersion of the request is kept even when the metadata is restored, so the update is still checked
// for conflicts.
func restoreStoredFields(ctx context.Context, reader inmemoryclient.Reader, scheme *runtime.Scheme, gvk schema.GroupVersionKind, updated client.Object, fields ...string) (client.Object, error) {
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
	for _, field := range fields {
		if storedValue, ok := stored.Object[field]; ok {
			updatedContent[field] = runtime.DeepCopyJSONValue(storedValue)
		} else {
			delete(updatedContent, field)
		}
	}
	if slices.Contains(fields, metadataField) {
		if err := unstructured.SetNestedField(updatedContent, updated.GetResourceVersion(), metadataField, resourceVersionField); err != nil {
			return nil, fmt.Errorf("failed to set the resourceVersion of %s %s: %w", gvk.Kind, client.ObjectKeyFromObject(updated), err)
		}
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

// removeFieldsFromPatch drops the given top level fields from a merge patch or a strategic merge patch.
// Note: This does not restrict the supported patch types, because the routes only consume merge patches and strategic
// merge patches (the patch types the cache implements); other types, e.g. JSON patches, are rejected with 415 before reaching the handler.
// Note: For the metadata only the resourceVersion is kept, so a patch can still be checked for conflicts.
func removeFieldsFromPatch(patchData []byte, fields ...string) ([]byte, error) {
	patch := map[string]any{}
	if err := json.Unmarshal(patchData, &patch); err != nil {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("failed to decode the patch: %v", err))
	}
	for _, field := range fields {
		if field != metadataField {
			delete(patch, field)
			continue
		}
		metadata, _ := patch[metadataField].(map[string]any)
		if resourceVersion, ok := metadata[resourceVersionField]; ok {
			patch[metadataField] = map[string]any{resourceVersionField: resourceVersion}
		} else {
			delete(patch, metadataField)
		}
	}

	patchData, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the patch: %w", err)
	}
	return patchData, nil
}
