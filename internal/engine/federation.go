// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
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

// The configuration binding of the region: the Binding object federation of
// norca-system, of the operator norca-gitops.
const (
	federationBindingObjectGroup = "gitops.norca.io"
	federationBindingObjectKind  = "Binding"
	federationBindingObjectLabel = "Binding " + config.SystemNamespace + "/" + config.FederationBinding

	// maxBindingWriteAttempts bounds the writes of the Binding that lose the
	// check-and-set to another writer, each after a fresh read.
	maxBindingWriteAttempts = 5
)

// writesFederationBinding reports whether apply writes the configuration
// binding: in the regional mode, when the plan gives trusted keys.
func (r *Runner) writesFederationBinding() bool {
	return r.plan.FederationMode() && len(r.plan.Federation.TrustedKeys) > 0
}

// deployFederationBinding writes the configuration binding of the region
// (applyFederationBindingObject) with the management token. A plan that
// gives no trusted keys writes none; what it does about a Binding the
// region has is checkFederationBindingLeft.
func (r *Runner) deployFederationBinding(first *target, token string) error {
	if !r.writesFederationBinding() {
		return nil
	}
	if token == "" {
		fmt.Printf("    [WARN] No management token: the configuration binding (%s) is not written\n", federationBindingObjectLabel)
		return nil
	}
	return r.applyFederationBindingObject(first.cli(r, token))
}

// checkFederationBindingLeft is the step of a plan of the regional mode that
// gives no trusted keys, the first one after the ACL bootstrap: it reads the
// Binding federation of norca-system and reacts to one with a federation
// block as federation.binding_without_keys says. Such a plan writes no
// Binding, so the object stays as it is and the region goes on applying the
// packages signed by its keys, which the plan does not name (keys taken out
// of the plan stay trusted there).
//
// warn (the default) prints a warning and the apply goes on: the Binding may
// be one a person wrote. refuse is an error, before the steps on the running
// cluster (the nodes are set up by then). Both say the ways out: name the
// keys in the plan, or remove the object; the keys are not quoted. A region without the object, or whose
// object of that name has no federation block, passes without a line.
//
// A Binding that cannot be read is not checked: without a management token
// the step warns in both modes; a read that fails is a warning under warn
// and an error under refuse, which does not pass what it could not see.
func (r *Runner) checkFederationBindingLeft(first *target, token string) error {
	if !r.plan.FederationMode() || r.writesFederationBinding() {
		return nil
	}
	refuse := r.plan.FederationBindingWithoutKeys() == config.BindingWithoutKeysRefuse
	if token == "" {
		fmt.Printf("    [WARN] No management token: whether the region has a configuration binding (%s), whose keys the plan does not name, is not checked\n",
			federationBindingObjectLabel)
		return nil
	}
	obj, _, err := readFederationBindingObject(first.cli(r, token))
	if err != nil {
		if refuse {
			return err
		}
		fmt.Printf("    [WARN] Whether the region has a configuration binding (%s), whose keys the plan does not name, is not checked: %v\n",
			federationBindingObjectLabel, err)
		return nil
	}
	if obj == nil {
		return nil
	}
	spec, _ := obj["Spec"].(map[string]any)
	fed, ok := spec["federation"].(map[string]any)
	if !ok {
		return nil
	}
	keys, _ := fed["trusted_keys"].([]any)
	plural := "s"
	if len(keys) == 1 {
		plural = ""
	}
	found := fmt.Sprintf("the region has the %s, which trusts %d key%s, but the plan gives no federation.trusted_keys: apply leaves the object as it is, "+
		"and the region keeps applying the packages signed by keys the plan does not name. To have the plan own the keys, name the key files in "+
		"federation.trusted_keys (apply then writes them into the object); to stop the region applying the configuration package, remove the object: %s",
		federationBindingObjectLabel, len(keys), plural, config.FederationBindingDeleteCommand)
	if refuse {
		return fmt.Errorf("%s (federation.binding_without_keys is %s: the apply stops before its steps on the running cluster)", found, config.BindingWithoutKeysRefuse)
	}
	fmt.Printf("    [WARN] %s%s. To make this an error, set federation.binding_without_keys = \"%s\"\n",
		strings.ToUpper(found[:1]), found[1:], config.BindingWithoutKeysRefuse)
	return nil
}

