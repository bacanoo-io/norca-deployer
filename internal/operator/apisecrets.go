// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"

	"github.com/bacanoo-io/norca/norca/api"
)

// APISecrets is the SecretReader of the operator: it reads the secrets of the
// built-in secret store with the Norca API (the operator job's identity,
// whose ACL policy grants read-secret below gitops/ only). Each read is
// audited by the servers.
type APISecrets struct {
	Client *api.Client
}

var _ SecretReader = (*APISecrets)(nil)

// ReadSecret reads the items of the current version of the secret path of
// namespace. The error names the path, never a value.
func (s *APISecrets) ReadSecret(ctx context.Context, namespace, path string) (map[string]string, error) {
	q := (&api.QueryOptions{Namespace: namespace}).WithContext(ctx)

	value, _, err := s.Client.Secrets().Read(path, 0, q)
	switch {
	case err != nil:
		return nil, fmt.Errorf("reading the secret %s of the namespace %s: %w", path, namespace, err)
	case value == nil:
		return nil, fmt.Errorf("reading the secret %s of the namespace %s: the answer has no value", path, namespace)
	}

	return value.Items, nil
}
