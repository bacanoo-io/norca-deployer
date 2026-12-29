// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package sshtest

import (
	"testing"

	"golang.org/x/crypto/ssh"
)

// A client that is logged in finds its session counted. The server and the
// client run at the same time, so one login shows little.
func TestServer_CountsASessionBeforeTheClientHasIt(t *testing.T) {
	key := NewKey(t)
	for name, tt := range map[string]struct {
		opts Options
		auth ssh.AuthMethod
	}{
		"password": {Options{Password: "secret"}, ssh.Password("secret")},
		"key":      {Options{Key: key.PublicKey()}, ssh.PublicKeys(key)},
	} {
		t.Run(name, func(t *testing.T) {
			s := Start(t, tt.opts)
			for want := range int32(100) {
				c, err := ssh.Dial("tcp", s.Addr(), &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{tt.auth},
					HostKeyCallback: ssh.FixedHostKey(s.HostKey())})
				if err != nil {
					t.Fatal(err)
				}
				n := s.Sessions.Load()
				_ = c.Close()
				if n != want+1 {
					t.Fatalf("%d sessions, want %d", n, want+1)
				}
			}
			if _, err := ssh.Dial("tcp", s.Addr(), &ssh.ClientConfig{User: "root", Auth: []ssh.AuthMethod{ssh.Password("wrong")},
				HostKeyCallback: ssh.FixedHostKey(s.HostKey())}); err == nil {
				t.Fatal("a wrong password was taken")
			}
			if n := s.Sessions.Load(); n != 100 {
				t.Errorf("%d sessions after a refused login, want 100", n)
			}
		})
	}
}
