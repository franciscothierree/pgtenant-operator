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
// Package postgres is the only place that speaks SQL. It reads the real state
// of databases, roles and grants from the PostgreSQL catalogs and applies the
// statements that move it towards the desired state.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	connectTimeout  = 5 * time.Second
	applicationName = "pgtenant-operator"
)

// SQLSTATE codes the operator reacts to.
const (
	codeInvalidAuthorization = "28000"
	codeInvalidPassword      = "28P01"
	codeDuplicateDatabase    = "42P04"
	codeDuplicateObject      = "42710"
	codeObjectInUse          = "55006"
	codeDependentObjects     = "2BP01"
	codeCannotConnectNow     = "57P03"
	codeTooManyConnections   = "53300"
)

// Config holds what is needed to open a connection to a server.
type Config struct {
	Host     string
	Port     int32
	User     string
	Password string
	SSLMode  string
}

// Conn is a single connection to one database of a server.
type Conn struct {
	conn *pgx.Conn
}

// Connect opens a connection to the given database. The caller must Close it.
func Connect(ctx context.Context, cfg Config, database string) (*Conn, error) {
	dsn := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.User, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
		Path:   "/" + database,
		RawQuery: url.Values{
			"sslmode":          {cfg.SSLMode},
			"application_name": {applicationName},
		}.Encode(),
	}
	pgxCfg, err := pgx.ParseConfig(dsn.String())
	if err != nil {
		// The parse error may quote the connection string: do not wrap it.
		return nil, fmt.Errorf("invalid connection settings for %s:%d", cfg.Host, cfg.Port)
	}
	pgxCfg.ConnectTimeout = connectTimeout

	conn, err := pgx.ConnectConfig(ctx, pgxCfg)
	if err != nil {
		return nil, err
	}
	return &Conn{conn: conn}, nil
}

// Close releases the connection. It is safe to call on a nil Conn.
func (c *Conn) Close(ctx context.Context) {
	if c == nil {
		return
	}
	_ = c.conn.Close(ctx)
}

// Ping checks that the connection is alive.
func (c *Conn) Ping(ctx context.Context) error {
	return c.conn.Ping(ctx)
}

// ServerVersion returns the server_version setting, for example "18.1".
func (c *Conn) ServerVersion(ctx context.Context) (string, error) {
	var version string
	err := c.conn.QueryRow(ctx, "SELECT current_setting('server_version')").Scan(&version)
	return version, err
}

// CheckLogin reports whether the given credentials authenticate against the
// database. A rejected login returns (false, nil); any other failure is an
// error.
func CheckLogin(ctx context.Context, cfg Config, database string) (bool, error) {
	conn, err := Connect(ctx, cfg, database)
	if err != nil {
		if IsAuthFailure(err) {
			return false, nil
		}
		return false, err
	}
	conn.Close(ctx)
	return true, nil
}

// IsAuthFailure reports whether the server refused the credentials.
func IsAuthFailure(err error) bool {
	return hasCode(err, codeInvalidPassword, codeInvalidAuthorization)
}

// IsUnreachable reports whether err means the server could not be reached or
// is not accepting connections, as opposed to refusing a statement.
func IsUnreachable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == codeCannotConnectNow || pgErr.Code == codeTooManyConnections ||
			pgErr.Code[:2] == "08"
	}
	// Anything that is not an answer from the server is a transport failure:
	// refused connection, DNS error, timeout, connection reset.
	return true
}

func hasCode(err error, codes ...string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	for _, code := range codes {
		if pgErr.Code == code {
			return true
		}
	}
	return false
}

func quoteIdent(name string) string {
	return pgx.Identifier{name}.Sanitize()
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
