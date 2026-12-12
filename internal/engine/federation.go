// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// federationBindingRules are the rules of the ACL policy of the region's
// configuration binding: it reads the configuration package of the
// federation and writes what the package configures in the region.
const federationBindingRules = `federation {
  policy = "read"
}

namespace "*" {
  policy = "write"
}

node_pool "*" {
  policy = "write"
}

operator {
  policy = "write"
}

quota {
  policy = "write"
}
`

// federationBindingLabel names the secret of the binding's token in the
// output and in errors.
const federationBindingLabel = "secret " + config.SystemNamespace + "/" + config.FederationTokenSecret

// applyFederationBinding makes, in the regional mode, what the region's
// configuration binding needs: the ACL policy federation-binding, a token
// named federation-binding and the secret norca-system/gitops/federation/token
// that holds the token in its item token. The secret is below the secrets of
// the Binding federation, whose tokens.default names it.
//
// The token is a management token. The binding applies the package as a
// release, and the release writes the namespaces and the ACL policies,
// roles, auth methods and binding rules only with a management token; the
// policy is made all the same and states what the binding is for.
//
// The token is made once: while the secret holds a token the cluster
// accepts, nothing is made or written. A stored token the cluster refuses
// (deleted, or the cluster was set up anew) is replaced by a new one, and
// the secret is overwritten with it. The token is never printed or put into
// an error.
func (r *Runner) applyFederationBinding(first *target, token string) error {
	if !r.plan.FederationMode() {
		return nil
	}
	if token == "" {
		fmt.Printf("    [WARN] No management token: the ACL policy, the token and the %s of the configuration binding are not made\n",
			federationBindingLabel)
		return nil
	}
	cli := first.cli(r, token)
	if err := r.applyFederationBindingPolicy(cli); err != nil {
		return err
	}

	stored, err := readFederationBindingToken(cli)
	if err != nil {
		return err
	}
	if stored != "" {
		accepted, err := r.tokenAccepted(first, stored)
		if err != nil {
			return fmt.Errorf("the token in the %s: %w", federationBindingLabel, err)
		}
		if accepted {
			fmt.Printf("    Configuration binding token in the %s accepted (kept)\n", federationBindingLabel)
			return nil
		}
		fmt.Printf("    The cluster does not accept the configuration binding token in the %s: a new one replaces it\n",
			federationBindingLabel)
	}

	secret, accessor, err := createFederationBindingToken(cli)
	if err != nil {
		return err
	}
	if err := writeFederationBindingToken(cli, secret); err != nil {
		// A token no secret holds would never be used again: delete it.
		status, out, derr := cli.api("DELETE", "/v1/acl/token/"+url.PathEscape(accessor), nil)
		if derr != nil || status != 200 {
			return errors.Join(err, apiError("delete the token just made (accessor "+accessor+")", status, out, derr))
		}
		return err
	}
	fmt.Printf("    [OK] Configuration binding token (a management token) stored in the %s\n", federationBindingLabel)
	return nil
}

// applyFederationBindingPolicy writes the policy federation-binding when it
// changed since the last apply.
func (r *Runner) applyFederationBindingPolicy(cli *remoteCLI) error {
	name := config.FederationBindingName
	body := map[string]any{
		"Name":        name,
		"Description": "The configuration binding of the federation (made by norca-deployer)",
		"Rules":       federationBindingRules,
	}
	d := digest(body)
	prev, save := r.regionMarker("acl-policies", name)
	if prev == d {
		fmt.Printf("    ACL policy %s unchanged (skipped)\n", name)
		return nil
	}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("ACL policy %s: %w", name, err)
	}
	if status, out, err := cli.api("POST", "/v1/acl/policy/"+url.PathEscape(name), data); err != nil || status != 200 {
		return apiError("ACL policy "+name, status, out, err)
	}
	save(d)
	fmt.Printf("    [OK] ACL policy %s applied\n", name)
	return nil
}

// federationBindingSecretPath is the API path of the secret of the binding's
// token.
func federationBindingSecretPath() string {
	return "/v1/secret/" + config.FederationTokenSecret + "?" + url.Values{"namespace": {config.SystemNamespace}}.Encode()
}

// readFederationBindingToken returns the token the secret of the binding
// holds; "" when there is no secret or it has no token.
func readFederationBindingToken(cli *remoteCLI) (string, error) {
	status, out, err := cli.api("GET", federationBindingSecretPath(), nil)
	switch {
	case err != nil:
		return "", fmt.Errorf("read the %s: %w", federationBindingLabel, err)
	case status == 404:
		return "", nil
	case status != 200:
		return "", apiError("read the "+federationBindingLabel, status, out, nil)
	}
	var secret struct{ Items map[string]string }
	if err := json.Unmarshal([]byte(out), &secret); err != nil {
		// The answer holds the token: it is not quoted.
		return "", fmt.Errorf("read the %s: the answer is no secret", federationBindingLabel)
	}
	return strings.TrimSpace(secret.Items[config.SecretTokenItem]), nil
}

// createFederationBindingToken makes the management token federation-binding
// and returns its secret and accessor IDs.
func createFederationBindingToken(cli *remoteCLI) (secret, accessor string, err error) {
	data, err := json.Marshal(map[string]string{"Name": config.FederationBindingName, "Type": "management"})
	if err != nil {
		return "", "", fmt.Errorf("the token %s: %w", config.FederationBindingName, err)
	}
	status, out, err := cli.api("POST", "/v1/acl/token", data)
	if err != nil || status != 200 {
		return "", "", apiError("make the token "+config.FederationBindingName, status, out, err)
	}
	var token struct{ AccessorID, SecretID string }
	if err := json.Unmarshal([]byte(out), &token); err != nil || token.SecretID == "" || token.AccessorID == "" {
		// The answer may hold the token: it is not quoted.
		return "", "", fmt.Errorf("make the token %s: the answer has no secret and accessor ID", config.FederationBindingName)
	}
	return token.SecretID, token.AccessorID, nil
}

// writeFederationBindingToken writes token into the item token of the secret
// of the binding, over what it holds.
func writeFederationBindingToken(cli *remoteCLI, token string) error {
	data, err := json.Marshal(map[string]any{"Items": map[string]string{config.SecretTokenItem: token}})
	if err != nil {
		return fmt.Errorf("write the %s: %w", federationBindingLabel, err)
	}
	status, out, err := cli.api("PUT", federationBindingSecretPath(), data)
	// An answer or an error that echoes the request must not show the
	// token.
	out, err = redactToken(token, out, err)
	if err != nil || status != 200 {
		return apiError("write the "+federationBindingLabel, status, out, err)
	}
	return nil
}
