// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const nativeStopTimeout = 90 * time.Second

// nativeEnv keeps backup credentials and caller overrides away from native
// processes and their children.
func (w *worker) nativeEnv() []string {
	return []string{"PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "HOME=" + w.runtime, "TMPDIR=/tmp"}
}

func (w *worker) native(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = w.nativeEnv()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

// database is a running MariaDB server bound to this worker's datadir.
type databaseServer struct {
	cmd  *exec.Cmd
	done chan error
}

// initializeDatadir creates an empty native datadir with socket authentication
// for the package's OS user. It refuses an existing datadir.
func (w *worker) initializeDatadir() error {
	if present, err := exists(w.datadir()); err != nil || present {
		if err == nil {
			err = errors.New("datadir already exists; initialization refused")
		}
		return err
	}
	if err := os.MkdirAll(w.datadir(), 0o700); err != nil {
		return err
	}
	return w.native("mariadb-install-db", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"),
		"--auth-root-authentication-method=socket", "--user="+dbUser, "--skip-test-db").Run()
}

// startDatabase starts mariadbd and waits until it answers on its socket.
func (w *worker) startDatabase(ctx context.Context) (*databaseServer, error) {
	cmd := w.native("mariadbd", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s := &databaseServer{cmd: cmd, done: make(chan error, 1)}
	go func() { s.done <- cmd.Wait() }()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-s.done:
			if err == nil {
				err = errors.New("exited before readiness")
			}
			return nil, fmt.Errorf("mariadbd: %w", err)
		case <-ctx.Done():
			s.stop()
			return nil, errors.New("mariadbd readiness timeout")
		case <-tick.C:
			if w.native("mariadb-admin", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"), "--silent", "ping").Run() == nil {
				return s, nil
			}
		}
	}
}

// stop requests a native clean shutdown. A timeout is reported, not hidden.
func (s *databaseServer) stop() error {
	if s == nil {
		return nil
	}
	select {
	case err := <-s.done:
		if err == nil {
			err = errors.New("mariadbd exited before requested shutdown")
		}
		return err
	default:
	}
	// mariadbd performs its documented clean shutdown on SIGTERM; it ignores SIGINT.
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	select {
	case err := <-s.done:
		return err
	case <-time.After(nativeStopTimeout):
		_ = s.cmd.Process.Kill()
		<-s.done
		return errors.New("mariadbd graceful shutdown timed out")
	}
}

// sql runs statements through the native client on the local socket.
func (w *worker) sql(statements string) error {
	cmd := w.native("mariadb", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"))
	cmd.Stdin = strings.NewReader(statements)
	return cmd.Run()
}

// wp runs wp-cli for the given release. Plugins and themes stay unloaded for
// lifecycle commands so extension code cannot interfere with migration.
func (w *worker) wp(version string, args ...string) *exec.Cmd {
	all := append([]string{wpCLI, "--path=" + filepath.Join(coreRoot, version), "--skip-plugins", "--skip-themes"}, args...)
	return w.native("php", all...)
}

func (w *worker) wpOutput(version string, args ...string) (string, error) {
	cmd := w.wp(version, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("wp %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(out.String()), nil
}

// verifyApplication is the package's acceptance check after every transition:
// the database belongs to an installed site at the requested release and the
// database schema matches that release.
func (w *worker) verifyApplication(version string) error {
	if err := w.wp(version, "core", "is-installed").Run(); err != nil {
		return errors.New("WordPress reports no installed site")
	}
	core, err := w.wpOutput(version, "core", "version")
	if err != nil {
		return err
	}
	if core != version {
		return fmt.Errorf("core reports %s, expected %s", core, version)
	}
	stored, err := w.wpOutput(version, "option", "get", "db_version")
	if err != nil {
		return err
	}
	expected, err := w.wpOutput(version, "eval", "global $wp_db_version; echo $wp_db_version;")
	if err != nil {
		return err
	}
	if stored != expected {
		return fmt.Errorf("database schema %s does not match release schema %s", stored, expected)
	}
	return nil
}
