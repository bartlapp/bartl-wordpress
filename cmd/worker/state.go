// SPDX-License-Identifier: Apache-2.0
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// state is the package's record of committed owned state on the claim.
type state struct {
	identity
	Version   string `json:"version"`
	Operation string `json:"operation"`
}

func (w *worker) statePath() string    { return filepath.Join(w.data, ".bartl/state.json") }
func (w *worker) mutationPath() string { return filepath.Join(w.data, ".bartl/mutation.json") }
func (w *worker) datadir() string      { return filepath.Join(w.data, "mariadb") }
func (w *worker) uploads() string      { return filepath.Join(w.data, "uploads") }

// observation distinguishes committed state, confirmed absence and failure.
// Any error is returned as an error, never as absence.
type observation struct {
	exists      bool
	interrupted bool
	state       state
}

func (w *worker) observe() (observation, error) {
	var o observation
	pending, err := exists(w.mutationPath())
	if err != nil {
		return o, err
	}
	if pending {
		o.interrupted = true
		return o, nil
	}
	present, err := exists(w.statePath())
	if err != nil {
		return o, err
	}
	if !present {
		return o, w.requireEmpty()
	}
	if err = readJSON(w.statePath(), &o.state); err != nil {
		return o, err
	}
	if o.state.identity != w.id {
		return o, errors.New("owned state belongs to another installation or instance")
	}
	if !supported(o.state.Version) || o.state.Operation == "" {
		return o, fmt.Errorf("owned state records unsupported version %q", o.state.Version)
	}
	for _, p := range []string{w.datadir(), w.uploads()} {
		ok, e := exists(p)
		if e != nil {
			return o, e
		}
		if !ok {
			return o, fmt.Errorf("committed state is incomplete: %s missing", p)
		}
	}
	o.exists = true
	return o, nil
}

// requireEmpty refuses initialization over anything the package did not write.
func (w *worker) requireEmpty() error {
	entries, err := os.ReadDir(w.data)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".bartl" && e.Name() != "lost+found" {
			return fmt.Errorf("unowned data %q exists without package state; initialization refused", e.Name())
		}
	}
	entries, err = os.ReadDir(filepath.Join(w.data, ".bartl"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch {
		case e.Name() == "lock":
		case isScratch(e.Name()):
			// An interrupted download before any mutation is not state.
			if err = os.RemoveAll(filepath.Join(w.data, ".bartl", e.Name())); err != nil {
				return err
			}
		default:
			return fmt.Errorf("incomplete package metadata %q; initialization refused", e.Name())
		}
	}
	return nil
}

func (w *worker) beginMutation(kind string) error {
	err := atomicJSON(w.mutationPath(), struct {
		state
		Kind    string    `json:"kind"`
		Started time.Time `json:"started"`
	}{state{w.id, w.version, w.op}, kind, time.Now().UTC()})
	// The marker on disk is the authority: report mutation whenever it may
	// exist, including a rename that succeeded before a failed directory sync.
	if present, statErr := exists(w.mutationPath()); present || statErr != nil {
		w.result.Mutated = true
	}
	return err
}

func (w *worker) commitState() error {
	if err := atomicJSON(w.statePath(), state{w.id, w.version, w.op}); err != nil {
		return err
	}
	if err := os.Remove(w.mutationPath()); err != nil {
		return err
	}
	w.result.Mutated = false
	return syncDir(filepath.Dir(w.mutationPath()))
}

func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("invalid metadata %s: %w", path, err)
	}
	return nil
}

func atomicJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicFile(path, append(b, '\n'), 0o600)
}

func atomicFile(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".write-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
