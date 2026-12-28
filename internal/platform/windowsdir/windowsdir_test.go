// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package windowsdir

import "testing"

// The spaces that PowerShell does not need go, and nothing in a text changes.
func TestShorten(t *testing.T) {
	for in, want := range map[string]string{
		"function a($x, $y) {\n  $z = if ($x) { 1 } else { 2 }\n}":     "function a($x,$y){$z=if($x){1}else{2}}",
		`$a = "x = $y; z { }" + 'it''s = , { ' ; b $a (c 1)`:           `$a="x = $y; z { }"+'it''s = , { ';b $a (c 1)`,
		"if (-not ($a -band (b $c)) -and ($d -eq (e $f))) { g (h 1) }": "if(-not($a -band(b $c)) -and($d -eq(e $f))){g (h 1)}",
		"if (1) {\n  $a += 1\n  b\n} else {\n  c\n}\nd":                "if(1){$a+=1\nb}else{c}\nd",
		"items $d | % { $_ } | ? { $_ -ne 1 }":                         "items $d|%{$_}|?{$_ -ne 1}",
	} {
		if got := shorten(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
