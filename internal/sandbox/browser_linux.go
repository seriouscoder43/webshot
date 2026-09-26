// Package sandbox owns the mandatory browser isolation and process lifetime.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/seriouscoder43/webshot/internal/config"
)

type Browser struct {
	Dir, Group, Socket, WebsocketPath string
	cmd                               *exec.Cmd
	done                              chan struct{}
	mu                                sync.Mutex
	waitErr                           error
	stop                              time.Duration
	log                               *os.File
	once                              sync.Once
}

func Start(
	ctx context.Context,
	c config.Config,
	runDir string,
) (*Browser, error) {
	if err := ValidateRoot(c.CgroupRoot); err != nil {
		return nil, err
	}

	helper, err := exec.LookPath(c.BrowserHelper)
	if err != nil {
		return nil, err
	}

	helper, err = filepath.Abs(helper)
	if err != nil {
		return nil, err
	}

	chromium, err := exec.LookPath(c.BrowserBinary)
	if err != nil {
		return nil, err
	}

	chromium, err = filepath.EvalSymlinks(chromium)
	if err != nil {
		return nil, err
	}

	closure, err := os.ReadFile(c.BrowserClosureFile)
	if err != nil {
		return nil, fmt.Errorf("browser closure: %w", err)
	}

	group := filepath.Join(c.CgroupRoot, "browser-"+filepath.Base(runDir))
	if err = os.Mkdir(group, 0755); err != nil {
		return nil, err
	}

	fail := true
	defer func() {
		if fail {
			KillGroup(group, 2*time.Second)
		}
	}()

	for name, value := range map[string]string{
		"cpu.max":          fmt.Sprintf("%d 100000", c.CrawlCPUCores*100000),
		"memory.max":       strconv.FormatInt(c.CrawlMemoryGiB<<30, 10),
		"memory.oom.group": "1",
	} {
		if err = os.WriteFile(
			filepath.Join(group, name),
			[]byte(value),
			0644,
		); err != nil {
			return nil, err
		}
	}

	for name, value := range map[string]string{
		"passwd":        "webshot:x:1000:1000:Webshot:/browser:/bin/false\n",
		"group":         "webshot:x:1000:\n",
		"nsswitch.conf": "passwd: files\ngroup: files\nhosts: files dns\n",
		"hosts":         "127.0.0.1 localhost\n::1 localhost\n",
	} {
		if err = os.WriteFile(
			filepath.Join(runDir, name),
			[]byte(value),
			0600,
		); err != nil {
			return nil, err
		}
	}

	filter, err := os.Create(filepath.Join(runDir, "seccomp.bpf"))
	if err != nil {
		return nil, err
	}

	if err = WriteSeccomp(filter); err != nil {
		filter.Close()

		return nil, err
	}

	if _, err = filter.Seek(0, 0); err != nil {
		filter.Close()

		return nil, err
	}

	defer filter.Close()
	args := []string{
		"--die-with-parent",
		"--new-session",
		"--seccomp",
		"3",
		"--unshare-user",
		"--unshare-net",
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--disable-userns",
		"--uid",
		"1000",
		"--gid",
		"1000",
		"--hostname",
		"webshot-browser",
		"--clearenv",
		"--proc",
		"/proc",
		"--dev",
		"/dev",
		"--dir",
		"/nix",
		"--dir",
		"/nix/store",
	}

	for p := range strings.FieldsSeq(string(closure)) {
		if !strings.HasPrefix(p, "/nix/store/") {
			return nil, fmt.Errorf("invalid browser closure path")
		}

		args = append(
			args,
			"--ro-bind",
			p,
			p,
		)
	}

	args = append(
		args,
		"--ro-bind",
		helper,
		"/webshot-browser-helper",
		"--dir",
		"/etc",
	)

	for _, name := range []string{
		"passwd",
		"group",
		"nsswitch.conf",
		"hosts",
	} {
		args = append(
			args,
			"--ro-bind",
			filepath.Join(runDir, name),
			"/etc/"+name,
		)
	}

	args = append(
		args,
		"--tmpfs",
		"/tmp",
		"--chmod",
		"1777",
		"/tmp",
		"--bind",
		runDir,
		"/browser",
		"--setenv",
		"HOME",
		"/browser",
		"--setenv",
		"TMPDIR",
		"/tmp",
		"--setenv",
		"XDG_CONFIG_HOME",
		"/browser/xdg_config",
		"--setenv",
		"XDG_CACHE_HOME",
		"/browser/xdg_cache",
		"--setenv",
		"DBUS_SESSION_BUS_ADDRESS",
		"=disabled:",
	)
	if c.BrowserFontconfig != "" {
		fontconfig, err := filepath.EvalSymlinks(c.BrowserFontconfig)
		if err != nil {
			return nil, fmt.Errorf("browser font configuration: %w", err)
		}

		args = append(
			args,
			"--setenv",
			"FONTCONFIG_FILE",
			fontconfig,
		)
	}

	args = append(
		args,
		"--chdir",
		"/browser",
		"/webshot-browser-helper",
		"--browser",
		chromium,
		"--startup-timeout",
		strconv.FormatInt(c.DevtoolsStartupSec, 10)+"s",
	)
	if c.LocalFixtureRewrite {
		args = append(args, "--fixture-trust")
	}

	cmd := exec.Command("bwrap", args...)
	cmd.ExtraFiles = []*os.File{filter}
	cg, err := os.Open(group)
	if err != nil {
		return nil, err
	}

	defer cg.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true,
		CgroupFD:    int(cg.Fd()),
		Pdeathsig:   syscall.SIGKILL,
		Setpgid:     true,
	}
	log, err := os.OpenFile(
		filepath.Join(runDir, "browser.log"),
		os.O_CREATE|os.O_WRONLY,
		0600,
	)
	if err != nil {
		return nil, err
	}

	cmd.Stdout = log
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		log.Close()

		return nil, err
	}

	b := &Browser{
		Dir:    runDir,
		Group:  group,
		Socket: filepath.Join(runDir, "cdp.sock"),
		cmd:    cmd,
		done:   make(chan struct{}),
		stop:   time.Duration(c.BrowserStopMS) * time.Millisecond,
		log:    log,
	}
	go func() {
		err := cmd.Wait()
		b.mu.Lock()
		b.waitErr = err
		b.mu.Unlock()
		close(b.done)
	}()
	fail = false
	startup, cancel := context.WithTimeout(
		ctx,
		time.Duration(c.DevtoolsStartupSec)*time.Second,
	)
	defer cancel()
	timer := time.NewTicker(time.Duration(c.DevtoolsPollMS) * time.Millisecond)
	defer timer.Stop()

	for {
		raw, err := os.ReadFile(filepath.Join(runDir, "websocket_path"))
		if err == nil && len(raw) > 0 {
			b.WebsocketPath = strings.TrimSpace(string(raw))

			return b, nil
		}

		select {
		case <-startup.Done():
			b.Close()
			return nil, startup.Err()
		case <-b.done:
			b.mu.Lock()
			err = b.waitErr
			b.mu.Unlock()
			b.Close()
			if err == nil {
				err = errors.New("browser exited before CDP was ready")
			}
			return nil, err
		case <-timer.C:
		}
	}
}

func (b *Browser) Close() {
	b.once.Do(
		func() {
			_ = b.cmd.Process.Signal(syscall.SIGTERM)
			timer := time.NewTimer(b.stop)

			select {
			case <-b.done:
				timer.Stop()
			case <-timer.C:
			}

			if err := KillGroup(b.Group, b.stop+time.Second); err != nil {
				_ = b.cmd.Process.Kill()
			}

			<-b.done
			b.log.Close()
		},
	)
}
