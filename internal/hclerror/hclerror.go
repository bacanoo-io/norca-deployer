// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package hclerror makes errors of HCL2 that show no text of the file. The
// library puts the text beside a mistake into some of its messages, and that is
// often a password.
package hclerror

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/hashicorp/hcl/v2"
)

// details are the summaries whose details have no text of the file. A new
// version of the library can have other ones: their details are not shown until
// they are in the list. The summaries themselves have no text of the file. Only
// the ones of hcl.Body.Content and JustAttributes can have a name of it, so their
// errors have to give only the place.
var details = []string{
	"Argument or block definition required", "Extra characters after expression", "Extra characters after interpolation expression",
	"Function calls not allowed", "Invalid 'for' directive", "Invalid 'for' expression", "Invalid argument name", "Invalid attribute name",
	"Invalid block definition", "Invalid character", "Invalid character encoding", "Invalid expression", "Invalid multi-line string",
	"Invalid number literal", "Invalid single-argument block definition", "Invalid template directive", "Missing argument separator",
	"Missing attribute separator", "Missing attribute value", "Missing close bracket on index", "Missing close bracket on splat index",
	"Missing closing parenthesis", "Missing expression", "Missing false expression in conditional", "Missing function name",
	"Missing item separator", "Missing key/value separator", "Missing newline after argument", "Missing newline after block definition",
	"Missing open parenthesis", "Nested splat expression not allowed", "Unbalanced parentheses", "Unclosed configuration block",
	"Unclosed configuration body", "Unclosed template interpolation sequence", "Unexpected comma after argument", "Unterminated function call",
	"Unterminated object constructor expression", "Unterminated string literal", "Unterminated template string",
	"Unterminated tuple constructor expression", "Variables not allowed",
}

// Error is the first mistake of a file. Its reason is one of the parser or of the
// evaluation.
type Error struct{ first *hcl.Diagnostic }

// First is the first error in a file. The ones after it are often no mistakes:
// after a forgotten quote, texts and code change places in the rest of the file.
// The library has the errors of single characters before the ones of the syntax,
// so its first one can be a later one of the file.
//
// diags are the errors of parsing or evaluating one file, which all have a place.
func First(diags hcl.Diagnostics) *Error {
	return &Error{slices.MinFunc(diags, func(a, b *hcl.Diagnostic) int {
		return cmp.Compare(a.Subject.Start.Byte, b.Subject.Start.Byte)
	})}
}

// Place is where the mistake is.
func (e *Error) Place() hcl.Range { return *e.first.Subject }

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s: %s", e.first.Subject, e.first.Summary)
	if slices.Contains(details, e.first.Summary) {
		msg += "; " + e.first.Detail
	}

	return msg
}
