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
	"testing"

	. "github.com/onsi/gomega"
)

func TestValidateURL(t *testing.T) {
	tests := []struct {
		name           string
		rawURL         string
		allowedSchemes []string
		wantErr        bool
	}{
		{
			name:           "https URL with host and port",
			rawURL:         "https://example.com:6443",
			allowedSchemes: []string{"https"},
		},
		{
			name:           "https URL with IP address",
			rawURL:         "https://192.168.0.1:2379",
			allowedSchemes: []string{"http", "https"},
		},
		{
			name:           "https URL without port",
			rawURL:         "https://example.com",
			allowedSchemes: []string{"https"},
		},
		{
			name:           "URL with path",
			rawURL:         "https://example.com:6443/some/path",
			allowedSchemes: []string{"https"},
		},
		{
			name:           "socks5 URL",
			rawURL:         "socks5://example.com:1080",
			allowedSchemes: []string{"http", "https", "socks5"},
		},
		{
			name:           "empty",
			rawURL:         "",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "trailing newline",
			rawURL:         "https://example.com:6443\n",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "leading whitespace",
			rawURL:         " https://example.com:6443",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "trailing whitespace",
			rawURL:         "https://example.com:6443 ",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "whitespace in the middle",
			rawURL:         "https://exa mple.com:6443",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "scheme not allowed",
			rawURL:         "http://example.com:6443",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "no scheme",
			rawURL:         "example.com:6443",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "no host",
			rawURL:         "https://",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "port but no host",
			rawURL:         "https://:6443",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
		{
			name:           "path only",
			rawURL:         "/some/path",
			allowedSchemes: []string{"https"},
			wantErr:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := ValidateURL(tt.rawURL, tt.allowedSchemes...)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
		})
	}
}
