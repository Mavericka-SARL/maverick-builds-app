// Package testobjectstore starts the platform's own object storage for tests
// that need a real S3 server: Versity S3 Gateway, from an image built out of
// deploy/docker/versitygw — the Dockerfile the self-hosted stack runs. It
// replaced MinIO (2026-12-23), whose images could no longer be pulled and
// whose project is archived.
//
// The image is built once per test binary and kept (KeepImage), so Docker's
// build cache survives between runs: the first build takes a minute or two,
// every later one seconds. CI runs this package's own test on its own before
// the suite, so that one build never counts against another package's test
// timeout.
package testobjectstore

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	repo = "mavericks-test-versitygw"
	tag  = "local"
	port = "9000/tcp"

	// The root user of every test server: nothing outside the test reaches it.
	user     = "mavericks-test"
	password = "mavericks-test-secret"
)

var (
	buildOnce sync.Once
	buildErr  error
)

// Container is one running server, with the root user's key.
type Container struct {
	testcontainers.Container
	Username string
	Password string
}

// ConnectionString is the server's host:port, for an S3 client.
func (c *Container) ConnectionString(ctx context.Context) (string, error) {
	host, err := c.Host(ctx)
	if err != nil {
		return "", err
	}
	mapped, err := c.MappedPort(ctx, port)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, mapped.Port()), nil
}

// Run starts a server for the calling test and terminates it when the test
// ends. Every call gets a server of its own: no bucket or object is shared
// between tests.
func Run(t *testing.T) *Container {
	t.Helper()
	ctx := context.Background()

	buildOnce.Do(func() { buildErr = build(ctx) })
	if buildErr != nil {
		t.Fatalf("build the object storage test image: %v", buildErr)
	}

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        repo + ":" + tag,
			ExposedPorts: []string{port},
			Env:          map[string]string{"ROOT_ACCESS_KEY": user, "ROOT_SECRET_KEY": password},
			// The health path answers once the gateway serves S3 over its
			// files (deploy/docker/versitygw/storage.sh).
			WaitingFor: wait.ForHTTP("/health").WithPort(port),
		},
		Started: true,
	})
	// Terminated per test rather than shared: CI runs with Ryuk disabled, so
	// a container nobody terminates outlives the run.
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start the object storage: %v", err)
	}
	return &Container{Container: ctr, Username: user, Password: password}
}

// build builds the image without starting anything. The build log is kept
// only to explain a failure: a compiler error inside a Dockerfile is useless
// as "build failed".
func build(ctx context.Context) error {
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer func() { _ = provider.Close() }()

	var log bytes.Buffer
	req := &testcontainers.ContainerRequest{
		FromDockerfile: testcontainers.FromDockerfile{
			Context:        dockerfileDir(),
			Repo:           repo,
			Tag:            tag,
			KeepImage:      true,
			BuildLogWriter: &log,
		},
	}
	if _, err := provider.BuildImage(ctx, req); err != nil {
		return fmt.Errorf("%w\n%s", err, lastLines(log.String(), 30))
	}
	return nil
}

// dockerfileDir finds deploy/docker/versitygw from the repository's root, the
// nearest directory with a go.mod: a test runs in its own package's directory.
// Not from this file's path, which a build with -trimpath (CI) does not hold.
func dockerfileDir() string {
	dir, err := os.Getwd()
	for err == nil {
		if _, e := os.Stat(filepath.Join(dir, "go.mod")); e == nil || dir == filepath.Dir(dir) {
			break
		}
		dir = filepath.Dir(dir)
	}
	return filepath.Join(dir, "deploy", "docker", "versitygw")
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
