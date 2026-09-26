// Package runtime manages the local stack through s6. All settings are explicit
// flags or TOML; service configuration never depends on ambient environment.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/sandbox"
	"github.com/seriouscoder43/webshot/internal/storage"
	"go.opentelemetry.io/otel/trace/noop"
)

type Options struct {
	Config, State, Binary, Assets, Closure, Fontconfig, S3Config, Root string
	InfraOnly                                                          bool
}

func command(
	ctx context.Context,
	name string,
	args ...string,
) error {
	c := exec.CommandContext(
		ctx,
		name,
		args...,
	)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr

	return c.Run()
}

func quote(s string) string {
	return "'" + strings.ReplaceAll(
		s,
		"'",
		"'\\''",
	) + "'"
}

func (o Options) scan() string {
	return filepath.Join(o.State, "s6")
}

func (o Options) configPath() string {
	return filepath.Join(o.State, "config.toml")
}

func (o Options) running() bool {
	fd, err := syscall.Open(
		filepath.Join(
			o.scan(),
			".s6-svscan",
			"control",
		),
		syscall.O_WRONLY|syscall.O_NONBLOCK,
		0,
	)
	if err != nil {
		return false
	}

	syscall.Close(fd)

	return true
}

func (o Options) service(
	name string,
	down bool,
	argv ...string,
) error {
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}

	argv[0], err = filepath.Abs(bin)
	if err != nil {
		return err
	}

	sh, err := exec.LookPath("sh")
	if err != nil {
		return err
	}

	dir := filepath.Join(o.scan(), name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	if down {
		if err = os.WriteFile(
			filepath.Join(dir, "down"),
			nil,
			0600,
		); err != nil {
			return err
		}
	}

	quoted := make([]string, len(argv))

	for i, a := range argv {
		quoted[i] = quote(a)
	}

	script := "#!" + sh + "\nexec " + strings.Join(quoted, " ") + " >>" +
		quote(filepath.Join(o.State, name+".log")) +
		" 2>&1\n"

	return os.WriteFile(
		filepath.Join(dir, "run"),
		[]byte(script),
		0700,
	)
}

func wait(ctx context.Context, check func(context.Context) error) error {
	var last error

	for {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		last = check(attempt)
		cancel()
		if last == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"readiness: %w: %v",
				ctx.Err(),
				last,
			)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func httpReady(address string) func(context.Context) error {
	return func(ctx context.Context) error {
		r, err := http.NewRequestWithContext(
			ctx,
			"GET",
			address,
			nil,
		)
		if err != nil {
			return err
		}

		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return err
		}

		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("HTTP status %d", resp.StatusCode)
		}

		return nil
	}
}

