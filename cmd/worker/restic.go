// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

const (
	tagData     = "bartl-wordpress-data"
	tagComplete = "bartl-wordpress-complete"
)

var snapshotID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type snapshot struct {
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
}

// recoveryPoint is a downloaded and verified complete point awaiting restore.
type recoveryPoint struct {
	root     string
	snapshot string
	manifest manifest
	cleanup  func()
}

func (w *worker) identityTag() string {
	b, _ := json.Marshal(w.id)
	sum := sha256.Sum256(b)
	return "identity-" + hex.EncodeToString(sum[:])
}

// resticCommand passes only Restic's own inputs; nothing else from the Job
// environment reaches the client.
func (w *worker) resticCommand(dir string, args ...string) *exec.Cmd {
	options := []string{"--retry-lock", "2m"}
	if _, err := os.Stat("/backup/ca.crt"); err == nil {
		options = append(options, "--cacert", "/backup/ca.crt")
	}
	cmd := exec.Command("restic", append(options, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "TMPDIR=/tmp", "RESTIC_CACHE_DIR=/tmp/restic-cache"}
	for _, key := range []string{"RESTIC_REPOSITORY", "RESTIC_PASSWORD_FILE", "RESTIC_REST_USERNAME", "RESTIC_REST_PASSWORD"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.Stderr = os.Stderr
	return cmd
}

type diagnostics struct {
	io.Writer
	written bool
}

func (d *diagnostics) Write(p []byte) (int, error) {
	d.written = d.written || len(p) != 0
	return d.Writer.Write(p)
}

// lookupSnapshots requires a clean exit and a clean diagnostic channel: Restic
// 0.19.1 can report listing errors on stderr while exiting zero.
func lookupSnapshots(cmd *exec.Cmd) ([]snapshot, error) {
	d := &diagnostics{Writer: os.Stderr}
	cmd.Stderr = d
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("restic snapshots failed: %w", err)
	}
	if d.written {
		return nil, errors.New("restic snapshots reported diagnostics; lookup is incomplete")
	}
	var points []snapshot
	if err = json.Unmarshal(out, &points); err != nil {
		return nil, err
	}
	return points, nil
}

// selectPoint returns the latest complete point for this identity, nil when no
// repository is configured or none exists. Any failure is an error.
func (w *worker) selectPoint() (*recoveryPoint, error) {
	if os.Getenv("RESTIC_REPOSITORY") == "" {
		return nil, nil
	}
	points, err := lookupSnapshots(w.resticCommand("/", "snapshots", "--json", "--tag", tagComplete+","+w.identityTag()))
	if err != nil {
		return nil, err
	}
	if len(points) == 0 {
		return nil, nil
	}
	sort.Slice(points, func(i, j int) bool {
		if points[i].Time.Equal(points[j].Time) {
			return points[i].ID > points[j].ID
		}
		return points[i].Time.After(points[j].Time)
	})
	selected := points[0]
	scratch := filepath.Join(w.data, ".bartl", "restore-"+w.op)
	if err = os.Mkdir(scratch, 0o700); err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(scratch) }
	// No fallback to an older point: a damaged latest point fails visibly.
	if err = w.restoreSnapshot(selected.ID, scratch); err != nil {
		cleanup()
		return nil, err
	}
	root := filepath.Join(scratch, "capture")
	m, err := verifyPoint(root, w.id)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &recoveryPoint{root: root, snapshot: selected.ID, manifest: m, cleanup: cleanup}, nil
}

func (w *worker) restoreSnapshot(id, target string) error {
	if !snapshotID.MatchString(id) {
		return errors.New("invalid Restic snapshot identity")
	}
	if err := w.resticCommand("/", "restore", id, "--target", target, "--verify").Run(); err != nil {
		return fmt.Errorf("restic restore failed: %w", err)
	}
	return nil
}

// backup publishes path below dir and returns the snapshot ID from the summary.
func (w *worker) backup(dir, path, tag string) (string, error) {
	cmd := w.resticCommand(dir, "backup", "--json", "--host", "bartl-wordpress", "--tag", tag+","+w.identityTag(), path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = cmd.Start(); err != nil {
		return "", err
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), 1024*1024)
	id := ""
	for scan.Scan() {
		var event struct {
			Type string `json:"message_type"`
			ID   string `json:"snapshot_id"`
		}
		if err = json.Unmarshal(scan.Bytes(), &event); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return "", err
		}
		if event.Type == "summary" {
			id = event.ID
		}
	}
	scanErr := scan.Err()
	if err = cmd.Wait(); err != nil {
		return "", fmt.Errorf("restic backup: %w", err)
	}
	if scanErr != nil {
		return "", scanErr
	}
	if !snapshotID.MatchString(id) {
		return "", errors.New("restic backup returned no complete snapshot ID")
	}
	return id, nil
}
