/*
Copyright 2023 The Kubernetes Authors.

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

package cache

import (
	"fmt"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (c *cache) beforeCreate(_ string, obj client.Object, resourceVersion *uint64) {
	now := time.Now().UTC()
	obj.SetCreationTimestamp(metav1.Time{Time: now})
	// Note: Like a real API server, always generate the UID, ignoring the one sent by the client.
	obj.SetUID(uuid.NewUUID())
	*resourceVersion++
	obj.SetResourceVersion(fmt.Sprintf("%d", *resourceVersion))
	obj.SetGeneration(1)
}

func (c *cache) afterCreate(resourceGroup string, obj client.Object) {
	c.informCreate(resourceGroup, obj)
}

func (c *cache) beforeUpdate(_ string, oldObj, newObj client.Object, resourceVersion *uint64) {
	newObj.SetCreationTimestamp(oldObj.GetCreationTimestamp())
	newObj.SetResourceVersion(oldObj.GetResourceVersion())
	newObj.SetGeneration(oldObj.GetGeneration())
	// Note: The UID is immutable and must be restored before comparing, otherwise an update from a client
	// that doesn't send it would always look like a change.
	newObj.SetUID(oldObj.GetUID())
	if !oldObj.GetDeletionTimestamp().IsZero() {
		newObj.SetDeletionTimestamp(oldObj.GetDeletionTimestamp())
	}
	if !reflect.DeepEqual(newObj, oldObj) {
		*resourceVersion++
		newObj.SetResourceVersion(fmt.Sprintf("%d", *resourceVersion))
		if generationChanges(oldObj, newObj) {
			newObj.SetGeneration(oldObj.GetGeneration() + 1)
		}
	}
}

// generationChanges returns true if an update must increment the generation. Like in a real API server, this happens when
// the spec changes or when the object starts being deleted, but not when only the metadata or the status change.
func generationChanges(oldObj, newObj client.Object) bool {
	if oldObj.GetDeletionTimestamp().IsZero() && !newObj.GetDeletionTimestamp().IsZero() {
		return true
	}

	oldSpec, oldHasSpec, oldErr := specOf(oldObj)
	newSpec, newHasSpec, newErr := specOf(newObj)
	if oldErr != nil || newErr != nil {
		// Note: If the spec cannot be compared, incrementing the generation is the safe choice because
		// consumers use it to detect changes.
		return true
	}
	return oldHasSpec != newHasSpec || !reflect.DeepEqual(oldSpec, newSpec)
}

// specOf returns the spec of an object in its unstructured form, so that typed and unstructured objects can be compared.
// Note: A tracked object is typed or unstructured depending on the last write, so both forms are compared through
// their unstructured representation.
func specOf(obj client.Object) (any, bool, error) {
	content, ok := obj.(runtime.Unstructured)
	if ok {
		spec, hasSpec := content.UnstructuredContent()["spec"]
		return spec, hasSpec, nil
	}

	unstructuredContent, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, false, err
	}
	spec, hasSpec := unstructuredContent["spec"]
	return spec, hasSpec, nil
}

func (c *cache) afterUpdate(resourceGroup string, oldObj, newObj client.Object) {
	if oldObj.GetDeletionTimestamp().IsZero() && !newObj.GetDeletionTimestamp().IsZero() {
		c.informDelete(resourceGroup, newObj)
		return
	}
	if !reflect.DeepEqual(newObj, oldObj) {
		c.informUpdate(resourceGroup, oldObj, newObj)
	}
}

func (c *cache) beforeDelete(_ string, _ client.Object) error {
	return nil
}

func (c *cache) afterDelete(_ string, _ client.Object) {
}
