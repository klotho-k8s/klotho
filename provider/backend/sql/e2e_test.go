package sql

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
)

// The end-to-end test drives the real pgx client against a throwaway
// PostgreSQL started in podman. Unlike the gcs/s3 e2e tests, this one boots and
// tears down its own container (and named volume), so it needs only podman on
// PATH. It runs only when KLOTHO_E2E_POSTGRES=1, so a plain "go test ./..."
// needs no database and no container runtime:
//
//	KLOTHO_E2E_POSTGRES=1 go test ./provider/backend/sql/ -run E2E -v
//
// The container and volume are uniquely named per run and removed on exit
// (even on failure) via t.Cleanup. The host port is chosen by podman (-P
// publishes the image's exposed 5432 to a random free host port) so concurrent
// runs never collide.
const (
	e2eGate  = "KLOTHO_E2E_POSTGRES"
	e2eImage = "postgres:17-alpine"
	e2eUser  = "klotho"
	e2ePass  = "klotho"
	e2eDBNam = "klotho"
)

// e2eSealer seals a reservation to deterministic opaque bytes.
type e2eSealer struct{}

func (e2eSealer) Seal(s *cluster.State) ([]byte, error) {
	return []byte("reservation:" + s.Spec.Name), nil
}

func TestE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e test starts a container; skipped in -short")
	}
	if os.Getenv(e2eGate) != "1" {
		t.Skipf("set %s=1 to run the podman PostgreSQL end-to-end test", e2eGate)
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skipf("podman not on PATH: %v", err)
	}

	suffix := randSuffix(t)
	container := "klotho-sqltest-" + suffix
	volume := "klotho-sqltest-" + suffix + "-data"

	// Start the container. t.Cleanup tears it (and the volume) down whatever
	// happens next.
	port := startPostgres(t, container, volume)
	// podman on this host forwards the published port to "localhost" (it may
	// bind IPv6/WSL rather than 127.0.0.1), so dial by name.
	dsn := fmt.Sprintf("postgres://%s:%s@localhost:%s/%s?sslmode=disable", e2eUser, e2ePass, port, e2eDBNam)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	waitReady(ctx, t, dsn)

	s, err := New(ctx, Config{DSN: dsn, Schema: "klotho", Table: "state"}, e2eSealer{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	name := "e2e-demo"

	// Reserve is atomic even under concurrency: launch many racing reservations
	// of the same name and exactly one must win.
	const racers = 16
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := s.Reserve(ctx, name)
			if err != nil {
				t.Errorf("concurrent Reserve: %v", err)
				return
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent Reserve winners = %d; want exactly 1", got)
	}

	// A later Reserve of a taken name still loses, without error.
	if ok, err := s.Reserve(ctx, name); err != nil || ok {
		t.Fatalf("second Reserve = %v, %v; want false, nil", ok, err)
	}

	// Save then Load round-trips the opaque record.
	record := []byte("AGE-ENCRYPTED-OPAQUE\x00\x01\x02")
	if err := s.Save(ctx, name, record); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load(ctx, name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !bytes.Equal(got, record) {
		t.Fatalf("Load = %q, want %q", got, record)
	}

	// Concurrent Saves serialise on the row lock; the last committed writer
	// wins and the row is never corrupted. The final value must be one of the
	// writers' records.
	const writers = 8
	var sg sync.WaitGroup
	for i := 0; i < writers; i++ {
		sg.Add(1)
		go func(n int) {
			defer sg.Done()
			if err := s.Save(ctx, name, []byte(fmt.Sprintf("writer-%d", n))); err != nil {
				t.Errorf("concurrent Save: %v", err)
			}
		}(i)
	}
	sg.Wait()
	final, err := s.Load(ctx, name)
	if err != nil {
		t.Fatalf("Load after concurrent Save: %v", err)
	}
	if !strings.HasPrefix(string(final), "writer-") {
		t.Fatalf("final record = %q; want one of the writers' values", final)
	}

	// List includes the cluster.
	names, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, n := range names {
		if n == name {
			found = true
		}
	}
	if !found {
		t.Fatalf("List = %v, want it to contain %q", names, name)
	}

	// Delete is idempotent in reporting: the second Delete and a Load both
	// report not found.
	if err := s.Delete(ctx, name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := s.Delete(ctx, name); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("second Delete = %v; want ErrNotFound", err)
	}
	if _, err := s.Load(ctx, name); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Load after Delete = %v; want ErrNotFound", err)
	}
}

// startPostgres runs the container with a kernel-chosen host port and registers
// teardown. It returns the mapped host port.
func startPostgres(t *testing.T, container, volume string) string {
	t.Helper()
	t.Cleanup(func() {
		// Graceful stop so PostgreSQL shuts down cleanly rather than doing crash
		// recovery, then remove the container and the named volume.
		run(t, "stop", "-t", "60", container)
		run(t, "rm", "-f", container)
		run(t, "volume", "rm", volume)
	})

	out, err := exec.Command("podman", "run", "-d",
		"--name", container,
		"-v", volume+":/var/lib/postgresql/data",
		"-e", "POSTGRES_USER="+e2eUser,
		"-e", "POSTGRES_PASSWORD="+e2ePass,
		"-e", "POSTGRES_DB="+e2eDBNam,
		"-P",
		e2eImage,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("podman run: %v\n%s", err, out)
	}

	// podman port prints e.g. "0.0.0.0:49153" (and maybe an IPv6 line).
	portOut, err := exec.Command("podman", "port", container, "5432/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("podman port: %v\n%s", err, portOut)
	}
	first := strings.SplitN(strings.TrimSpace(string(portOut)), "\n", 2)[0]
	i := strings.LastIndex(first, ":")
	if i < 0 {
		t.Fatalf("podman port output %q has no host:port", first)
	}
	return strings.TrimSpace(first[i+1:])
}

// waitReady blocks until the database accepts a connection or ctx is done.
func waitReady(ctx context.Context, t *testing.T, dsn string) {
	t.Helper()
	deadline := time.Now().Add(75 * time.Second)
	for {
		pool, err := pgxpool.New(ctx, dsn)
		if err == nil {
			pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			perr := pool.Ping(pingCtx)
			cancel()
			pool.Close()
			if perr == nil {
				return
			}
			err = perr
		}
		if time.Now().After(deadline) {
			t.Fatalf("postgres never became ready: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context done waiting for postgres: %v", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func run(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("podman", args...).CombinedOutput(); err != nil {
		t.Logf("podman %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func randSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}
