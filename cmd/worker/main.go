// SPDX-License-Identifier: Apache-2.0

// Command wordpress-worker performs the native WordPress procedures inside the
// package Pods: prepare (initialize, restore, migrate), serve, capture and publish.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Supported releases and the one supported forward transition.
var supportedVersions = map[string]bool{"7.0.8": true, "7.1.4": true}

func supported(v string) bool { return supportedVersions[v] }

// transitionAllowed reports whether state written by from may be served by to.
func transitionAllowed(from, to string) bool {
	return from == to || (from == "7.0.8" && to == "7.1.4")
}

type identity struct {
	Installation string `json:"installation"`
	Instance     string `json:"instance"`
}

type result struct {
	identity
	Operation string `json:"operation"`
	Command   string `json:"command"`
	Success   bool   `json:"success"`
	Version   string `json:"version"`
	Message   string `json:"message"`
	Snapshot  string `json:"snapshot,omitempty"`
	Capture   string `json:"capture,omitempty"`
	// Mutated is true when a failed prepare may have changed owned state.
	Mutated bool `json:"mutated,omitempty"`
}

type worker struct {
	id                identity
	data, staging     string
	config, bootstrap string
	runtime           string
	version, op       string
	result            result
}

func main() {
	w := newWorker()
	command := ""
	if len(os.Args) == 2 {
		command = os.Args[1]
	}
	w.result = result{identity: w.id, Operation: w.op, Command: command, Version: w.version}
	err := w.run(command)
	w.result.Success = err == nil
	w.result.Message = command + " completed"
	if err != nil {
		w.result.Message = truncate(err.Error(), 2048)
	}
	if e := w.report(); e != nil && err == nil {
		err = e
	}
	if err != nil {
		os.Exit(1)
	}
}

func newWorker() *worker {
	return &worker{
		id:        identity{os.Getenv("INSTALLATION_ID"), os.Getenv("INSTANCE_ID")},
		data:      env("DATA_DIR", "/data"),
		staging:   env("STAGING_DIR", "/staging"),
		config:    env("CONFIG_DIR", "/configuration"),
		bootstrap: env("BOOTSTRAP_DIR", "/bootstrap"),
		runtime:   env("RUNTIME_DIR", "/run/bartl"),
		version:   os.Getenv("VERSION"),
		op:        os.Getenv("OPERATION_ID"),
	}
}

// report writes the completion record the controller binds to this operation.
func (w *worker) report() error {
	b, e := json.Marshal(w.result)
	if e != nil {
		return e
	}
	fmt.Println(string(b))
	if e = os.WriteFile(env("TERMINATION_LOG", "/dev/termination-log"), b, 0o600); e != nil {
		fmt.Fprintln(os.Stderr, "write termination result:", e)
		return e
	}
	return nil
}

// truncate keeps the completion record below the 4 KiB termination message
// limit, so the controller always receives valid JSON.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func (w *worker) run(command string) error {
	if w.id.Installation == "" || w.id.Instance == "" {
		return errors.New("installation and instance identity are required")
	}
	if command != "serve" && w.op == "" {
		return errors.New("finite operations require an operation identity")
	}
	if !supported(w.version) {
		return fmt.Errorf("unsupported requested version %q", w.version)
	}
	if !filepath.IsAbs(w.data) || !filepath.IsAbs(w.staging) || !filepath.IsAbs(w.runtime) {
		return errors.New("state, staging and runtime paths must be absolute")
	}
	run, ok := map[string]func() error{"prepare": w.prepare, "serve": w.serve, "capture": w.capture, "publish": w.publish}[command]
	if !ok {
		return errors.New("expected prepare, serve, capture or publish")
	}
	// Kernel exclusion complements the controller's single-writer lifecycle and
	// is released on process death, unlike the durable mutation marker.
	lockRoot := filepath.Join(w.data, ".bartl")
	if command == "publish" {
		lockRoot = w.staging
	}
	unlock, err := exclusiveLock(lockRoot)
	if err != nil {
		return err
	}
	defer unlock()
	return run()
}

func exclusiveLock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("conflicting worker holds the state lock")
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
