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

package machineset

import (
	"context"
	"fmt"
	"strings"

	ctrl "sigs.k8s.io/controller-runtime"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/internal/util/preflight"
	logutil "sigs.k8s.io/cluster-api/util/log"
)

// preflightFailedRequeueAfter is used to requeue the MachineSet to re-verify the preflight checks if
// the preflight checks fail.
const preflightFailedRequeueAfter = preflight.RequeueAfter

func (r *Reconciler) runPreflightChecks(ctx context.Context, cluster *clusterv1.Cluster, ms *clusterv1.MachineSet, action string) ([]string, error) {
	log := ctrl.LoggerFrom(ctx)

	preflightCheckErrStrings, err := preflight.RunChecks(ctx, r.Client, cluster, ms, r.PreflightChecks, action)
	if err != nil {
		return nil, err
	}
	if len(preflightCheckErrStrings) > 0 {
		// Note: The reasons are values of the key, so a change of the failing preflight checks is logged immediately.
		r.logRateLimiter.InfoAtMostEvery(log, logRateLimitInterval, onHoldByPreflightChecksKey(ms, action, preflightCheckErrStrings), fmt.Sprintf("%s on hold because %s. The operation will continue after the preflight check(s) pass", action, strings.Join(preflightCheckErrStrings, "; ")))
		return preflightCheckErrStrings, nil
	}
	r.logRateLimiter.Forget(onHoldByPreflightChecksKey(ms, action, nil))
	return nil, nil
}

func onHoldByPreflightChecksKey(ms *clusterv1.MachineSet, action string, preflightCheckErrStrings []string) logutil.Key {
	return logutil.NewKey(fmt.Sprintf("OnHoldByPreflightChecks %s", action), logutil.WithObjects(ms), logutil.WithValues(strings.Join(preflightCheckErrStrings, "; ")))
}
