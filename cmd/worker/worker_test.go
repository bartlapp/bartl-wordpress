// SPDX-License-Identifier: Apache-2.0
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validConf(extra string) string {
	var b strings.Builder
	b.WriteString("SITE_URL = https://inhalt.example.org/\n")
	for _, k := range saltKeys {
		b.WriteString(k + " = " + strings.Repeat("x", 40) + "\n")
	}
	b.WriteString(extra)
	return b.String()
}

func writeConf(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "wordpress.conf")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadSettingsAcceptsCompleteConfiguration(t *testing.T) {
	s, err := loadSettings(writeConf(t, validConf("ACCESSIBLE_HOSTS = id.example.org, other.example\nOIDC_CLIENT_ID = wordpress\n")))
	if err != nil {
		t.Fatal(err)
	}
	if s.siteURL != "https://inhalt.example.org" {
		t.Fatalf("trailing slash not trimmed: %q", s.siteURL)
	}
	if len(s.hosts) != 2 || s.oidc["OIDC_CLIENT_ID"] != "wordpress" {
		t.Fatalf("unexpected settings: %+v", s)
	}
}

func TestLoadSettingsRejectsUnsafeInput(t *testing.T) {
	cases := map[string]string{
		"unknown key":    validConf("DB_HOST = evil\n"),
		"duplicate key":  validConf("SITE_URL = https://other.example\n"),
		"short salt":     strings.Replace(validConf(""), strings.Repeat("x", 40), "short", 1),
		"missing salt":   "SITE_URL = https://a.example\n",
		"relative url":   strings.Replace(validConf(""), "https://inhalt.example.org/", "inhalt.example.org", 1),
		"query in url":   strings.Replace(validConf(""), "org/", "org/?x=1", 1),
		"no assignment":  validConf("JUSTAKEY\n"),
		"missing siteur": strings.Replace(validConf(""), "SITE_URL = https://inhalt.example.org/\n", "", 1),
	}
	for name, content := range cases {
		if _, err := loadSettings(writeConf(t, content)); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}

func TestPHPLiteralEscapesQuotesAndBackslashes(t *testing.T) {
	got := php(`a'b\c`)
	if got != `'a\'b\\c'` {
		t.Fatalf("unexpected literal %s", got)
	}
}

func TestWPConfigNeverExposesInjectedPHP(t *testing.T) {
	s, err := loadSettings(writeConf(t, validConf("OIDC_CLIENT_SECRET = x'); system('id'); //\n")))
	if err != nil {
		t.Fatal(err)
	}
	w := &worker{runtime: "/run/bartl"}
	cfg := string(w.wpConfig(s, "7.1.4", true))
	if strings.Contains(cfg, "x'); system") {
		t.Fatal("configuration value broke out of its string literal")
	}
	for _, want := range []string{"DISALLOW_FILE_MODS', true", "WP_HTTP_BLOCK_EXTERNAL', true", "DISABLE_WP_CRON', true", "/usr/local/lib/wordpress/7.1.4/"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("wp-config lacks %q", want)
		}
	}
}

func TestTransitionPolicy(t *testing.T) {
	cases := []struct {
		from, to string
		ok       bool
	}{{"7.0.8", "7.0.8", true}, {"7.0.8", "7.1.4", true}, {"7.1.4", "7.0.8", false}, {"6.9.11", "7.1.4", false}}
	for _, c := range cases {
		if transitionAllowed(c.from, c.to) != c.ok {
			t.Errorf("%s -> %s: expected %v", c.from, c.to, c.ok)
		}
	}
}

