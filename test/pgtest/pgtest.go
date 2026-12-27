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
// Package pgtest starts a real PostgreSQL server in a container for the
// integration tests, and offers a TCP proxy that can cut the connection to
// it on demand.
package pgtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultImage = "postgres:18-alpine"
	// ImageEnv overrides the PostgreSQL image used by the tests.
	ImageEnv = "PGTENANT_TEST_POSTGRES_IMAGE"

	// containerLabel marks the containers started by this package, so that
	// one left behind by an interrupted run can be removed by the next.
	containerLabel = "pgtenant-operator-test=postgres"

	adminUser    = "postgres"
	startTimeout = 90 * time.Second
)

// Server is a running PostgreSQL container.
type Server struct {
	Host     string
	Port     int32
	User     string
	Password string

	containerID string
}

// Start runs a PostgreSQL container with a random admin password, published
// on a random local port, and waits until it accepts connections.
func Start(ctx context.Context) (*Server, error) {
	image := os.Getenv(ImageEnv)
	if image == "" {
		image = defaultImage
	}
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	server := &Server{Host: "127.0.0.1", User: adminUser, Password: hex.EncodeToString(secret)}

	removeLeftovers(ctx)
	out, err := docker(ctx, "run", "--detach", "--rm", "--label", containerLabel,
		"--env", "POSTGRES_PASSWORD="+server.Password,
		"--publish", "127.0.0.1::5432",
		image)
	if err != nil {
		return nil, fmt.Errorf("starting %s: %w", image, err)
	}
	server.containerID = out

	out, err = docker(ctx, "port", server.containerID, "5432/tcp")
	if err != nil {
		server.Stop()
		return nil, err
	}
	hostPort, _, _ := strings.Cut(out, "\n")
	port, err := strconv.ParseInt(hostPort[strings.LastIndex(hostPort, ":")+1:], 10, 32)
	if err != nil {
		server.Stop()
		return nil, fmt.Errorf("parsing published port %q: %w", out, err)
	}
	server.Port = int32(port)

	if err := server.waitReady(ctx); err != nil {
		server.Stop()
		return nil, err
	}
	return server, nil
}

// Stop removes the container.
func (s *Server) Stop() {
	_, _ = docker(context.Background(), "rm", "--force", "--volumes", s.containerID)
}

// ConnString builds a connection string to the server for any user.
func (s *Server) ConnString(user, password, database string) string {
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable&connect_timeout=5",
		user, password, s.Host, s.Port, database)
}

// Connect opens an admin connection to the given database.
func (s *Server) Connect(ctx context.Context, database string) (*pgx.Conn, error) {
	return pgx.Connect(ctx, s.ConnString(s.User, s.Password, database))
}

// removeLeftovers deletes containers of a previous run that was killed before
// it could clean up (a test timeout, Ctrl-C).
func removeLeftovers(ctx context.Context) {
	ids, err := docker(ctx, "ps", "--all", "--quiet", "--filter", "label="+containerLabel)
	if err != nil || ids == "" {
		return
	}
	_, _ = docker(ctx, append([]string{"rm", "--force", "--volumes"}, strings.Fields(ids)...)...)
}

func (s *Server) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	for {
		conn, err := s.Connect(ctx, "postgres")
		if err == nil {
			err = conn.Ping(ctx)
			_ = conn.Close(ctx)
			if err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("PostgreSQL not ready after %s: %w", startTimeout, err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func docker(ctx context.Context, args ...string) (string, error) {
	// Only stdout is the answer: when the image is not present yet, "docker
	// run" writes the pull progress to stderr, and mixing it in would corrupt
	// the container ID.
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
