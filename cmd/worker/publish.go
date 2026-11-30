// SPDX-License-Identifier: Apache-2.0
package main

import (
	"errors"
	"os"
	"path/filepath"
)

// receipt is the durable record of a verified complete point. It makes a
// replayed publish idempotent after a lost completion message.
type receipt struct {
	state
	Snapshot string `json:"snapshot"`
	Manifest string `json:"manifest"`
}

// publish backs up the protected capture, reads it back, verifies it, then
// backs up the same tree as the complete point. Only complete points are ever
// selected for restore, so an interrupted publication never looks usable.
func (w *worker) publish() error {
	if os.Getenv("RESTIC_REPOSITORY") == "" {
		return errors.New("backup repository is required for publication")
	}
	receiptPath := filepath.Join(w.staging, "publication-result.json")
	var r receipt
	if err := readJSON(receiptPath, &r); err == nil && r.Operation == w.op {
		return w.finish(r)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	point := filepath.Join(w.staging, "capture")
	m, err := verifyPoint(point, w.id)
	if err != nil {
		return err
	}
	if m.Operation != w.op || m.Version != w.version {
		return errors.New("protected capture belongs to another operation or version")
	}
	w.result.Capture = m.Operation
	original, err := digestFile(filepath.Join(point, "manifest.json"))
	if err != nil {
		return err
	}
	dataID, err := w.backup(w.staging, "capture", tagData)
	if err != nil {
		return err
	}
	if err = w.readBack(dataID, original); err != nil {
		return err
	}
	completeID, err := w.backup(w.staging, "capture", tagComplete)
	if err != nil {
		return err
	}
	if err = w.readBack(completeID, original); err != nil {
		return err
	}
	r = receipt{state{w.id, w.version, w.op}, completeID, original}
	if err = atomicJSON(receiptPath, r); err != nil {
		return err
	}
	return w.retire(r)
}

// readBack restores a snapshot into staging and compares it with the capture.
func (w *worker) readBack(id, manifestDigest string) error {
	dir, err := os.MkdirTemp(w.staging, "verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err = w.restoreSnapshot(id, dir); err != nil {
		return err
	}
	m, err := verifyPoint(filepath.Join(dir, "capture"), w.id)
	if err != nil {
		return err
	}
	got, err := digestFile(filepath.Join(dir, "capture/manifest.json"))
	if err != nil {
		return err
	}
	if got != manifestDigest || m.Operation != w.op {
		return errors.New("published point differs from the protected capture")
	}
	return nil
}

func (w *worker) finish(r receipt) error {
	if r.identity != w.id || r.Version != w.version || !snapshotID.MatchString(r.Snapshot) {
		return errors.New("publication receipt does not match the requested operation")
	}
	if err := w.readBack(r.Snapshot, r.Manifest); err != nil {
		return err
	}
	return w.retire(r)
}

// retire removes the local capture only after its complete point is verified.
func (w *worker) retire(r receipt) error {
	local := filepath.Join(w.staging, "capture")
	if present, err := exists(local); err != nil {
		return err
	} else if present {
		var current manifest
		if err = readJSON(filepath.Join(local, "manifest.json"), &current); err != nil {
			return err
		}
		if current.Operation != r.Operation || current.identity != r.identity {
			return errors.New("protected capture belongs to another operation")
		}
		if err = os.RemoveAll(local); err != nil {
			return err
		}
	}
	w.result.Snapshot = r.Snapshot
	w.result.Capture = r.Operation
	return syncDir(w.staging)
}
