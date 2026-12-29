// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package values

import (
	"encoding/json"
	"fmt"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/bacanoo-io/norca-deployer/internal/hclerror"
)

// ParseVars reads a values file (*.vars.hcl): attributes of plain values,
// as JSON gives them. An expression that needs a variable or a function is
// refused: a values file holds values.
func ParseVars(data []byte, where string) (map[string]any, error) {
	f, diags := hclsyntax.ParseConfig(data, where, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, hclerror.First(diags)
	}

	attrs, diags := f.Body.JustAttributes()
	if diags.HasErrors() {
		return nil, fmt.Errorf("%s: a block in a values file, which has only attributes with plain values", hclerror.First(diags).Place())
	}

	out := make(map[string]any, len(attrs))

	for name, a := range attrs {
		v, diags := a.Expr.Value(nil)
		if diags.HasErrors() {
			return nil, fmt.Errorf("%s: %s is not a plain value: %w", where, name, hclerror.First(diags))
		}

		raw, err := ctyjson.Marshal(v, v.Type())
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", where, name, err)
		}

		var x any
		if err := json.Unmarshal(raw, &x); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", where, name, err)
		}

		out[name] = x
	}

	return out, nil
}
