// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const prepareTimeout = 5 * time.Minute

// prepare is the startup decision. It is the only command that changes owned
// state: initialize, restore and migrate run here, never in the serving Pod.
func (w *worker) prepare() error {
	s, err := loadSettings(filepath.Join(w.config, "wordpress.conf"))
	if err != nil {
		return err
	}
	o, err := w.observe()
	if err != nil {
		return fmt.Errorf("state observation failed: %w", err)
	}
	if o.interrupted {
		// The durable marker is the authority: report the target as mutated so
		// the controller keeps it stopped instead of retrying.
		w.result.Mutated = true
		return errors.New("a previous state mutation did not complete; keep this target for diagnosis and retry on an independent empty claim")
	}
	from := o.state.Version
	if o.exists && !transitionAllowed(from, w.version) {
		return fmt.Errorf("unsupported transition or downgrade %s to %s refused", from, w.version)
	}
	var point *recoveryPoint
	if !o.exists {
		// Only confirmed absence consults the backup. Lookup or integrity
		// errors stop here, before any mutation.
		if point, err = w.selectPoint(); err != nil {
			return err
		}
		if point != nil && !transitionAllowed(point.manifest.Version, w.version) {
			point.cleanup()
			return fmt.Errorf("selected recovery point requires unsupported transition %s to %s", point.manifest.Version, w.version)
		}
	}
	// Initialization inputs are checked before any mutation is marked.
	var admin administrator
	if !o.exists && point == nil {
		if admin, err = w.bootstrapAdmin(); err != nil {
			return err
		}
	}
	if err = w.writeRuntime(s, w.version, true); err != nil {
		return err
	}
	if o.exists && from == w.version {
		return w.check(w.version)
	}
	if err = w.beginMutation(w.transitionKind(o.exists, point)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	switch {
	case o.exists:
		err = w.migrate(ctx)
	case point != nil:
		err = w.restore(ctx, point)
	default:
		err = w.initialize(ctx, s, admin)
	}
	if err != nil {
		return err
	}
	return w.commitState()
}

func (w *worker) transitionKind(exists bool, p *recoveryPoint) string {
	switch {
	case exists:
		return "migrate"
	case p != nil:
		return "restore"
	default:
		return "initialize"
	}
}

// check verifies existing state at its own release without changing it.
func (w *worker) check(version string) error {
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	db, err := w.startDatabase(ctx)
	if err != nil {
		return err
	}
	err = w.verifyApplication(version)
	if stopErr := db.stop(); err == nil {
		err = stopErr
	}
	return err
}

// withDatabase runs fn against a started database and always stops it.
// A failed clean shutdown fails the transition: the mutation stays marked.
func (w *worker) withDatabase(ctx context.Context, fn func() error) error {
	db, err := w.startDatabase(ctx)
	if err != nil {
		return err
	}
	err = fn()
	if stopErr := db.stop(); err == nil {
		err = stopErr
	}
	return err
}

func (w *worker) migrate(ctx context.Context) error {
	return w.withDatabase(ctx, func() error {
		if err := w.wp(w.version, "core", "update-db").Run(); err != nil {
			return fmt.Errorf("native database migration: %w", err)
		}
		return w.verifyApplication(w.version)
	})
}

func (w *worker) initialize(ctx context.Context, s settings, admin administrator) error {
	if err := w.initializeDatadir(); err != nil {
		return err
	}
	if err := os.MkdirAll(w.uploads(), 0o750); err != nil {
		return err
	}
	return w.withDatabase(ctx, func() error {
		if err := w.sql(createDatabase); err != nil {
			return err
		}
		cmd := w.wp(w.version, "core", "install", "--url="+s.siteURL, "--title="+admin.title,
			"--admin_user="+admin.user, "--admin_email="+admin.email, "--prompt=admin_password", "--skip-email")
		cmd.Stdin = strings.NewReader(admin.password + "\n")
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("native installation: %w", err)
		}
		return w.verifyApplication(w.version)
	})
}

func (w *worker) restore(ctx context.Context, p *recoveryPoint) error {
	defer p.cleanup()
	if err := w.initializeDatadir(); err != nil {
		return err
	}
	if err := copyTree(filepath.Join(p.root, "uploads"), w.uploads()); err != nil {
		return err
	}
	err := w.withDatabase(ctx, func() error {
		if err := w.sql(createDatabase); err != nil {
			return err
		}
		dump, err := os.Open(filepath.Join(p.root, "database.sql"))
		if err != nil {
			return err
		}
		defer dump.Close()
		cmd := w.native("mariadb", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"), "--sandbox", database)
		cmd.Stdin = dump
		if err = cmd.Run(); err != nil {
			return fmt.Errorf("native database import: %w", err)
		}
		if p.manifest.Version != w.version {
			if err = w.wp(w.version, "core", "update-db").Run(); err != nil {
				return fmt.Errorf("native database migration: %w", err)
			}
		}
		return w.verifyApplication(w.version)
	})
	if err == nil {
		w.result.Snapshot = p.snapshot
	}
	return err
}

const createDatabase = "CREATE DATABASE `" + database + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;\n"

type administrator struct{ user, password, email, title string }

// bootstrapAdmin reads the first administrator. It is required only when
// initializing; existing or restored state never reads it.
func (w *worker) bootstrapAdmin() (administrator, error) {
	var a administrator
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(w.bootstrap, name))
		if err != nil {
			return "", fmt.Errorf("initialization needs bootstrap %s: %w", name, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" || strings.ContainsAny(v, "\r\n") {
			return "", fmt.Errorf("bootstrap %s must be one non-empty line", name)
		}
		return v, nil
	}
	var err error
	if a.user, err = read("username"); err != nil {
		return a, err
	}
	if a.password, err = read("password"); err != nil {
		return a, err
	}
	if a.email, err = read("email"); err != nil {
		return a, err
	}
	if a.title, err = read("title"); err != nil {
		a.title = "WordPress"
	}
	return a, nil
}
