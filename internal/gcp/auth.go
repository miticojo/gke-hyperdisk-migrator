// SPDX-License-Identifier: Apache-2.0
package gcp

import (
	"os"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// clientOptions returns extra client options. When MIGRATOR_ACCESS_TOKEN is set
// it authenticates with that OAuth2 access token instead of Application Default
// Credentials. This lets the tool run under an explicitly provided identity
// (e.g. `gcloud auth print-access-token`) without reconfiguring ADC — useful in
// CI and for e2e where the ambient ADC principal differs from the operator.
func clientOptions() []option.ClientOption {
	if tok := os.Getenv("MIGRATOR_ACCESS_TOKEN"); tok != "" {
		ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tok})
		return []option.ClientOption{option.WithTokenSource(ts)}
	}
	return nil
}
