// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const captureTimeout = 2 * time.Hour

// capture takes a consistent recovery point while the serving Pod is stopped.
// It reads owned state only: a failure here never marks the target failed.
func (w *worker) capture() error {
	if os.Getenv("SOURCE_STOPPED") != "true" {
		return errors.New("capture requires controller-confirmed stopped application Pods")
	}
	s, err := loadSettings(filepath.Join(w.config, "wordpress.conf"))
	if err != nil {
		return err
	}
	o, err := w.observe()
	if err != nil {
		return fmt.Errorf("state observation failed: %w", err)
	}
	if o.interrupted || !o.exists {
		return errors.New("no committed state to capture")
	}
	if o.state.Version != w.version {
		return errors.New("capture version does not match committed state")
	}
	// An unpublished or partial capture is never the authority: owned state is,
	// and it is at least as new. Replacing a leftover keeps backups possible
	// when the operation that would have published it was lost.
	final := filepath.Join(w.staging, "capture")
	partial := filepath.Join(w.staging, "capture-in-progress")
	for _, leftover := range []string{final, partial} {
		if err = os.RemoveAll(leftover); err != nil {
			return err
		}
	}
	if err = os.Mkdir(partial, 0o700); err != nil {
		return err
	}
	if err = w.writeRuntime(s, w.version, true); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
	defer cancel()
	if err = w.withDatabase(ctx, func() error { return w.dump(ctx, filepath.Join(partial, "database.sql")) }); err != nil {
		return err
	}
	if err = copyTree(w.uploads(), filepath.Join(partial, "uploads")); err != nil {
		return err
	}
	members, err := inventory(partial)
	if err != nil {
		return err
	}
	m := manifest{state{w.id, w.version, w.op}, manifestFormat, nowUTC(), members}
	if err = atomicJSON(filepath.Join(partial, "manifest.json"), m); err != nil {
		return err
	}
	if _, err = verifyPoint(partial, w.id); err != nil {
		return err
	}
	if err = os.Rename(partial, final); err != nil {
		return err
	}
	w.result.Capture = w.op
	return syncDir(w.staging)
}

// dump writes the native logical export of the owned database.
func (w *worker) dump(ctx context.Context, path string) error {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cmd := w.native("mariadb-dump", "--defaults-file="+filepath.Join(w.runtime, "my.cnf"),
		"--single-transaction", "--routines", "--triggers", "--events", "--hex-blob",
		"--default-character-set=utf8mb4", database)
	cmd.Stdout = out
	err = cmd.Run()
	if serr := out.Sync(); err == nil {
		err = serr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("native database export: %w", err)
	}
	return ctx.Err()
}
