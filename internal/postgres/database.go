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
)

// ErrDatabaseInUse is returned by DropDatabase when sessions are still
// connected to the database.
var ErrDatabaseInUse = errors.New("database has active connections")

// DatabaseState is what the catalogs say about one database.
type DatabaseState struct {
	Exists bool
	// PublicConnect is true when the PUBLIC pseudo-role may connect, which is
	// the PostgreSQL default and defeats tenant isolation.
	PublicConnect bool
	// ActiveConnections counts the sessions connected to the database.
	ActiveConnections int
}

// DatabaseState reads pg_database and pg_stat_activity.
func (c *Conn) DatabaseState(ctx context.Context, name string) (DatabaseState, error) {
	const query = `
SELECT EXISTS (
         SELECT 1
         FROM aclexplode(coalesce(d.datacl, acldefault('d', d.datdba))) AS acl
         WHERE acl.grantee = 0 AND acl.privilege_type = 'CONNECT'),
       (SELECT count(*) FROM pg_stat_activity AS a WHERE a.datname = d.datname)
FROM pg_database AS d
WHERE d.datname = $1`

	state := DatabaseState{}
	rows, err := c.conn.Query(ctx, query, name)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	if rows.Next() {
		state.Exists = true
		if err := rows.Scan(&state.PublicConnect, &state.ActiveConnections); err != nil {
			return state, err
		}
	}
	return state, rows.Err()
}

// CreateDatabase creates the database. It succeeds if the database already
// exists, so a retry after a crash is harmless.
func (c *Conn) CreateDatabase(ctx context.Context, name string) error {
	_, err := c.conn.Exec(ctx, "CREATE DATABASE "+quoteIdent(name))
	if hasCode(err, codeDuplicateDatabase) {
		return nil
	}
	return err
}

// RevokePublicConnect removes the default right of every role to connect.
func (c *Conn) RevokePublicConnect(ctx context.Context, name string) error {
	_, err := c.conn.Exec(ctx, "REVOKE CONNECT ON DATABASE "+quoteIdent(name)+" FROM PUBLIC")
	return err
}

// DropDatabase drops the database. It never forces sessions out: if any is
// connected, PostgreSQL refuses and ErrDatabaseInUse is returned.
func (c *Conn) DropDatabase(ctx context.Context, name string) error {
	_, err := c.conn.Exec(ctx, "DROP DATABASE IF EXISTS "+quoteIdent(name))
	if hasCode(err, codeObjectInUse) {
		return ErrDatabaseInUse
	}
	return err
}
