//go:build integration

package integration

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/store"
	sql "github.com/seriouscoder43/webshot/sql"
	"go.opentelemetry.io/otel/trace/noop"
)

var postgresDSN string

var suiteFixtures []func(context.Context, string) (func(), error)

func mustLink(t *testing.T, raw string) link.Link {
	t.Helper()
	l, err := link.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestMain(m *testing.M) {
	flag.Parse()
	code := func() int {
		if err := link.Init(config.Defaults().URLBytesMax); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		dir, err := os.MkdirTemp("", "webshot-go-integration-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		defer os.RemoveAll(dir)

		run := func(name string, args ...string) error {
			cmd := exec.Command(name, args...)
			b, e := cmd.CombinedOutput()
			if e != nil {
				return fmt.Errorf(
					"%s: %w\n%s",
					name,
					e,
					b,
				)
			}

			return nil
		}
		data := filepath.Join(dir, "postgres")

		if err = run(
			"initdb",
			"-D",
			data,
			"--username=postgres",
			"--auth=trust",
			"--encoding=UTF8",
			"--locale=C.UTF-8",
		); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		port := listener.Addr().(*net.TCPAddr).Port
		listener.Close()

		if err = run(
			"pg_ctl",
			"-D",
			data,
			"-l",
			filepath.Join(dir, "postgres.log"),
			"-o",
			fmt.Sprintf(
				"-h 127.0.0.1 -k %s -p %d -c max_connections=200",
				dir,
				port,
			),
			"-w",
			"start",
		); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		defer func() {
			if err := run(
				"pg_ctl",
				"-D",
				data,
				"-m",
				"immediate",
				"-w",
				"stop",
			); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()

		postgresDSN = fmt.Sprintf(
			"postgresql://postgres@127.0.0.1:%d/postgres?sslmode=disable",
			port,
		)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		for _, setup := range suiteFixtures {
			cleanup, err := setup(ctx, dir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}

			defer cleanup()
		}

		return m.Run()
	}()
	os.Exit(code)
}

func database(t *testing.T) (*store.Store, config.Config) {
	t.Helper()
	c := config.Defaults()
	c.StateDir = t.TempDir()
	c.LinkRatelimit = 60 * time.Second
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, postgresDSN)
	if err != nil {
		t.Fatal(err)
	}

	defer admin.Close(ctx)

	for i, schema := range []string{
		"capture_meta_db",
		"shared_state_db",
	} {
		name := "ws_" + strings.ReplaceAll(
			uuid.New().String(),
			"-",
			"",
		)

		if _, err = admin.Exec(ctx, "create database "+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(
			func() {
				// Concurrent database drops wait for checkpoints and disk flushes.
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				conn, e := pgx.Connect(ctx, postgresDSN)
				if e != nil {
					t.Error(e)

					return
				}

				defer conn.Close(ctx)

				if _, e = conn.Exec(
					ctx,
					"drop database "+pgx.Identifier{name}.Sanitize()+" with (force)",
				); e != nil {
					t.Error(e)
				}
			},
		)
		pc, _ := pgx.ParseConfig(postgresDSN)
		pc.Database = name
		conn, err := pgx.ConnectConfig(ctx, pc)
		if err != nil {
			t.Fatal(err)
		}

		files, err := sql.Files.ReadDir("schema/" + schema + "/migrations")
		if err != nil {
			t.Fatal(err)
		}

		for _, file := range files {
			path := "schema/" + schema + "/migrations/" + file.Name()
			b, e := sql.Files.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}

			if _, e = conn.Exec(ctx, string(b)); e != nil {
				t.Fatal(e)
			}
		}

		conn.Close(ctx)
		dsn := strings.Replace(
			postgresDSN,
			"/postgres?",
			"/"+name+"?",
			1,
		)

		if i == 0 {
			c.PG.CaptureDSN = dsn
		} else {
			c.PG.SharedDSN = dsn
		}
	}

	return openTestStore(t, c), c
}

func openTestStore(t *testing.T, c config.Config) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), c, noop.NewTracerProvider().Tracer("test"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(db.Close)

	return db
}

// Prepare the handwritten SQL directly, including writes and locks, without
// running any of the statements or passing them through the generator.
func TestPostgreSQLQuerySources(t *testing.T) {
	_, cfg := database(t)
	ctx := t.Context()
	for dir, dsn := range map[string]string{
		"shared_state_db": cfg.PG.SharedDSN,
		"capture_meta_db": cfg.PG.CaptureDSN,
	} {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)

		files, err := sql.Files.ReadDir("query/" + dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			path := "query/" + dir + "/" + file.Name()
			query, err := sql.Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Prepare(ctx, "", string(query)); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
	}
}