func newTestWorker(t *testing.T) *worker {
	t.Helper()
	root := t.TempDir()
	w := &worker{id: identity{"inst", "wp"}, data: filepath.Join(root, "data"), staging: filepath.Join(root, "staging"), runtime: filepath.Join(root, "run"), version: "7.1.4", op: "op1"}
	for _, d := range []string{w.data, w.staging, w.runtime, filepath.Join(w.data, ".bartl")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func TestObserveDistinguishesAbsenceStateAndInterruption(t *testing.T) {
	w := newTestWorker(t)
	o, err := w.observe()
	if err != nil || o.exists || o.interrupted {
		t.Fatalf("empty claim: %+v %v", o, err)
	}
	if err = w.beginMutation("initialize"); err != nil {
		t.Fatal(err)
	}
	if o, _ = w.observe(); !o.interrupted {
		t.Fatal("mutation marker not observed")
	}
	for _, d := range []string{w.datadir(), w.uploads()} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.commitState(); err != nil {
		t.Fatal(err)
	}
	if o, err = w.observe(); err != nil || !o.exists || o.state.Version != "7.1.4" {
		t.Fatalf("committed state: %+v %v", o, err)
	}
}

func TestObserveRefusesUnownedData(t *testing.T) {
	w := newTestWorker(t)
	if err := os.MkdirAll(filepath.Join(w.data, "mariadb"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := w.observe(); err == nil {
		t.Fatal("stray datadir must not count as absence")
	}
}

func TestObserveRemovesInterruptedDownloadScratch(t *testing.T) {
	w := newTestWorker(t)
	scratch := filepath.Join(w.data, ".bartl", "restore-old")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := w.observe(); err != nil {
		t.Fatal(err)
	}
	if ok, _ := exists(scratch); ok {
		t.Fatal("scratch download was not removed")
	}
}

func TestObserveRejectsForeignIdentity(t *testing.T) {
	w := newTestWorker(t)
	_ = os.MkdirAll(w.datadir(), 0o700)
	_ = os.MkdirAll(w.uploads(), 0o700)
	if err := atomicJSON(w.statePath(), state{identity{"other", "wp"}, "7.1.4", "op0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.observe(); err == nil {
		t.Fatal("foreign state accepted")
	}
}

func makePoint(t *testing.T, w *worker) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "capture")
	if err := os.MkdirAll(filepath.Join(root, "uploads/2026/11"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "database.sql"), []byte("-- dump\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "uploads/2026/11/plan.txt"), []byte("Montag: Suppe\n"), 0o600)
	members, err := inventory(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicJSON(filepath.Join(root, "manifest.json"), manifest{state{w.id, "7.0.8", "op0"}, manifestFormat, nowUTC(), members}); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestVerifyPointDetectsTampering(t *testing.T) {
	w := newTestWorker(t)
	root := makePoint(t, w)
	if _, err := verifyPoint(root, w.id); err != nil {
		t.Fatalf("intact point rejected: %v", err)
	}
	if _, err := verifyPoint(root, identity{"other", "wp"}); err == nil {
		t.Fatal("point for another identity accepted")
	}
	_ = os.WriteFile(filepath.Join(root, "uploads/2026/11/plan.txt"), []byte("Montag: Eintopf\n"), 0o600)
	if _, err := verifyPoint(root, w.id); err == nil {
		t.Fatal("modified member accepted")
	}
}

func TestVerifyPointToleratesFSGroupPermissionChanges(t *testing.T) {
	w := newTestWorker(t)
	root := makePoint(t, w)
	dir := filepath.Join(root, "uploads/2026")
	file := filepath.Join(root, "uploads/2026/11/plan.txt")
	if err := os.Chmod(dir, 0o2770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyPoint(root, w.id); err != nil {
		t.Fatalf("group permission change rejected a valid point: %v", err)
	}
}

func TestVerifyPointRequiresDatabaseDump(t *testing.T) {
	w := newTestWorker(t)
	root := makePoint(t, w)
	_ = os.Remove(filepath.Join(root, "database.sql"))
	members, _ := inventory(root)
	_ = atomicJSON(filepath.Join(root, "manifest.json"), manifest{state{w.id, "7.0.8", "op0"}, manifestFormat, nowUTC(), members})
	if _, err := verifyPoint(root, w.id); err == nil {
		t.Fatal("point without database dump accepted")
	}
}

func TestCaptureRefusesWithoutConfirmedStop(t *testing.T) {
	w := newTestWorker(t)
	t.Setenv("SOURCE_STOPPED", "")
	if err := w.capture(); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("expected stop requirement, got %v", err)
	}
}

func TestPrepareReportsInterruptedMutationAsMutated(t *testing.T) {
	w := newTestWorker(t)
	w.config = filepath.Dir(writeConf(t, validConf("")))
	if err := w.beginMutation("restore"); err != nil {
		t.Fatal(err)
	}
	w.result = result{}
	if err := w.prepare(); err == nil {
		t.Fatal("prepare continued over an interrupted mutation")
	}
	if !w.result.Mutated {
		t.Fatal("interrupted mutation must be reported as mutated")
	}
}

func TestPrepareRefusesDowngradeBeforeMutation(t *testing.T) {
	w := newTestWorker(t)
	w.config = filepath.Dir(writeConf(t, validConf("")))
	_ = os.MkdirAll(w.datadir(), 0o700)
	_ = os.MkdirAll(w.uploads(), 0o700)
	_ = atomicJSON(w.statePath(), state{w.id, "7.1.4", "op0"})
	w.version = "7.0.8"
	if err := w.prepare(); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected downgrade refusal, got %v", err)
	}
	if ok, _ := exists(w.mutationPath()); ok || w.result.Mutated {
		t.Fatal("downgrade refusal wrote a mutation marker")
	}
}

func TestSelectPointWithoutRepositoryMeansAbsence(t *testing.T) {
	w := newTestWorker(t)
	t.Setenv("RESTIC_REPOSITORY", "")
	p, err := w.selectPoint()
	if err != nil || p != nil {
		t.Fatalf("expected confirmed absence, got %v %v", p, err)
	}
}

func TestOIDCBooleansAreStrictPHPBooleans(t *testing.T) {
	if _, err := loadSettings(writeConf(t, validConf("OIDC_LINK_EXISTING_USERS = no\n"))); err == nil {
		t.Fatal("non-boolean value accepted")
	}
	s, err := loadSettings(writeConf(t, validConf("OIDC_LINK_EXISTING_USERS = false\nFORCE_SSL_ADMIN = true\n")))
	if err != nil {
		t.Fatal(err)
	}
	cfg := string((&worker{runtime: "/run/bartl"}).wpConfig(s, "7.1.4", false))
	if !strings.Contains(cfg, "define('OIDC_LINK_EXISTING_USERS', false);") {
		t.Fatalf("boolean emitted as string:\n%s", cfg)
	}
	if _, err = loadSettings(writeConf(t, validConf("FORCE_SSL_ADMIN = yes\n"))); err == nil {
		t.Fatal("non-boolean FORCE_SSL_ADMIN accepted")
	}
}

func TestPrepareWithoutBootstrapFailsBeforeMutation(t *testing.T) {
	w := newTestWorker(t)
	w.config = filepath.Dir(writeConf(t, validConf("")))
	w.bootstrap = filepath.Join(t.TempDir(), "missing")
	t.Setenv("RESTIC_REPOSITORY", "")
	if err := w.prepare(); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Fatalf("expected bootstrap error, got %v", err)
	}
	if ok, _ := exists(w.mutationPath()); ok || w.result.Mutated {
		t.Fatal("missing bootstrap input marked the claim as mutated")
	}
}

func TestObserveIgnoresInterruptedAtomicWrite(t *testing.T) {
	w := newTestWorker(t)
	if err := os.WriteFile(filepath.Join(w.data, ".bartl", ".write-123"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.observe(); err != nil {
		t.Fatalf("leftover temporary write blocked an empty claim: %v", err)
	}
}
