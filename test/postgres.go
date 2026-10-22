package test

import (
	"context"
	"fmt"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// PostgresImage is the Postgres image a test chain stores its state in, pinned by digest like
// MongoImage. voconed runs on Postgres only.
const PostgresImage = "postgres:17@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"

// StartPostgresContainer starts a Postgres server and returns it with the DSN of its database.
// The caller is responsible for terminating the container.
func StartPostgresContainer(ctx context.Context) (*testcontainers.DockerContainer, string, error) {
	c, err := testcontainers.Run(ctx, PostgresImage,
		testcontainers.WithEnv(map[string]string{
			"POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test", "POSTGRES_DB": "voconed",
		}),
		testcontainers.WithExposedPorts("5432/tcp"),
		// the entrypoint restarts the server after initdb, so the first ready line is not the last
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		)),
	)
	if err != nil {
		if c != nil {
			_ = c.Terminate(ctx)
		}
		return nil, "", fmt.Errorf("failed to start postgres container: %w", err)
	}
	hostPort, err := c.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		_ = c.Terminate(ctx)
		return nil, "", fmt.Errorf("failed to get postgres endpoint: %w", err)
	}
	return c, fmt.Sprintf("postgres://test:test@%s/voconed?sslmode=disable", hostPort), nil
}
