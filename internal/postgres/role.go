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
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrRoleOwnsObjects is returned by DropRole when the role still owns objects
// or holds privileges somewhere.
var ErrRoleOwnsObjects = errors.New("role still owns objects or holds privileges")

// RoleState is what pg_roles and pg_auth_members say about one role.
type RoleState struct {
	Exists bool
	Login  bool
	// Elevated lists the attributes a tenant role must never have and that
	// are currently set, as ALTER ROLE keywords (SUPERUSER, CREATEDB, ...).
	Elevated []string
	// Restricted is true when a connection limit or an expiry date was set.
	Restricted bool
	// MemberOf lists the roles this role is a direct member of.
	MemberOf []string
	// SessionRole is the role sessions switch to at login (ALTER ROLE ... SET
	// role), or "" when none is configured.
	SessionRole string
}

// RoleSpec is the desired shape of a role.
type RoleSpec struct {
	Name  string
	Login bool
	// MemberOf, when set, is the group role this role must belong to and
	// switch to at login.
	MemberOf string
}

// RoleState reads the role from the catalogs.
func (c *Conn) RoleState(ctx context.Context, name string) (RoleState, error) {
	const query = `
SELECT r.rolcanlogin, r.rolsuper, r.rolcreatedb, r.rolcreaterole, r.rolreplication, r.rolbypassrls,
       r.rolconnlimit <> -1 OR (r.rolvaliduntil IS NOT NULL AND r.rolvaliduntil <> 'infinity'),
       coalesce((SELECT array_agg(g.rolname::text)
                 FROM pg_auth_members AS m JOIN pg_roles AS g ON g.oid = m.roleid
                 WHERE m.member = r.oid), '{}'),
       coalesce(r.rolconfig, '{}')
FROM pg_roles AS r
WHERE r.rolname = $1`

	var (
		state                                           RoleState
		super, createDB, createRole, replication, bypass bool
		config                                          []string
	)
	err := c.conn.QueryRow(ctx, query, name).Scan(&state.Login, &super, &createDB, &createRole,
		&replication, &bypass, &state.Restricted, &state.MemberOf, &config)
	if errors.Is(err, pgx.ErrNoRows) {
		return RoleState{}, nil
	}
	if err != nil {
		return RoleState{}, err
	}
	state.Exists = true
	for keyword, set := range map[string]bool{
		"SUPERUSER": super, "CREATEDB": createDB, "CREATEROLE": createRole,
		"REPLICATION": replication, "BYPASSRLS": bypass,
	} {
		if set {
			state.Elevated = append(state.Elevated, keyword)
		}
	}
	slices.Sort(state.Elevated)
	for _, setting := range config {
		if value, ok := strings.CutPrefix(setting, "role="); ok {
			state.SessionRole = value
		}
	}
	return state, nil
}

// Matches reports whether the observed role already has the desired shape.
func (s RoleState) Matches(spec RoleSpec) bool {
	if !s.Exists || s.Login != spec.Login || len(s.Elevated) > 0 || s.Restricted {
		return false
	}
	if spec.MemberOf == "" {
		return true
	}
	return slices.Contains(s.MemberOf, spec.MemberOf) && s.SessionRole == spec.MemberOf
}

// EnsureRole creates the role or alters whatever differs from spec. It reads
// the state first and returns true when it had to change something.
func (c *Conn) EnsureRole(ctx context.Context, spec RoleSpec) (changed bool, err error) {
	state, err := c.RoleState(ctx, spec.Name)
	if err != nil {
		return false, err
	}
	if state.Matches(spec) {
		return false, nil
	}

	name := quoteIdent(spec.Name)
	if !state.Exists {
		if _, err := c.conn.Exec(ctx, "CREATE ROLE "+name+" WITH "+loginKeyword(spec.Login)); err != nil &&
			!hasCode(err, codeDuplicateObject) {
			return false, err
		}
	} else if state.Login != spec.Login || len(state.Elevated) > 0 || state.Restricted {
		attrs := []string{loginKeyword(spec.Login)}
		for _, keyword := range state.Elevated {
			attrs = append(attrs, "NO"+keyword)
		}
		if state.Restricted {
			attrs = append(attrs, "CONNECTION LIMIT -1", "VALID UNTIL 'infinity'")
		}
		if _, err := c.conn.Exec(ctx, "ALTER ROLE "+name+" WITH "+strings.Join(attrs, " ")); err != nil {
			return false, err
		}
	}

	if spec.MemberOf != "" {
		group := quoteIdent(spec.MemberOf)
		if !slices.Contains(state.MemberOf, spec.MemberOf) {
			if _, err := c.conn.Exec(ctx, "GRANT "+group+" TO "+name); err != nil {
				return false, err
			}
		}
		if state.SessionRole != spec.MemberOf {
			// Sessions act as the group role, so every object a tenant creates
			// belongs to the group and stays reachable from both login roles.
			if _, err := c.conn.Exec(ctx, "ALTER ROLE "+name+" SET role TO "+quoteLiteral(spec.MemberOf)); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// SetPassword stores a SCRAM-SHA-256 verifier for the role. The clear-text
// password never reaches the server, so it cannot end up in its logs.
func (c *Conn) SetPassword(ctx context.Context, role, password string) error {
	verifier, err := scramVerifier(password)
	if err != nil {
		return err
	}
	_, err = c.conn.Exec(ctx, "ALTER ROLE "+quoteIdent(role)+" WITH PASSWORD '"+verifier+"'")
	return err
}

// DisableLogin makes the role unusable for new sessions: no login, no
// password. Sessions that are already open keep running.
func (c *Conn) DisableLogin(ctx context.Context, role string) error {
	_, err := c.conn.Exec(ctx, "ALTER ROLE "+quoteIdent(role)+" WITH NOLOGIN PASSWORD NULL")
	return err
}

// ActiveSessions counts the sessions opened by any of the given roles.
func (c *Conn) ActiveSessions(ctx context.Context, roles ...string) (int, error) {
	var count int
	err := c.conn.QueryRow(ctx,
		"SELECT count(*) FROM pg_stat_activity WHERE usename = ANY($1)", roles).Scan(&count)
	return count, err
}

// DropRole drops the role if it exists. A role that still owns objects is
// left alone and ErrRoleOwnsObjects is returned: the operator never destroys
// tenant data as a side effect of removing a role.
func (c *Conn) DropRole(ctx context.Context, name string) error {
	_, err := c.conn.Exec(ctx, "DROP ROLE IF EXISTS "+quoteIdent(name))
	if hasCode(err, codeDependentObjects) {
		return ErrRoleOwnsObjects
	}
	return err
}

func loginKeyword(login bool) string {
	if login {
		return "LOGIN"
	}
	return "NOLOGIN"
}
