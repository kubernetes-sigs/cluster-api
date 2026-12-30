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

package container

import (
	"net/url"
	"slices"
	"strings"

	pkgerrors "github.com/pkg/errors"
)

// ValidateURL ensures that rawURL is an absolute URL with a host and one of the allowedSchemes
// (e.g. https://example.com:6443). It does not try to reach the URL.
func ValidateURL(rawURL string, allowedSchemes ...string) error {
	if rawURL == "" {
		return pkgerrors.New("must not be empty")
	}
	// Note: net/url rejects surrounding whitespace too, but with a message that doesn't point at it
	// (e.g. "invalid control character in URL" for a trailing newline), so check it up front.
	if strings.TrimSpace(rawURL) != rawURL {
		return pkgerrors.New("must not have leading or trailing whitespace")
	}

	u, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return pkgerrors.Wrap(err, "must be a valid URL")
	}
	// Note: Hostname strips the port, so this also rejects a URL that only has a port (e.g. https://:6443).
	if u.Hostname() == "" {
		return pkgerrors.New("must have a host")
	}
	if !slices.Contains(allowedSchemes, u.Scheme) {
		return pkgerrors.Errorf("scheme must be one of [%s]", strings.Join(allowedSchemes, ", "))
	}

	return nil
}
