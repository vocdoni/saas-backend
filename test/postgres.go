package test

import (
	"context"
	"fmt"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// PostgresImage is the Postgres image the test vocone indexes into, pinned by digest like
// MongoImage. The sequencer develops and tests against Postgres 17.
const PostgresImage = "postgres:17.12@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"

// StartPostgresContainer starts an empty Postgres and returns it with a DSN for it.
// The caller is responsible for terminating the container.
func StartPostgresContainer(ctx context.Context) (testcontainers.Container, string, error) {
	const user, password, dbName = "vocone", "vocone", "vocone"
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        PostgresImage,
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER":     user,
				"POSTGRES_PASSWORD": password,
				"POSTGRES_DB":       dbName,
			},
			// over TCP: the init-time server listens on the unix socket only, so this waits
			// for the final server
			WaitingFor: wait.ForAll(
				wait.ForListeningPort("5432/tcp"),
				wait.ForExec([]string{"pg_isready", "-h", "127.0.0.1", "-U", user, "-d", dbName}),
			),
		},
		Started: true,
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to start postgres container: %w", err)
	}
	host, err := c.Host(ctx)
	if err != nil {
		return c, "", fmt.Errorf("could not get postgres host: %w", err)
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return c, "", fmt.Errorf("could not get postgres port: %w", err)
	}
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", user, password, host, port.Port(), dbName)
	return c, dsn, nil
}
