// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// serve runs MariaDB and Apache for ordinary operation. It never initializes,
// restores or migrates: state must be committed at exactly this release.
func (w *worker) serve() error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	s, err := loadSettings(filepath.Join(w.config, "wordpress.conf"))
	if err != nil {
		return err
	}
	o, err := w.observe()
	if err != nil {
		return fmt.Errorf("state observation failed: %w", err)
	}
	if o.interrupted || !o.exists {
		return errors.New("no committed state; serving requires a completed prepare")
	}
	if o.state.Version != w.version {
		return fmt.Errorf("state is at %s; prepare %s before serving", o.state.Version, w.version)
	}
	if err = w.writeRuntime(s, w.version, false); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	db, err := w.startDatabase(ctx)
	cancel()
	if err != nil {
		return err
	}
	web := w.native("apache2", "-f", filepath.Join(w.runtime, "apache.conf"), "-DFOREGROUND")
	if err = web.Start(); err != nil {
		return errors.Join(err, db.stop())
	}
	webDone := make(chan error, 1)
	go func() { webDone <- web.Wait() }()
	select {
	case err = <-webDone:
		return errors.Join(fmt.Errorf("apache exited unexpectedly: %v", err), db.stop())
	case err = <-db.done:
		return errors.Join(fmt.Errorf("mariadbd exited unexpectedly: %v", err), stopWeb(web, webDone))
	case <-signals:
	}
	// Stop writers first, then the database.
	return errors.Join(stopWeb(web, webDone), db.stop())
}

// stopWeb requests a graceful Apache stop and waits for in-flight requests.
func stopWeb(web *exec.Cmd, done <-chan error) error {
	select {
	case <-done:
		return nil
	default:
	}
	if err := web.Process.Signal(syscall.SIGWINCH); err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-time.After(nativeStopTimeout):
		_ = web.Process.Kill()
		<-done
		return errors.New("apache graceful stop timed out")
	}
}
