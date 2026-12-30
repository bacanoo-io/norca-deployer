// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestLogin_ShowsNothing(t *testing.T) {
	l := Login{AccessKey: "FindMe1", SecretKey: "FindMe2", SessionToken: "FindMe3"}
	for _, v := range []any{l, &l, Profile{"a", l}, []Login{l}, map[string]Login{"x": l}} {
		if s := fmt.Sprintf("%v %+v %#v %s", v, v, v, v); strings.Contains(s, "FindMe") {
			t.Errorf("%T: %s", v, s)
		}
	}
	if got := l.Values(); len(got) != 3 {
		t.Errorf("%d values", len(got))
	}
}

func TestLogin_Check(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    Login
		want string
	}{
		{"good", Login{AccessKey: "a", SecretKey: "s#`;x"}, ""},
		{"a part in brackets", Login{AccessKey: "a", SecretKey: "FindMe%(x)y"}, ""},
		{"no access key", Login{SecretKey: "FindMe"}, "the access key is empty"},
		{"no secret key", Login{AccessKey: "FindMe"}, "the secret key is empty"},
		{"a line", Login{AccessKey: "a", SecretKey: "FindMe\nx"}, "the secret key has a line break"},
		{"a control character", Login{AccessKey: "a", SecretKey: "s", SessionToken: "FindMe\x01"}, "the session token has a control character"},
		{"a space", Login{AccessKey: "FindMe ", SecretKey: "s"}, "the access key begins or ends with a space"},
		{"an expansion", Login{AccessKey: "a", SecretKey: "FindMe%(x)s"}, "the secret key has a %(...)s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.l.Check()
			if tc.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) || strings.Contains(err.Error(), "FindMe") {
				t.Errorf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestCredentialsFile(t *testing.T) {
	profiles := []Profile{
		{"minio", Login{AccessKey: "AKIA1", SecretKey: "ab/c+d="}},
		{"minio.b", Login{AccessKey: "x", SecretKey: "a#b;c`d", SessionToken: "tok"}},
	}
	got := CredentialsFile(profiles)
	const want = "# The logins of the backup stores, written by norca-deployer\n" +
		"\n[minio]\naws_access_key_id = AKIA1\naws_secret_access_key = ab/c+d=\naws_session_token = \n" +
		"\n[minio.b]\naws_access_key_id = x\naws_secret_access_key = `a#b;c`d`\naws_session_token = tok\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	for _, p := range profiles {
		if l, err := ReadProfile(got, p.Name); err != nil || l != p.Login {
			t.Errorf("%s comes back as another login: %v", p.Name, err)
		}
	}
}

func TestProfileNames(t *testing.T) {
	const file = "# x\n[ a ]\nk = [no]\n[profile b.c]\r\n[a]\n[open\n[]\n"
	if got, want := ProfileNames([]byte(file)), []string{"a", "b.c", ""}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestReadProfile(t *testing.T) {
	const file = "\ufeff# a comment\r\n[default]\r\naws_access_key_id=A\r\nAWS_SECRET_ACCESS_KEY = S=1 \r\n" +
		"[ profile two ]\nregion = eu\ns3 =\n  max_concurrent_requests = 5\naws_access_key_id = \"B\"\n; no\naws_secret_access_key = 'T'\naws_session_token = `K`\n" +
		"[half]\naws_access_key_id = FindMe\n" +
		"[comment]\naws_access_key_id = C\naws_secret_access_key = FindMe #x\n" +
		"[long]\naws_access_key_id = C\naws_secret_access_key = FindMe\\\n" +
		"[process]\ncredential_process = /bin/FindMe\n" +
		"[two]\naws_access_key_id = B2\n" +
		"[three]\naws_access_key_id = C\naws_secret_access_key = \"\"\"FindMe\"\"\"\n" +
		"[inner]\naws_access_key_id = C\naws_secret_access_key = 'Find'Me'\n" +
		"[other]\naws_access_key_id = \"it's\"\naws_secret_access_key = `a`b\"`\n"
	for _, tc := range []struct {
		profile string
		want    Login
		err     string
	}{
		{"", Login{AccessKey: "A", SecretKey: "S=1"}, ""},
		{"default", Login{AccessKey: "A", SecretKey: "S=1"}, ""},
		{"two", Login{AccessKey: "B2", SecretKey: "T", SessionToken: "K"}, ""},
		{"half", Login{}, "the secret key is empty"},
		{"comment", Login{}, "line 17: aws_secret_access_key has a sign"},
		{"long", Login{}, "line 20: aws_secret_access_key has a sign"},
		{"three", Login{}, "line 27: aws_secret_access_key has the quotes around it in the value too"},
		{"inner", Login{}, "line 30: aws_secret_access_key has the quotes around it in the value too"},
		{"other", Login{AccessKey: "it's", SecretKey: "a`b\""}, ""},
		{"process", Login{}, "credential_process, which works only on the machine"},
		{"none", Login{}, ErrNoProfile.Error()},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			got, err := ReadProfile([]byte(file), tc.profile)
			if tc.err == "" && err != nil || got != tc.want {
				t.Errorf("another login, %v", err)
			}
			if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), "FindMe")) {
				t.Errorf("got %v, want %s", err, tc.err)
			}
		})
	}
	if _, err := ReadProfile([]byte("[a"), "a"); err == nil {
		t.Error("a name without an end is taken")
	}
	if _, err := ReadProfile(nil, "a"); !errors.Is(err, ErrNoProfile) {
		t.Errorf("an empty file: %v", err)
	}
}