func (o Options) Up(ctx context.Context) (err error) {
	if !filepath.IsAbs(o.State) {
		return errors.New("runtime state must be an absolute path")
	}

	if err = os.MkdirAll(o.State, 0700); err != nil {
		return err
	}

	lock, err := os.OpenFile(
		filepath.Join(o.State, "runtime.lock"),
		os.O_CREATE|os.O_RDWR,
		0600,
	)
	if err != nil {
		return err
	}

	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another runtime operation is active: %w", err)
	}

	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if o.running() {
		return errors.New(
			"runtime already exists; stop it before changing configuration",
		)
	}

	c, err := config.Load(o.Config)
	if err != nil {
		return err
	}

	c.StateDir = filepath.Join(o.State, "webshotd")
	if o.Assets != "" {
		c.AssetsDir = o.Assets
	}

	if o.Closure != "" {
		c.BrowserClosureFile = o.Closure
	}

	if o.Fontconfig != "" {
		c.BrowserFontconfig = o.Fontconfig
	}

	if o.Root != "" {
		c.CgroupRoot = o.Root
	}

	if c.CgroupRoot == "" {
		current, e := sandbox.CurrentCgroup()
		if e != nil {
			return e
		}
		// The launcher's supervisor leaf is the explicit delegated layout.
		if filepath.Base(current) != "supervisor" {
			return errors.New("set cgroup_root or launch through webshot-runtime delegate")
		}

		c.CgroupRoot = filepath.Dir(current)
	}

	if err = sandbox.ValidateRoot(c.CgroupRoot); err != nil {
		return err
	}

	for _, field := range []*string{
		&c.AssetsDir,
		&c.SecdistPath,
		&c.BrowserHelper,
		&c.BrowserClosureFile,
	} {
		if *field != "" {
			*field, err = filepath.Abs(*field)
			if err != nil {
				return err
			}
		}
	}

	if err = os.MkdirAll(c.StateDir, 0700); err != nil {
		return err
	}

	if err = config.Write(o.configPath(), c); err != nil {
		return err
	}

	if err = os.MkdirAll(o.scan(), 0700); err != nil {
		return err
	}
	// A stopped tree contains only generated files owned by this runtime.
	entries, err := os.ReadDir(o.scan())
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if err = os.RemoveAll(filepath.Join(o.scan(), entry.Name())); err != nil {
			return err
		}
	}

	var pgAdmin string
	if c.PGMode == "local" {
		pc, e := pgx.ParseConfig(c.CaptureDSN)
		if e != nil {
			return e
		}

		if pc.Host != "127.0.0.1" && pc.Host != "localhost" {
			return errors.New("local PostgreSQL requires a loopback DSN")
		}

		data, run := filepath.Join(
			o.State,
			"postgres",
			"data",
		), filepath.Join(
			o.State,
			"postgres",
			"run",
		)
		if err = os.MkdirAll(run, 0700); err != nil {
			return err
		}

		if _, e = os.Stat(filepath.Join(data, "PG_VERSION")); os.IsNotExist(e) {
			if err = command(
				ctx,
				"initdb",
				"-D",
				data,
				"--username=postgres",
				"--auth=trust",
				"--encoding=UTF8",
				"--locale=C.UTF-8",
			); err != nil {
				return err
			}
		} else if e != nil {
			return e
		}

		if err = o.service(
			"postgres",
			false,
			"postgres",
			"-D",
			data,
			"-h",
			"127.0.0.1",
			"-k",
			run,
			"-p",
			strconv.Itoa(int(pc.Port)),
			"-c",
			"timezone=UTC",
			"-c",
			"max_connections=200",
		); err != nil {
			return err
		}

		pgAdmin = fmt.Sprintf("postgresql://postgres@127.0.0.1:%d/postgres", pc.Port)
	}

	if c.S3Mode == "local" {
		endpoint, e := url.Parse(c.S3Endpoint)
		if e != nil {
			return e
		}

		if endpoint.Hostname() != "127.0.0.1" || endpoint.Port() == "" {
			return errors.New("local S3 requires an explicit loopback port")
		}

		data := filepath.Join(o.State, "seaweedfs")
		if err = os.MkdirAll(data, 0700); err != nil {
			return err
		}

		s3config, e := filepath.Abs(o.S3Config)
		if e != nil {
			return e
		}

		if _, e = os.Stat(s3config); e != nil {
			return e
		}

		if err = o.service(
			"seaweedfs",
			false,
			"weed",
			"server",
			"-master",
			"-volume",
			"-filer",
			"-s3",
			"-ip=127.0.0.1",
			"-ip.bind=127.0.0.1",
			"-s3.ip.bind=127.0.0.1",
			"-s3.port="+endpoint.Port(),
			"-dir="+data,
			"-filer.localSocket="+filepath.Join(o.State, "filer.sock"),
			"-s3.localSocket="+filepath.Join(o.State, "s3.sock"),
			"-master.volumeSizeLimitMB=256",
			"-volume.max=256",
			"-volume.port=8082",
			"-volume.port.grpc=18082",
			"-filer.maxMB=16",
			"-s3.config="+s3config,
		); err != nil {
			return err
		}
	}

	if c.LocalFixtureRewrite {
		nginx, e := PrepareFixtures(
			ctx,
			c,
			o.State,
		)
		if e != nil {
			return e
		}

		if err = o.service(
			"test-target",
			false,
			"nginx",
			"-e",
			"stderr",
			"-p",
			o.State,
			"-c",
			nginx,
			"-g",
			"daemon off; pid "+filepath.Join(o.State, "nginx.pid")+";",
		); err != nil {
			return err
		}
	}

	if !o.InfraOnly {
		if err = o.service(
			"webshotd",
			true,
			o.Binary,
			"--config",
			o.configPath(),
		); err != nil {
			return err
		}
	}

	log, err := os.OpenFile(
		filepath.Join(o.State, "supervisor.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY,
		0600,
	)
	if err != nil {
		return err
	}

	defer log.Close()
	cmd := exec.Command("s6-svscan", o.scan())
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}

	go cmd.Wait()
	defer func() {
		if err != nil {
			stop, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_ = o.Down(stop)
		}
	}()
	startup, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if pgAdmin != "" {
		if err = wait(
			startup,
			func(ctx context.Context) error {
				conn, e := pgx.Connect(ctx, pgAdmin)
				if e != nil {
					return e
				}

				return conn.Close(ctx)
			},
		); err != nil {
			return err
		}

		for _, dsn := range []string{
			c.CaptureDSN,
			c.SharedDSN,
		} {
			if err = createDatabase(
				startup,
				pgAdmin,
				dsn,
			); err != nil {
				return err
			}
		}
	}

	if err = o.Migrate(startup, "migrate"); err != nil {
		return err
	}

	if c.S3Mode == "local" {
		objects, e := storage.New(startup, c, noop.NewTracerProvider().Tracer("webshot-runtime"))
		if e != nil {
			return e
		}

		if err = wait(startup, objects.EnsureBucket); err != nil {
			return err
		}
	}

	if c.LocalFixtureRewrite {
		if err = wait(
			startup,
			httpReady(fmt.Sprintf("http://127.0.0.1:%d/", c.FixtureHTTPPort)),
		); err != nil {
			return err
		}
	}

	if !o.InfraOnly {
		dir := filepath.Join(o.scan(), "webshotd")
		if err = os.Remove(filepath.Join(dir, "down")); err != nil {
			return err
		}

		if err = wait(
			startup,
			func(ctx context.Context) error {
				return exec.CommandContext(
					ctx,
					"s6-svok",
					dir,
				).Run()
			},
		); err != nil {
			return err
		}

		if err = command(
			startup,
			"s6-svc",
			"-u",
			dir,
		); err != nil {
			return err
		}

		if err = wait(startup, httpReady("http://"+c.AdminListen+"/health/ready")); err != nil {
			return err
		}
	}

	fmt.Println("runtime ready:", o.configPath())

	return nil
}

