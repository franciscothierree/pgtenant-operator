/*
Copyright 2026.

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
package postgres

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestGeneratePassword(t *testing.T) {
	alphanumeric := regexp.MustCompile(`^[A-Za-z0-9]{32}$`)
	seen := map[string]bool{}
	for range 100 {
		password, err := GeneratePassword()
		if err != nil {
			t.Fatal(err)
		}
		if !alphanumeric.MatchString(password) {
			t.Fatalf("password %q is not 32 alphanumeric characters", password)
		}
		if seen[password] {
			t.Fatalf("password %q generated twice", password)
		}
		seen[password] = true
	}
}

func TestScramVerifier(t *testing.T) {
	salt := []byte("0123456789abcdef")
	first, err := scramVerifierWithSalt("correct horse", salt)
	if err != nil {
		t.Fatal(err)
	}

	// SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>
	parts := regexp.MustCompile(`^SCRAM-SHA-256\$4096:([^$]+)\$([^:]+):(.+)$`).FindStringSubmatch(first)
	if parts == nil {
		t.Fatalf("verifier %q does not have the PostgreSQL format", first)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(parts[1]); string(decoded) != string(salt) {
		t.Errorf("salt not preserved: %q", decoded)
	}
	for _, key := range parts[2:] {
		if decoded, err := base64.StdEncoding.DecodeString(key); err != nil || len(decoded) != 32 {
			t.Errorf("key %q is not 32 base64-encoded bytes", key)
		}
	}
	if strings.Contains(first, "correct horse") {
		t.Error("verifier contains the clear-text password")
	}

	again, _ := scramVerifierWithSalt("correct horse", salt)
	if again != first {
		t.Error("same password and salt must give the same verifier")
	}
	other, _ := scramVerifierWithSalt("another password", salt)
	if other == first {
		t.Error("different passwords must give different verifiers")
	}
	random1, _ := scramVerifier("correct horse")
	random2, _ := scramVerifier("correct horse")
	if random1 == random2 {
		t.Error("each verifier must use a fresh salt")
	}
}

func TestDiffPrivileges(t *testing.T) {
	tests := []struct {
		name            string
		desired, actual []string
		grant, revoke   []string
	}{
		{name: "in sync", desired: []string{"CONNECT"}, actual: []string{"CONNECT"}},
		{name: "nothing granted yet", desired: []string{"CONNECT", "CREATE"}, grant: []string{"CONNECT", "CREATE"}},
		{name: "extra privilege", desired: []string{"CONNECT"}, actual: []string{"CONNECT", "TEMPORARY"},
			revoke: []string{"TEMPORARY"}},
		{name: "both directions", desired: []string{"USAGE"}, actual: []string{"CREATE"},
			grant: []string{"USAGE"}, revoke: []string{"CREATE"}},
		{name: "revoke everything", actual: []string{"CONNECT"}, revoke: []string{"CONNECT"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grant, revoke := diffPrivileges(tt.desired, tt.actual)
			if !slices.Equal(grant, tt.grant) || !slices.Equal(revoke, tt.revoke) {
				t.Errorf("got grant=%v revoke=%v, want grant=%v revoke=%v", grant, revoke, tt.grant, tt.revoke)
			}
		})
	}
}

func TestIsTLSFailure(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		want bool
	}{
		"no error":                {},
		"server without TLS":      {err: errors.New("failed to connect: server refused TLS connection"), want: true},
		"certificate not trusted": {err: &tls.CertificateVerificationError{Err: errors.New("unknown authority")}, want: true},
		"not a TLS record":        {err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, want: true},
		"connection refused":      {err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := IsTLSFailure(tt.err); got != tt.want {
				t.Errorf("IsTLSFailure() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRoleStateMatches(t *testing.T) {
	login := RoleSpec{Name: "app_a", Login: true, MemberOf: "app"}
	good := RoleState{Exists: true, Login: true, MemberOf: []string{"app"}, SessionRole: "app"}

	tests := []struct {
		name   string
		mutate func(*RoleState)
		want   bool
	}{
		{name: "as desired", mutate: func(*RoleState) {}, want: true},
		{name: "missing", mutate: func(s *RoleState) { s.Exists = false }},
		{name: "login revoked", mutate: func(s *RoleState) { s.Login = false }},
		{name: "superuser", mutate: func(s *RoleState) { s.Elevated = []string{"SUPERUSER"} }},
		{name: "expiry set", mutate: func(s *RoleState) { s.Restricted = true }},
		{name: "not a member", mutate: func(s *RoleState) { s.MemberOf = nil }},
		{name: "member of another role too", mutate: func(s *RoleState) { s.MemberOf = []string{"app", "pg_read_all_data"} }},
		{name: "does not switch to the group", mutate: func(s *RoleState) { s.SessionRole = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := good
			tt.mutate(&state)
			if got := state.Matches(login); got != tt.want {
				t.Errorf("Matches() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestErrorClassification(t *testing.T) {
	pgError := func(code string) error { return &pgconn.PgError{Code: code} }
	tests := []struct {
		name                                      string
		err                                       error
		unreachable, wrongPassword, loginRejected bool
	}{
		{name: "no error"},
		{name: "connection refused", err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, unreachable: true},
		{name: "server starting up", err: pgError("57P03"), unreachable: true},
		{name: "too many connections", err: pgError("53300"), unreachable: true},
		{name: "connection exception class", err: pgError("08006"), unreachable: true},
		{name: "server without TLS", err: errors.New("failed to connect: server refused TLS connection")},
		{name: "certificate not trusted", err: &tls.CertificateVerificationError{Err: errors.New("unknown authority")}},
		{name: "reconciliation cancelled", err: context.Canceled},
		{name: "wrong password", err: pgError("28P01"), wrongPassword: true},
		{name: "no pg_hba.conf entry", err: pgError("28000"), loginRejected: true},
		{name: "database does not exist", err: pgError("3D000")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsUnreachable(tt.err); got != tt.unreachable {
				t.Errorf("IsUnreachable() = %v, want %v", got, tt.unreachable)
			}
			if got := IsWrongPassword(tt.err); got != tt.wrongPassword {
				t.Errorf("IsWrongPassword() = %v, want %v", got, tt.wrongPassword)
			}
			if got := IsLoginRejected(tt.err); got != tt.loginRejected {
				t.Errorf("IsLoginRejected() = %v, want %v", got, tt.loginRejected)
			}
		})
	}
}

func TestQuoting(t *testing.T) {
	if got := quoteIdent(`we"ird`); got != `"we""ird"` {
		t.Errorf("quoteIdent = %s", got)
	}
	if got := quoteLiteral(`it's`); got != `'it''s'` {
		t.Errorf("quoteLiteral = %s", got)
	}
}