// applyFederationBindingObject writes the configuration binding of the
// region, the Binding federation of norca-system, when the plan gives
// trusted keys (otherwise it does nothing): its federation.trusted_keys are
// the keys of the files of federation.trusted_keys, its policy.mode is
// federation.apply_mode, its policy.prune is true (a package that drops a
// module removes its release), its tokens.default is the secret apply stores
// the binding's token in, and federation.adopt is set to true when the plan's
// adopt is true. These keys alone are the plan's: the rest of the object
// (the requests sync_request and prune_guarded_request, the other keys of
// the spec, the labels) is kept as it is, and so is adopt when the plan's is
// false, so that a person may set it on the object. A Binding whose keys
// already are the plan's is not written.
//
// The write is a check-and-set on the object as read (a new one must not
// exist yet). A write that loses it reads the object again and is made
// again, up to maxBindingWriteAttempts writes; when every one loses, it is
// an error.
func (r *Runner) applyFederationBindingObject(cli *remoteCLI) error {
	if !r.writesFederationBinding() {
		return nil
	}
	keys, err := r.plan.FederationTrustedKeys()
	if err != nil {
		return err
	}
	for range maxBindingWriteAttempts {
		obj, index, err := readFederationBindingObject(cli)
		if err != nil {
			return err
		}
		created := obj == nil
		if created {
			obj = map[string]any{
				"Group":     federationBindingObjectGroup,
				"Kind":      federationBindingObjectKind,
				"Namespace": config.SystemNamespace,
				"Name":      config.FederationBinding,
			}
		}
		spec, _ := obj["Spec"].(map[string]any)
		if spec == nil {
			spec = map[string]any{}
		}
		changed, err := r.setFederationBindingSpec(spec, keys)
		if err != nil {
			return err
		}
		if !created && !changed {
			fmt.Printf("    Configuration binding (%s) unchanged (skipped)\n", federationBindingObjectLabel)
			return nil
		}
		obj["Spec"] = spec
		data, err := json.Marshal(obj)
		if err != nil {
			return fmt.Errorf("the %s: %w", federationBindingObjectLabel, err)
		}
		q := url.Values{"namespace": {config.SystemNamespace}, "cas": {strconv.FormatUint(index, 10)}}
		status, out, err := cli.api("PUT", federationBindingObjectPath()+"?"+q.Encode(), data)
		switch {
		case err != nil:
			return apiError("write the "+federationBindingObjectLabel, status, out, err)
		case status == 200:
			fmt.Printf("    [OK] Configuration binding (%s) written\n", federationBindingObjectLabel)
			return nil
		case status == 409:
			// Another writer changed it since the read: read it again.
			continue
		case status == 404:
			return apiError("write the "+federationBindingObjectLabel+" (the kind "+federationBindingObjectGroup+"/"+federationBindingObjectKind+
				" is registered by the module norca/norca-gitops: install it with a release of the plan's rigger stack)", status, out, nil)
		default:
			return apiError("write the "+federationBindingObjectLabel, status, out, nil)
		}
	}
	return fmt.Errorf("write the %s: another writer changed it each of the %d times apply wrote it; run apply again",
		federationBindingObjectLabel, maxBindingWriteAttempts)
}

// setFederationBindingSpec sets the keys of the plan in spec, the spec of
// the Binding as read, and reports whether that changed it. A spec with a
// source other than federation is an error: the operator takes one source. A
// source key whose value is null names no source.
func (r *Runner) setFederationBindingSpec(spec map[string]any, keys []string) (bool, error) {
	for _, source := range []string{"repository", "published", "workbook"} {
		if spec[source] != nil {
			return false, fmt.Errorf("the %s has the source %s: the configuration binding takes only the federation source; remove %s from the object, or the object, and apply again",
				federationBindingObjectLabel, source, source)
		}
	}
	before, err := json.Marshal(spec)
	if err != nil {
		return false, fmt.Errorf("the %s: %w", federationBindingObjectLabel, err)
	}

	fed := specBlock(spec, "federation")
	fed["trusted_keys"] = keys
	if r.plan.Federation.Adopt {
		fed["adopt"] = true
	}
	policy := specBlock(spec, "policy")
	policy["mode"] = r.plan.FederationApplyMode()
	// A package that drops a module removes its release; the deletions
	// that stop work stay held until --prune-guarded.
	policy["prune"] = true
	specBlock(spec, "tokens")["default"] = config.FederationTokenSecret

	after, err := json.Marshal(spec)
	if err != nil {
		return false, fmt.Errorf("the %s: %w", federationBindingObjectLabel, err)
	}
	return string(before) != string(after), nil
}

// specBlock returns the block key of spec, put there empty when spec has
// none (or a value that is no block).
func specBlock(spec map[string]any, key string) map[string]any {
	block, ok := spec[key].(map[string]any)
	if !ok {
		block = map[string]any{}
		spec[key] = block
	}
	return block
}

// federationBindingObjectPath is the API path of the configuration
// binding, without the query.
func federationBindingObjectPath() string {
	return "/v1/object/" + federationBindingObjectGroup + "/" + federationBindingObjectKind + "/" + config.FederationBinding
}

// readFederationBindingObject reads the configuration binding as the API
// answers it, its numbers kept as they were written, and its modify index;
// nil when there is none. An object without a numeric ModifyIndex is an
// error: the check-and-set of the write needs it.
func readFederationBindingObject(cli *remoteCLI) (map[string]any, uint64, error) {
	q := url.Values{"namespace": {config.SystemNamespace}}
	status, out, err := cli.api("GET", federationBindingObjectPath()+"?"+q.Encode(), nil)
	switch {
	case err != nil:
		return nil, 0, apiError("read the "+federationBindingObjectLabel, status, out, err)
	case status == 404:
		return nil, 0, nil
	case status != 200:
		return nil, 0, apiError("read the "+federationBindingObjectLabel, status, out, nil)
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, 0, fmt.Errorf("read the %s: the answer is no object: %s", federationBindingObjectLabel, strings.TrimSpace(out))
	}
	n, ok := obj["ModifyIndex"].(json.Number)
	if !ok {
		return nil, 0, fmt.Errorf("read the %s: the answer has no numeric ModifyIndex", federationBindingObjectLabel)
	}
	index, err := strconv.ParseUint(n.String(), 10, 64)
	if err != nil {
		return nil, 0, fmt.Errorf("read the %s: ModifyIndex %s: %w", federationBindingObjectLabel, n, err)
	}
	return obj, index, nil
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
