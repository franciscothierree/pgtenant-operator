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
	"slices"
	"strings"
)

// DatabasePrivileges returns the privileges granted to the role on the
// database, sorted. The implicit privileges of the database owner are not
// grants and are left out.
func (c *Conn) DatabasePrivileges(ctx context.Context, database, role string) ([]string, error) {
	const query = `
SELECT coalesce(array_agg(DISTINCT acl.privilege_type::text), '{}')
FROM pg_database AS d
CROSS JOIN LATERAL aclexplode(d.datacl) AS acl
JOIN pg_roles AS r ON r.oid = acl.grantee
WHERE d.datname = $1 AND r.rolname = $2 AND acl.grantee <> d.datdba`

	var privileges []string
	err := c.conn.QueryRow(ctx, query, database, role).Scan(&privileges)
	slices.Sort(privileges)
	return privileges, err
}

// SyncDatabasePrivileges grants what is missing and revokes what is extra so
// that the role holds exactly the desired privileges on the database. It
// returns true when it had to change something.
func (c *Conn) SyncDatabasePrivileges(ctx context.Context, database, role string, desired []string) (bool, error) {
	actual, err := c.DatabasePrivileges(ctx, database, role)
	if err != nil {
		return false, err
	}
	return c.applyPrivilegeDiff(ctx, "DATABASE "+quoteIdent(database), role, desired, actual)
}

// SchemaExists reports whether the schema exists in the connected database.
func (c *Conn) SchemaExists(ctx context.Context, schema string) (bool, error) {
	var exists bool
	err := c.conn.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", schema).Scan(&exists)
	return exists, err
}

// SchemaPrivileges returns, for every schema of the connected database on
// which the role was granted something, the sorted list of privileges.
// Schemas the role owns are left out: an owner's entry in the ACL is not a
// grant, and revoking it would lock a tenant out of a schema it created.
func (c *Conn) SchemaPrivileges(ctx context.Context, role string) (map[string][]string, error) {
	const query = `
SELECT n.nspname::text, array_agg(DISTINCT acl.privilege_type::text)
FROM pg_namespace AS n
CROSS JOIN LATERAL aclexplode(n.nspacl) AS acl
JOIN pg_roles AS r ON r.oid = acl.grantee
WHERE r.rolname = $1 AND acl.grantee <> n.nspowner
GROUP BY n.nspname`

	rows, err := c.conn.Query(ctx, query, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := map[string][]string{}
	for rows.Next() {
		var (
			schema     string
			privileges []string
		)
		if err := rows.Scan(&schema, &privileges); err != nil {
			return nil, err
		}
		slices.Sort(privileges)
		result[schema] = privileges
	}
	return result, rows.Err()
}

// SyncSchemaPrivileges makes the role hold exactly the desired privileges on
// the schemas of the connected database: desired maps a schema name to its
// privileges, and grants on any other schema are revoked. It returns true
// when it had to change something.
func (c *Conn) SyncSchemaPrivileges(ctx context.Context, role string, desired map[string][]string) (bool, error) {
	actual, err := c.SchemaPrivileges(ctx, role)
	if err != nil {
		return false, err
	}

	schemas := make([]string, 0, len(desired)+len(actual))
	for schema := range desired {
		schemas = append(schemas, schema)
	}
	for schema := range actual {
		if _, wanted := desired[schema]; !wanted {
			schemas = append(schemas, schema)
		}
	}
	slices.Sort(schemas)

	changed := false
	for _, schema := range schemas {
		did, err := c.applyPrivilegeDiff(ctx, "SCHEMA "+quoteIdent(schema), role, desired[schema], actual[schema])
		if err != nil {
			return changed, err
		}
		changed = changed || did
	}
	return changed, nil
}

func (c *Conn) applyPrivilegeDiff(ctx context.Context, object, role string, desired, actual []string) (bool, error) {
	grant, revoke := diffPrivileges(desired, actual)
	if len(grant) > 0 {
		stmt := "GRANT " + strings.Join(grant, ", ") + " ON " + object + " TO " + quoteIdent(role)
		if _, err := c.conn.Exec(ctx, stmt); err != nil {
			return false, err
		}
	}
	if len(revoke) > 0 {
		stmt := "REVOKE " + strings.Join(revoke, ", ") + " ON " + object + " FROM " + quoteIdent(role)
		if _, err := c.conn.Exec(ctx, stmt); err != nil {
			return false, err
		}
	}
	return len(grant)+len(revoke) > 0, nil
}

// diffPrivileges returns what must be granted and what must be revoked to go
// from actual to desired.
func diffPrivileges(desired, actual []string) (grant, revoke []string) {
	for _, privilege := range desired {
		if !slices.Contains(actual, privilege) {
			grant = append(grant, privilege)
		}
	}
	for _, privilege := range actual {
		if !slices.Contains(desired, privilege) {
			revoke = append(revoke, privilege)
		}
	}
	return grant, revoke
}
