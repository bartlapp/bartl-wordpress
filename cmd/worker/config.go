// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Image layout. Core releases and the shared content tree are read-only image
// content; uploads resolve through an image symlink to the owned claim.
const (
	coreRoot    = "/usr/local/lib/wordpress"
	contentRoot = "/usr/local/share/wordpress/content"
	wpCLI       = "/usr/local/lib/wp-cli/wp-cli.phar"
	socketName  = "mysqld.sock"
	database    = "wordpress"
	dbUser      = "wordpress"
)

var saltKeys = []string{"AUTH_KEY", "SECURE_AUTH_KEY", "LOGGED_IN_KEY", "NONCE_KEY", "AUTH_SALT", "SECURE_AUTH_SALT", "LOGGED_IN_SALT", "NONCE_SALT"}

// oidcKeys are the documented constants of OpenID Connect Generic Client 3.11.3.
// Supplying them as constants keeps client secrets out of the database and
// therefore out of recovery points.
// oidcBooleans are emitted as PHP booleans: the string 'false' is truthy.
var oidcBooleans = map[string]bool{
	"OIDC_ENFORCE_PRIVACY": true, "OIDC_CREATE_IF_DOES_NOT_EXIST": true, "OIDC_LINK_EXISTING_USERS": true,
	"OIDC_REDIRECT_USER_BACK": true, "OIDC_REDIRECT_ON_LOGOUT": true,
}

var oidcKeys = map[string]bool{
	"OIDC_LOGIN_TYPE": true, "OIDC_CLIENT_ID": true, "OIDC_CLIENT_SECRET": true, "OIDC_CLIENT_SCOPE": true,
	"OIDC_ENDPOINT_LOGIN_URL": true, "OIDC_ENDPOINT_USERINFO_URL": true, "OIDC_ENDPOINT_TOKEN_URL": true,
	"OIDC_ENDPOINT_LOGOUT_URL": true, "OIDC_ENFORCE_PRIVACY": true, "OIDC_CREATE_IF_DOES_NOT_EXIST": true,
	"OIDC_LINK_EXISTING_USERS": true, "OIDC_REDIRECT_USER_BACK": true, "OIDC_REDIRECT_ON_LOGOUT": true,
}

// settings is the validated target configuration from wordpress.conf.
type settings struct {
	siteURL    string
	salts      map[string]string
	hosts      []string
	oidc       map[string]string
	forceAdmin bool
}

// loadSettings reads single-line "KEY = value" settings. It accepts only known
// keys so the configuration cannot inject PHP or redirect owned paths.
func loadSettings(path string) (settings, error) {
	s := settings{salts: map[string]string{}, oidc: map[string]string{}}
	f, err := os.Open(path)
	if err != nil {
		return s, fmt.Errorf("configuration unavailable: %w", err)
	}
	defer f.Close()
	seen := map[string]bool{}
	scan := bufio.NewScanner(f)
	for n := 1; scan.Scan(); n++ {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" {
			return s, fmt.Errorf("configuration line %d is not KEY = value", n)
		}
		if seen[key] {
			return s, fmt.Errorf("duplicate configuration key %s", key)
		}
		seen[key] = true
		if strings.ContainsAny(value, "\x00\r\n") {
			return s, fmt.Errorf("configuration value for %s contains control characters", key)
		}
		if err = s.set(key, value); err != nil {
			return s, err
		}
	}
	if err = scan.Err(); err != nil {
		return s, err
	}
	return s, s.complete()
}

func (s *settings) set(key, value string) error {
	switch {
	case key == "SITE_URL":
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("SITE_URL must be an absolute http(s) URL without query")
		}
		s.siteURL = strings.TrimRight(value, "/")
	case key == "ACCESSIBLE_HOSTS":
		for _, h := range strings.Split(value, ",") {
			if h = strings.TrimSpace(h); h != "" {
				s.hosts = append(s.hosts, h)
			}
		}
	case key == "FORCE_SSL_ADMIN":
		b, err := strictBool(key, value)
		s.forceAdmin = b
		return err
	case oidcBooleans[key]:
		if _, err := strictBool(key, value); err != nil {
			return err
		}
		s.oidc[key] = value
	case oidcKeys[key]:
		s.oidc[key] = value
	default:
		for _, k := range saltKeys {
			if key == k {
				if len(value) < 32 {
					return fmt.Errorf("%s must have at least 32 characters", key)
				}
				s.salts[key] = value
				return nil
			}
		}
		return fmt.Errorf("unsupported configuration key %s", key)
	}
	return nil
}

func strictBool(key, value string) (bool, error) {
	switch value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false", key)
}

func (s *settings) complete() error {
	if s.siteURL == "" {
		return errors.New("SITE_URL is required")
	}
	for _, k := range saltKeys {
		if s.salts[k] == "" {
			return fmt.Errorf("%s is required; preserve salts independently of the recovery point", k)
		}
	}
	return nil
}