func createDatabase(ctx context.Context, admin, dsn string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}

	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return err
	}

	defer conn.Close(ctx)
	var exists bool
	if err = conn.QueryRow(
		ctx,
		"select exists(select from pg_database where datname=$1)",
		cfg.Database,
	).
		Scan(
			&exists,
		); err != nil {
		return err
	}

	if exists {
		return nil
	}

	_, err = conn.Exec(
		ctx,
		"create database "+pgx.Identifier{cfg.Database}.Sanitize(),
	)

	return err
}

func (o Options) Migrate(ctx context.Context, action string) error {
	path := o.Config
	if _, err := os.Stat(o.configPath()); err == nil {
		path = o.configPath()
	}

	c, err := config.Load(path)
	if err != nil {
		return err
	}

	for _, db := range []struct {
		name, dsn string
	}{
		{
			"capture_meta_db",
			c.CaptureDSN,
		},
		{
			"shared_state_db",
			c.SharedDSN,
		},
	} {
		args := []string{
			"-c",
			db.dsn,
			"-d",
			filepath.Join(
				c.AssetsDir,
				"sql",
				"schema",
				db.name,
			),
		}
		if action == "baseline" {
			args = append(
				args,
				"-b",
				"1",
				"baseline",
			)
		} else {
			args = append(
				args,
				"-t",
				"latest",
				"migrate",
			)
		}

		if err = command(
			ctx,
			"pgmigrate",
			args...,
		); err != nil {
			return fmt.Errorf(
				"%s migration: %w",
				db.name,
				err,
			)
		}
	}

	return nil
}

func (o Options) Down(ctx context.Context) error {
	if !o.running() {
		return nil
	}

	if err := command(
		ctx,
		"s6-svscanctl",
		"-t",
		o.scan(),
	); err != nil {
		return err
	}

	return wait(
		ctx,
		func(ctx context.Context) error {
			if o.running() {
				return errors.New("scan still stopping")
			}

			entries, err := os.ReadDir(o.scan())
			if err != nil {
				return err
			}

			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".") {
					continue
				}

				if exec.CommandContext(
					ctx,
					"s6-svok",
					filepath.Join(o.scan(), e.Name()),
				).
					Run() == nil {
					return errors.New("supervisor still stopping")
				}
			}

			return nil
		},
	)
}

func (o Options) Status(ctx context.Context) error {
	entries, err := os.ReadDir(o.scan())
	if err != nil {
		return err
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			fmt.Print(e.Name() + ": ")
			if err = command(
				ctx,
				"s6-svstat",
				filepath.Join(o.scan(), e.Name()),
			); err != nil {
				return err
			}
		}
	}

	return nil
}

func (o Options) Logs(w io.Writer) error {
	files, err := filepath.Glob(filepath.Join(o.State, "*.log"))
	if err != nil {
		return err
	}

	for _, path := range files {
		f, e := os.Open(path)
		if e != nil {
			return e
		}

		fmt.Fprintf(
			w,
			"%s\n",
			filepath.Base(path),
		)
		_, e = io.Copy(w, f)
		f.Close()
		if e != nil {
			return e
		}
	}

	return nil
}
