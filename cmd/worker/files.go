// SPDX-License-Identifier: Apache-2.0
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

type member struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// manifest identifies one complete recovery point: a native SQL dump of the
// owned database and the owned uploads tree, captured at the same moment.
type manifest struct {
	state
	Format   int       `json:"format"`
	Captured time.Time `json:"captured"`
	Members  []member  `json:"members"`
}

const manifestFormat = 1

// inventory lists every member below root except the manifest itself.
// Symlinks and special files are refused: uploads are plain files.
func inventory(root string) ([]member, error) {
	var members []member
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || rel == "manifest.json" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// Record type and owner permissions only: Kubernetes fsGroup handling
		// legitimately changes group bits and setgid when a claim is mounted.
		m := member{Path: filepath.ToSlash(rel), Mode: uint32(info.Mode() & (fs.ModeType | 0o700))}
		switch {
		case info.IsDir():
		case info.Mode().IsRegular():
			if m.Size, m.SHA256, err = hashFile(path); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported filesystem member %s", rel)
		}
		members = append(members, m)
		return nil
	})
	return members, err
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

// copyTree copies regular files and directories, refusing anything else.
// Destination files must not exist, so a copy never overwrites state.
func copyTree(source, target string) error {
	if err := os.MkdirAll(target, 0o750); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil || rel == "." {
			return err
		}
		dest := filepath.Join(target, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			return os.MkdirAll(dest, 0o750)
		case info.Mode().IsRegular():
			return copyFile(path, dest, info)
		default:
			return fmt.Errorf("unsupported filesystem member %s", rel)
		}
	})
}

func copyFile(src, dest string, info fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Chtimes(dest, info.ModTime(), info.ModTime())
}

// verifyPoint checks identity, release and every member checksum. Integrity
// does not prove consistency; consistency comes from the stopped capture.
func verifyPoint(root string, id identity) (manifest, error) {
	var m manifest
	if err := readJSON(filepath.Join(root, "manifest.json"), &m); err != nil {
		return m, err
	}
	if m.Format != manifestFormat || m.identity != id || !supported(m.Version) || m.Operation == "" {
		return m, errors.New("recovery point metadata does not match this installation")
	}
	actual, err := inventory(root)
	if err != nil {
		return m, err
	}
	if !reflect.DeepEqual(actual, m.Members) {
		return m, errors.New("recovery point inventory or checksum mismatch")
	}
	for _, required := range []string{"database.sql", "uploads"} {
		if ok, err := exists(filepath.Join(root, required)); err != nil || !ok {
			return m, fmt.Errorf("recovery point lacks %s", required)
		}
	}
	return m, nil
}

func digestFile(path string) (string, error) {
	_, sum, err := hashFile(path)
	return sum, err
}

func isScratch(name string) bool {
	return strings.HasPrefix(name, "restore-") || strings.HasPrefix(name, ".write-")
}

func nowUTC() time.Time { return time.Now().UTC() }