// php renders a value as a single-quoted PHP string literal.
func php(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// wpConfig renders the runtime configuration that the image's wp-config.php
// shim requires before loading wp-settings.php. wp-cli parses that shim and
// needs the wp-settings.php require to appear literally there. isolated
// disables WP-Cron for finite Jobs so no scheduled task runs outside serving.
func (w *worker) wpConfig(s settings, version string, isolated bool) []byte {
	var b strings.Builder
	def := func(k, v string) { fmt.Fprintf(&b, "define(%s, %s);\n", php(k), v) }
	b.WriteString("<?php\n// Generated by wordpress-worker; changes are overwritten.\n")
	def("DB_NAME", php(database))
	def("DB_USER", php(dbUser))
	def("DB_PASSWORD", php(""))
	def("DB_HOST", php("localhost:"+filepath.Join(w.runtime, socketName)))
	def("DB_CHARSET", php("utf8mb4"))
	def("DB_COLLATE", php(""))
	b.WriteString("$table_prefix = 'wp_';\n")
	def("WP_HOME", php(s.siteURL))
	def("WP_SITEURL", php(s.siteURL))
	for _, k := range saltKeys {
		def(k, php(s.salts[k]))
	}
	def("WP_CONTENT_DIR", php(contentRoot))
	def("WP_CONTENT_URL", php(s.siteURL+"/wp-content"))
	def("DISALLOW_FILE_MODS", "true")
	def("DISALLOW_FILE_EDIT", "true")
	def("AUTOMATIC_UPDATER_DISABLED", "true")
	def("WP_AUTO_UPDATE_CORE", "false")
	def("WP_HTTP_BLOCK_EXTERNAL", "true")
	def("WP_ACCESSIBLE_HOSTS", php(strings.Join(s.hosts, ",")))
	def("DISABLE_WP_CRON", fmt.Sprint(isolated))
	def("FORCE_SSL_ADMIN", fmt.Sprint(s.forceAdmin))
	def("WP_ENVIRONMENT_TYPE", php("production"))
	def("WP_DEBUG", "false")
	keys := make([]string, 0, len(s.oidc))
	for k := range s.oidc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if oidcBooleans[k] {
			def(k, s.oidc[k])
			continue
		}
		def(k, php(s.oidc[k]))
	}
	// TLS terminates at the ingress; NetworkPolicy admits only ingress traffic.
	b.WriteString("if (($_SERVER['HTTP_X_FORWARDED_PROTO'] ?? '') === 'https') { $_SERVER['HTTPS'] = 'on'; }\n")
	// wp-load.php defines ABSPATH for web requests; wp-cli does not.
	fmt.Fprintf(&b, "if (!defined('ABSPATH')) { define('ABSPATH', %s); }\n", php(filepath.Join(coreRoot, version)+"/"))
	return []byte(b.String())
}

func (w *worker) mariadbConfig() []byte {
	return []byte(fmt.Sprintf(`[mariadbd]
datadir = %s
socket = %s
pid-file = %s
skip-networking
skip-name-resolve
local-infile = 0
secure-file-priv = %s
character-set-server = utf8mb4
collation-server = utf8mb4_unicode_ci
innodb_buffer_pool_size = 128M
log-error = /dev/stderr

[client]
socket = %s
`, w.datadir(), filepath.Join(w.runtime, socketName), filepath.Join(w.runtime, "mysqld.pid"), filepath.Join(w.runtime, "no-files"), filepath.Join(w.runtime, socketName)))
}

func (w *worker) apacheConfig(version string) []byte {
	return []byte(fmt.Sprintf(`ServerRoot /etc/apache2
ServerName localhost
Listen 8080
PidFile %[1]s/apache.pid
DefaultRuntimeDir %[1]s
Mutex posixsem
User #1000
Group #1000
LoadModule mpm_prefork_module /usr/lib/apache2/modules/mod_mpm_prefork.so
LoadModule authz_core_module /usr/lib/apache2/modules/mod_authz_core.so
LoadModule mime_module /usr/lib/apache2/modules/mod_mime.so
LoadModule dir_module /usr/lib/apache2/modules/mod_dir.so
LoadModule alias_module /usr/lib/apache2/modules/mod_alias.so
LoadModule rewrite_module /usr/lib/apache2/modules/mod_rewrite.so
LoadModule php_module /usr/lib/apache2/modules/libphp8.4.so
TypesConfig /etc/mime.types
ErrorLog /dev/stderr
LogFormat "%%h %%t \"%%r\" %%>s %%b" common
CustomLog /dev/stdout common
DirectoryIndex index.php
StartServers 2
MaxRequestWorkers 20
<FilesMatch "\.php$">
  SetHandler application/x-httpd-php
</FilesMatch>
DocumentRoot %[2]s
Alias /wp-content %[3]s
<Directory />
  AllowOverride None
  Require all denied
</Directory>
<Directory %[2]s>
  Require all granted
  RewriteEngine On
  RewriteBase /
  RewriteRule ^index\.php$ - [L]
  RewriteCond %%{REQUEST_FILENAME} !-f
  RewriteCond %%{REQUEST_FILENAME} !-d
  RewriteRule . /index.php [L]
</Directory>
<Directory %[3]s>
  Require all granted
</Directory>
<Directory %[3]s/uploads>
  <FilesMatch "\.(php|phtml|phar)$">
    Require all denied
  </FilesMatch>
  php_admin_flag engine off
</Directory>
<Files "wp-config.php">
  Require all denied
</Files>
<Files "xmlrpc.php">
  Require all denied
</Files>
`, w.runtime, filepath.Join(coreRoot, version), contentRoot))
}

// writeRuntime renders configuration into the per-Pod runtime directory.
func (w *worker) writeRuntime(s settings, version string, isolated bool) error {
	files := map[string][]byte{
		"wp-config.php": w.wpConfig(s, version, isolated),
		"my.cnf":        w.mariadbConfig(),
		"apache.conf":   w.apacheConfig(version),
	}
	// An empty directory confines server-side file import and export.
	if err := os.MkdirAll(filepath.Join(w.runtime, "no-files"), 0o700); err != nil {
		return err
	}
	for name, content := range files {
		if err := atomicFile(filepath.Join(w.runtime, name), content, 0o600); err != nil {
			return err
		}
	}
	return nil
}
