// Copyright 2026 PayPal Inc.

// This Source Code Form is subject to the terms of the MIT License.
// If a copy of the MIT License was not distributed with this file,
// you can obtain one at https://mit-license.org/.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	vault "github.com/hashicorp/vault/api"
	auth "github.com/hashicorp/vault/api/auth/kubernetes"
	"github.com/honeydipper/honeydipper/v4/pkg/dipper"
	secureexec "github.com/honeydipper/honeydipper/v4/pkg/secure-exec"
	"github.com/op/go-logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePath(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantServer string
		wantMount  string
		wantPath   string
	}{
		{
			name:       "basic path with mount and secret",
			input:      "secret/data/myapp",
			wantServer: "",
			wantMount:  "secret",
			wantPath:   "myapp",
		},
		{
			name:       "path with nested secret",
			input:      "secret/data/myapp/prod",
			wantServer: "",
			wantMount:  "secret",
			wantPath:   "myapp/prod",
		},
		{
			name:       "path without /data/ defaults to secret mount",
			input:      "myapp",
			wantServer: "",
			wantMount:  "secret",
			wantPath:   "myapp",
		},
		{
			name:       "path with server prefix",
			input:      "vault-prod:secret/data/myapp",
			wantServer: "vault-prod",
			wantMount:  "secret",
			wantPath:   "myapp",
		},
		{
			name:       "path with server prefix and different mount",
			input:      "vault-dev:kv/data/myapp/dev",
			wantServer: "vault-dev",
			wantMount:  "kv",
			wantPath:   "myapp/dev",
		},
		{
			name:       "path with server prefix without /data/",
			input:      "vault-staging:myapp",
			wantServer: "vault-staging",
			wantMount:  "secret",
			wantPath:   "myapp",
		},
		{
			name:       "nested path with multiple components",
			input:      "secret/data/db/prod/password",
			wantServer: "",
			wantMount:  "secret",
			wantPath:   "db/prod/password",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotServer, gotMount, gotPath := parsePath(tt.input)
			assert.Equal(t, tt.wantServer, gotServer, "server name mismatch")
			assert.Equal(t, tt.wantMount, gotMount, "mount mismatch")
			assert.Equal(t, tt.wantPath, gotPath, "path mismatch")
		})
	}
}

func TestErrSecretKeyNotFound(t *testing.T) {
	assert.NotNil(t, ErrSecretKeyNotFound)
	assert.Equal(t, "secret key not found in the secret", ErrSecretKeyNotFound.Error())
}

func TestParsePathEdgeCases(t *testing.T) {
	t.Run("empty path defaults to secret mount", func(t *testing.T) {
		server, mount, path := parsePath("")
		assert.Equal(t, "", server)
		assert.Equal(t, "secret", mount)
		assert.Equal(t, "", path)
	})

	t.Run("path with only colon defaults correctly", func(t *testing.T) {
		server, mount, path := parsePath(":")
		assert.Equal(t, "", server)
		assert.Equal(t, "secret", mount)
		assert.Equal(t, "", path)
	})

	t.Run("path with multiple data separators uses first one", func(t *testing.T) {
		server, mount, path := parsePath("secret/data/some/data/path")
		assert.Equal(t, "", server)
		assert.Equal(t, "secret", mount)
		assert.Equal(t, "some/data/path", path)
	})

	t.Run("server with complex path", func(t *testing.T) {
		server, mount, path := parsePath("backup:custom/data/a/b/c")
		assert.Equal(t, "backup", server)
		assert.Equal(t, "custom", mount)
		assert.Equal(t, "a/b/c", path)
	})
}

func TestBuildMetadataListPath(t *testing.T) {
	tests := []struct {
		name     string
		mount    string
		path     string
		wantPath string
	}{
		{
			name:     "empty path",
			mount:    "secret",
			path:     "",
			wantPath: "secret/metadata",
		},
		{
			name:     "simple folder path",
			mount:    "secret",
			path:     "apps",
			wantPath: "secret/metadata/apps",
		},
		{
			name:     "nested folder path",
			mount:    "kv",
			path:     "apps/prod",
			wantPath: "kv/metadata/apps/prod",
		},
		{
			name:     "path with leading slash",
			mount:    "secret",
			path:     "/apps/prod",
			wantPath: "secret/metadata/apps/prod",
		},
		{
			name:     "path with trailing slash",
			mount:    "secret",
			path:     "apps/prod/",
			wantPath: "secret/metadata/apps/prod",
		},
		{
			name:     "path with surrounding slashes",
			mount:    "secret",
			path:     "/apps/prod/",
			wantPath: "secret/metadata/apps/prod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPath := buildMetadataListPath(tt.mount, tt.path)
			assert.Equal(t, tt.wantPath, gotPath)
		})
	}
}

func TestDeleteSecretKey(t *testing.T) {
	t.Run("delete existing key", func(t *testing.T) {
		data := map[string]interface{}{
			"foo": "bar",
			"baz": "qux",
		}

		updated, err := deleteSecretKey(data, "foo")

		assert.NoError(t, err)
		assert.Equal(t, map[string]interface{}{"baz": "qux"}, updated)
	})

	t.Run("delete only key leaves empty map", func(t *testing.T) {
		data := map[string]interface{}{
			"foo": "bar",
		}

		updated, err := deleteSecretKey(data, "foo")

		assert.NoError(t, err)
		assert.Equal(t, map[string]interface{}{}, updated)
	})

	t.Run("delete missing key returns error", func(t *testing.T) {
		data := map[string]interface{}{
			"baz": "qux",
		}

		updated, err := deleteSecretKey(data, "foo")

		assert.Nil(t, updated)
		assert.ErrorIs(t, err, ErrSecretKeyNotFound)
	})
}

func TestGetScopedPrefixes(t *testing.T) {
	t.Setenv("SECRET_PREFIX_ZZZ", "env/zzz")
	t.Setenv("SECRET_PREFIX_ALPHA", "env/alpha")
	t.Setenv("SECRET_PREFIX_MID", "env/mid")
	t.Setenv("UNRELATED_PREFIX_ALPHA", "ignore-me")

	prefixes := getScopedPrefixes()
	assert.Equal(t, []string{"env/alpha", "env/mid", "env/zzz"}, prefixes)
}

func TestExpandScopedQueries(t *testing.T) {
	t.Setenv("SECRET_PREFIX_BETA", "apps/beta")
	t.Setenv("SECRET_PREFIX_ALPHA", "apps/alpha")

	queries := expandScopedQueries("secret/data/{SCOPED}/db#password;secret/data/common/db#password")
	assert.Equal(t,
		[]string{
			"secret/data/apps/alpha/db#password",
			"secret/data/apps/beta/db#password",
			"secret/data/common/db#password",
		},
		queries,
	)
}

// stubVaultAddr is a syntactically valid address for tests that never send a
// request, it only has to satisfy the vault client constructor.
const stubVaultAddr = "http://127.0.0.1:8200"

// captureWarnings routes the dipper logger into a buffer for the duration of the
// test so log messages can be asserted on.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()

	logs := &bytes.Buffer{}
	previousLogger := dipper.Logger
	backend := logging.SetBackend(logging.NewBackendFormatter(
		logging.NewLogBackend(logs, "", 0),
		logging.MustStringFormatter("%{level} %{message}"),
	))
	backend.SetLevel(logging.DEBUG, "")
	dipper.Logger = logging.MustGetLogger("vault-test")

	t.Cleanup(func() {
		dipper.Logger = previousLogger
		logging.Reset()
	})

	return logs
}

// freshTokenSourceWarnings clears the once-per-server warning state before the test
// and restores it afterwards, so warning assertions do not depend on test order.
func freshTokenSourceWarnings(t *testing.T) {
	t.Helper()

	resetTokenSourceWarnings()
	t.Cleanup(resetTokenSourceWarnings)
}

// vaultLoginRecorder keeps what the fake vault received on the kubernetes login
// endpoint.
type vaultLoginRecorder struct {
	lock sync.Mutex
	path string
	jwt  string
	role string
}

func (r *vaultLoginRecorder) snapshot() (string, string, string) {
	r.lock.Lock()
	defer r.lock.Unlock()

	return r.path, r.jwt, r.role
}

// fakeVaultK8sLoginServer stands in for the vault kubernetes auth login endpoint
// and records the JWT the client presented, so the token source resolution can be
// checked end to end without a vault server.
func fakeVaultK8sLoginServer(t *testing.T) (*httptest.Server, *vaultLoginRecorder) {
	t.Helper()

	return fakeVaultK8sLoginServerWithStatus(t, http.StatusOK)
}

// fakeVaultK8sLoginServerWithStatus stands in for the login endpoint and answers
// with status, so a rejected login can be exercised too.
func fakeVaultK8sLoginServerWithStatus(t *testing.T, status int) (*httptest.Server, *vaultLoginRecorder) {
	t.Helper()

	recorder := &vaultLoginRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/auth/kubernetes/login", func(w http.ResponseWriter, req *http.Request) {
		body := struct {
			JWT  string `json:"jwt"`
			Role string `json:"role"`
		}{}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		recorder.lock.Lock()
		recorder.path = req.URL.Path
		recorder.jwt = body.JWT
		recorder.role = body.Role
		recorder.lock.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))

			return
		}

		_, _ = w.Write([]byte(`{"auth":{"client_token":"test-client-token"}}`))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return server, recorder
}

func TestGetVaultConfigK8sTokenSource(t *testing.T) {
	tests := []struct {
		name       string
		serverName string
		options    map[string]interface{}
		env        map[string]string
		wantPath   string
		wantEnv    string
	}{
		{
			name:       "server specific path option",
			serverName: "vault-prod",
			options: map[string]interface{}{
				"data": map[string]interface{}{
					"vault-prod": map[string]interface{}{"k8sTokenPath": "/var/run/secrets/vault/token"},
				},
			},
			wantPath: "/var/run/secrets/vault/token",
		},
		{
			name:     "default path option",
			options:  map[string]interface{}{"data": map[string]interface{}{"k8sTokenPath": "/run/vault/token"}},
			wantPath: "/run/vault/token",
		},
		{
			name:     "path from env",
			env:      map[string]string{"VAULT_K8S_TOKEN_PATH": "/env/vault/token"},
			wantPath: "/env/vault/token",
		},
		{
			name:       "env var name from server specific option",
			serverName: "backup",
			options: map[string]interface{}{
				"data": map[string]interface{}{
					"backup": map[string]interface{}{"k8sTokenEnv": "VAULT_JWT"},
				},
			},
			wantEnv: "VAULT_JWT",
		},
		{
			name:    "env var name from env",
			env:     map[string]string{"VAULT_K8S_TOKEN_ENV": "VAULT_JWT"},
			wantEnv: "VAULT_JWT",
		},
		{
			name:     "option wins over env",
			options:  map[string]interface{}{"data": map[string]interface{}{"k8sTokenPath": "/options/vault/token"}},
			env:      map[string]string{"VAULT_K8S_TOKEN_PATH": "/env/vault/token"},
			wantPath: "/options/vault/token",
		},
		{
			// dipper.GetMapData is a plain path walk: with a server name the generic
			// key is not consulted, so this must NOT pick up the generic
			// data.k8sTokenPath and must fall through to the (cleared) env var.
			name:       "named server does not fall back to the generic option",
			serverName: "vault-prod",
			options: map[string]interface{}{
				"data": map[string]interface{}{"k8sTokenPath": "/generic/vault/token"},
			},
		},
		{
			name: "nothing configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VAULT_K8S_TOKEN_PATH", "")
			t.Setenv("VAULT_K8S_TOKEN_ENV", "")

			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			driver = secureexec.NewDriver("test", "vault")
			driver.Options = tt.options

			cfg := getVaultConfig(tt.serverName)

			assert.Equal(t, tt.wantPath, cfg.k8sTokenPath, "token path mismatch")
			assert.Equal(t, tt.wantEnv, cfg.k8sTokenEnv, "token env var name mismatch")
			assert.Equal(t, tt.serverName, cfg.serverName, "server name mismatch")
		})
	}
}

func TestResolveK8sTokenSource(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "vault-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("file-jwt"), 0o600))

	tests := []struct {
		name        string
		cfg         vaultConfig
		wantKind    string
		wantValue   string
		wantOptions int
	}{
		{
			name:        "path wins when both configured",
			cfg:         vaultConfig{serverName: "vault-prod", k8sTokenPath: tokenFile, k8sTokenEnv: "VAULT_JWT"},
			wantKind:    tokenSourcePath,
			wantValue:   tokenFile,
			wantOptions: 1,
		},
		{
			name:        "path only",
			cfg:         vaultConfig{serverName: "vault-prod", k8sTokenPath: tokenFile},
			wantKind:    tokenSourcePath,
			wantValue:   tokenFile,
			wantOptions: 1,
		},
		{
			name:        "env only",
			cfg:         vaultConfig{serverName: "vault-prod", k8sTokenEnv: "VAULT_JWT"},
			wantKind:    tokenSourceEnv,
			wantValue:   "VAULT_JWT",
			wantOptions: 1,
		},
		{
			// No value at all: the driver does not keep a copy of the library default
			// path, it hands the library nothing and lets it resolve its own default.
			name:        "nothing configured is resolved to zero options",
			wantKind:    tokenSourceDefault,
			wantValue:   "",
			wantOptions: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_ = captureWarnings(t)
			freshTokenSourceWarnings(t)

			source := resolveK8sTokenSource(tt.cfg)

			options, err := source.loginOptions()
			require.NoError(t, err)

			assert.Equal(t, tt.wantKind, source.kind)
			assert.Equal(t, tt.wantValue, source.value)

			if tt.wantOptions == 0 {
				assert.Nil(t, options, "the library default must be selected by passing no login option at all")
			} else {
				assert.Len(t, options, tt.wantOptions)
			}
		})
	}
}

// TestK8sTokenSourceLoginOptionsFileGuard pins the non reading file check. The token
// itself is read by the vault library, but the driver still refuses a file the library
// would quietly turn into an empty token, because that is exactly what makes
// NewKubernetesAuth fall back to its own default and present an apiserver audience
// token to vault.
func TestK8sTokenSourceLoginOptionsFileGuard(t *testing.T) {
	dir := t.TempDir()

	tokenFile := filepath.Join(dir, "vault-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("file-jwt"), 0o600))

	emptyFile := filepath.Join(dir, "empty-token")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o600))

	t.Run("a non empty regular file is handed to the library as a path", func(t *testing.T) {
		options, err := k8sTokenSource{kind: tokenSourcePath, value: tokenFile}.loginOptions()

		require.NoError(t, err)
		assert.Len(t, options, 1, "the library must be given the path and left to read it")
	})

	t.Run("a 0 byte file fails before the library can fall back to its default", func(t *testing.T) {
		options, err := k8sTokenSource{kind: tokenSourcePath, value: emptyFile}.loginOptions()

		require.Error(t, err)
		assert.Nil(t, options, "no option must be built for an unusable file")
		assert.ErrorIs(t, err, errEmptyServiceAccountToken)
		assert.Contains(t, err.Error(), emptyFile, "the error must name the configured path")
	})

	t.Run("a missing file fails instead of reading nothing", func(t *testing.T) {
		missing := filepath.Join(dir, "absent-token")

		options, err := k8sTokenSource{kind: tokenSourcePath, value: missing}.loginOptions()

		require.Error(t, err)
		assert.Nil(t, options)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), missing, "the error must name the configured path")
	})

	t.Run("a directory is not a token file", func(t *testing.T) {
		options, err := k8sTokenSource{kind: tokenSourcePath, value: dir}.loginOptions()

		require.Error(t, err)
		assert.Nil(t, options)
		assert.ErrorIs(t, err, errServiceAccountTokenNotRegular)
		assert.Contains(t, err.Error(), dir, "the error must name the configured path")
	})
}

func TestResolveK8sTokenSourceWarnsWhenBothConfigured(t *testing.T) {
	t.Run("the warning names the server and both knobs", func(t *testing.T) {
		logs := captureWarnings(t)
		freshTokenSourceWarnings(t)

		source := resolveK8sTokenSource(vaultConfig{
			serverName:   "vault-prod",
			k8sTokenPath: "/vault/token",
			k8sTokenEnv:  "VAULT_JWT",
		})

		assert.Equal(t, tokenSourcePath, source.kind, "path must win")
		assert.Equal(t, "/vault/token", source.value)

		logged := logs.String()
		assert.Contains(t, logged, "WARN", "a warning must be logged")
		assert.Contains(t, logged, "vault-prod", "the warning must name the server")
		assert.Contains(t, logged, "/vault/token", "the warning must name the token path")
		assert.Contains(t, logged, "VAULT_JWT", "the warning must name the token env var")
	})

	t.Run("warns once per server, not once per RPC", func(t *testing.T) {
		logs := captureWarnings(t)
		freshTokenSourceWarnings(t)

		cfg := vaultConfig{serverName: "vault-prod", k8sTokenPath: "/vault/token", k8sTokenEnv: "VAULT_JWT"}

		// The configuration is read and the source resolved on every RPC, so this is
		// what one busy driver does.
		for i := 0; i < 5; i++ {
			_ = resolveK8sTokenSource(cfg)
		}

		assert.Equal(t, 1, strings.Count(logs.String(), "sets both"),
			"the both-set warning must be logged once per server, not once per RPC")

		// Another server keeps its own warning.
		_ = resolveK8sTokenSource(vaultConfig{serverName: "backup", k8sTokenPath: "/vault/token", k8sTokenEnv: "VAULT_JWT"})
		assert.Equal(t, 2, strings.Count(logs.String(), "sets both"),
			"every server gets its own warning")
	})

	t.Run("no warning when only one is configured", func(t *testing.T) {
		logs := captureWarnings(t)
		freshTokenSourceWarnings(t)

		for _, cfg := range []vaultConfig{
			{k8sTokenPath: "/vault/token"},
			{k8sTokenEnv: "VAULT_JWT"},
			{},
		} {
			logs.Reset()
			_ = resolveK8sTokenSource(cfg)
			assert.Empty(t, logs.String())
		}
	})
}

func TestCreateVaultClientK8sTokenSource(t *testing.T) {
	dir := t.TempDir()

	tokenFile := filepath.Join(dir, "vault-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("file-jwt"), 0o600))

	newlineFile := filepath.Join(dir, "vault-token-newline")
	require.NoError(t, os.WriteFile(newlineFile, []byte("file-jwt\n"), 0o600))

	tests := []struct {
		name     string
		env      map[string]string
		cfg      vaultConfig
		wantJWT  string
		wantWarn bool
	}{
		{
			// The driver only passes the path, the library does the read, so the token
			// the fake vault receives proves which file the library was pointed at.
			name:    "path is handed to the library which reads the token",
			cfg:     vaultConfig{k8sTokenPath: tokenFile},
			wantJWT: "file-jwt",
		},
		{
			name:    "the library reads the file verbatim, this driver does not trim",
			cfg:     vaultConfig{k8sTokenPath: newlineFile},
			wantJWT: "file-jwt\n",
		},
		{
			name:    "token read from the configured env var",
			env:     map[string]string{"VAULT_TEST_JWT": "env-jwt"},
			cfg:     vaultConfig{k8sTokenEnv: "VAULT_TEST_JWT"},
			wantJWT: "env-jwt",
		},
		{
			name:     "path is used when both are configured",
			env:      map[string]string{"VAULT_TEST_JWT": "env-jwt"},
			cfg:      vaultConfig{k8sTokenPath: tokenFile, k8sTokenEnv: "VAULT_TEST_JWT"},
			wantJWT:  "file-jwt",
			wantWarn: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			server, recorder := fakeVaultK8sLoginServer(t)
			logs := captureWarnings(t)
			freshTokenSourceWarnings(t)

			cfg := tt.cfg
			cfg.serverName = "vault-prod"
			cfg.addr = server.URL
			cfg.k8sRole = "hd"

			client, err := createVaultClient(context.Background(), cfg)

			require.NoError(t, err)
			require.NotNil(t, client)

			path, jwt, role := recorder.snapshot()
			assert.Equal(t, "/v1/auth/kubernetes/login", path)
			assert.Equal(t, tt.wantJWT, jwt, "wrong service account token was presented")
			assert.Equal(t, "hd", role)
			assert.Equal(t, tt.wantWarn, strings.Contains(logs.String(), "sets both"), "unexpected warning")
			assert.NotContains(t, logs.String(), tt.wantJWT, "logs must never contain the token itself")
		})
	}
}

// TestCreateVaultClientK8sTokenRotation pins the property the per RPC construction
// exists for: a projected token that the kubelet rotated is picked up by the next
// call, without a restart and without caching anything.
func TestCreateVaultClientK8sTokenRotation(t *testing.T) {
	freshTokenSourceWarnings(t)

	tokenFile := filepath.Join(t.TempDir(), "vault-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("jwt-1"), 0o600))

	server, recorder := fakeVaultK8sLoginServer(t)
	cfg := vaultConfig{
		serverName:   "vault-prod",
		addr:         server.URL,
		k8sRole:      "hd",
		k8sTokenPath: tokenFile,
	}

	_, err := createVaultClient(context.Background(), cfg)
	require.NoError(t, err)

	_, first, _ := recorder.snapshot()
	assert.Equal(t, "jwt-1", first, "the first RPC must present the token as it is on disk")

	// What the kubelet does to a projected token: swap the content in place.
	require.NoError(t, os.WriteFile(tokenFile, []byte("jwt-2"), 0o600))

	_, err = createVaultClient(context.Background(), cfg)
	require.NoError(t, err)

	_, second, _ := recorder.snapshot()
	assert.Equal(t, "jwt-2", second, "the next RPC must present the rotated token")
}

func TestCreateVaultClientK8sTokenErrors(t *testing.T) {
	t.Run("missing token file returns an error instead of panicking", func(t *testing.T) {
		freshTokenSourceWarnings(t)

		missing := filepath.Join(t.TempDir(), "absent-token")

		var (
			client *vault.Client
			err    error
		)

		assert.NotPanics(t, func() {
			client, err = createVaultClient(context.Background(), vaultConfig{
				serverName:   "vault-prod",
				addr:         stubVaultAddr,
				k8sRole:      "hd",
				k8sTokenPath: missing,
			})
		})

		require.Error(t, err)
		assert.Nil(t, client)
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), `vault server "vault-prod"`, "the error must name the server")
		assert.Contains(t, err.Error(), missing, "the error must name the resolved token path")
		assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")
	})

	t.Run("empty token file is an error, never a silent fallback to the default path", func(t *testing.T) {
		freshTokenSourceWarnings(t)

		empty := filepath.Join(t.TempDir(), "empty-token")
		require.NoError(t, os.WriteFile(empty, nil, 0o600))

		server, recorder := fakeVaultK8sLoginServer(t)

		client, err := createVaultClient(context.Background(), vaultConfig{
			serverName:   "vault-prod",
			addr:         server.URL,
			k8sRole:      "hd",
			k8sTokenPath: empty,
		})

		require.Error(t, err)
		assert.Nil(t, client)
		assert.ErrorIs(t, err, errEmptyServiceAccountToken)
		assert.Contains(t, err.Error(), `vault server "vault-prod"`, "the error must name the server")
		assert.Contains(t, err.Error(), empty, "the error must name the configured path")
		assert.Contains(t, err.Error(), "is empty", "the error must say the file holds no token")
		assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")

		// Nothing must have been sent to vault: the library's default path must not
		// be presented in place of the empty configured file.
		_, jwt, _ := recorder.snapshot()
		assert.Empty(t, jwt, "no login must be attempted with a token from another source")
	})

	t.Run("token path that is not a regular file is an error", func(t *testing.T) {
		freshTokenSourceWarnings(t)

		dir := t.TempDir()

		client, err := createVaultClient(context.Background(), vaultConfig{
			serverName:   "vault-prod",
			addr:         stubVaultAddr,
			k8sRole:      "hd",
			k8sTokenPath: dir,
		})

		require.Error(t, err)
		assert.Nil(t, client)
		assert.ErrorIs(t, err, errServiceAccountTokenNotRegular)
		assert.Contains(t, err.Error(), dir, "the error must name the configured path")
		assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")
	})

	t.Run("empty token env var is rejected by the library, naming the variable", func(t *testing.T) {
		freshTokenSourceWarnings(t)

		t.Setenv("VAULT_TEST_EMPTY_JWT", "")

		server, recorder := fakeVaultK8sLoginServer(t)

		client, err := createVaultClient(context.Background(), vaultConfig{
			serverName:  "backup",
			addr:        server.URL,
			k8sRole:     "hd",
			k8sTokenEnv: "VAULT_TEST_EMPTY_JWT",
		})

		require.Error(t, err)
		assert.Nil(t, client)
		assert.Contains(t, err.Error(), `vault server "backup"`, "the error must name the server")
		assert.Contains(t, err.Error(), "VAULT_TEST_EMPTY_JWT", "the error must name the env var")
		assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")

		_, jwt, _ := recorder.snapshot()
		assert.Empty(t, jwt, "no login must be attempted with an empty env var")
	})

	t.Run("no configuration keeps the library default path", func(t *testing.T) {
		freshTokenSourceWarnings(t)

		// With neither knob set the driver passes no login option at all, so the
		// hashicorp library resolves its own default token. This driver deliberately
		// keeps no copy of the upstream default path, so this test cannot relocate it
		// either: the environment decides which branch runs and both are strict. A CI
		// worker has no projected token and exercises the library error, a pod running
		// as a service account exercises the login.
		probe, probeErr := auth.NewKubernetesAuth("hd")
		if probeErr != nil {
			t.Logf("the library has no default token here, asserting its error: %v", probeErr)

			client, err := createVaultClient(context.Background(), vaultConfig{
				serverName: "vault-prod",
				addr:       stubVaultAddr,
				k8sRole:    "hd",
			})

			require.Error(t, err, "a missing default token must surface as an error")
			assert.Nil(t, client)
			assert.Contains(t, err.Error(), `vault server "vault-prod"`, "the error must name the server")
			assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")
			assert.Contains(t, err.Error(), "library default service account token",
				"the error must name the token source")
			assert.Contains(t, err.Error(), "error reading service account token from default location",
				"the message must come from the library, not from a copy of its default path")

			return
		}

		t.Logf("the library resolved a default token here, asserting it is what vault receives")

		server, recorder := fakeVaultK8sLoginServer(t)

		client, err := createVaultClient(context.Background(), vaultConfig{
			serverName: "vault-prod",
			addr:       server.URL,
			k8sRole:    "hd",
		})
		require.NoError(t, err)
		require.NotNil(t, client)

		_, presented, _ := recorder.snapshot()
		require.NotEmpty(t, presented, "this branch must prove that a token was presented")

		// Logging in the zero option method the library built on its own must present
		// the very same token. The comparison is against the library, never against a
		// copy of the upstream path.
		_, err = client.Auth().Login(context.Background(), probe)
		require.NoError(t, err)

		_, probed, _ := recorder.snapshot()
		assert.Equal(t, probed, presented, "the library default token must be the one presented")
	})
}

func TestCreateVaultClientK8sLoginRejected(t *testing.T) {
	freshTokenSourceWarnings(t)

	tokenFile := filepath.Join(t.TempDir(), "vault-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("rejected-jwt"), 0o600))

	server, recorder := fakeVaultK8sLoginServerWithStatus(t, http.StatusForbidden)

	var (
		client *vault.Client
		err    error
	)

	assert.NotPanics(t, func() {
		client, err = createVaultClient(context.Background(), vaultConfig{
			serverName:   "vault-prod",
			addr:         server.URL,
			k8sRole:      "hd",
			k8sTokenPath: tokenFile,
		})
	}, "a rejected login must be returned, not panicked")

	require.Error(t, err, "a rejected login must surface as an error")
	assert.Nil(t, client)
	assert.Contains(t, err.Error(), `vault server "vault-prod"`, "the error must name the server")
	assert.Contains(t, err.Error(), `role "hd"`, "the error must name the role")
	assert.Contains(t, err.Error(), `token file "`+tokenFile+`"`, "the error must name the resolved source")
	assert.Contains(t, err.Error(), "failed to log in", "the error must say the login failed")
	assert.NotContains(t, err.Error(), "rejected-jwt", "the error must never contain the token itself")

	_, jwt, role := recorder.snapshot()
	assert.Equal(t, "rejected-jwt", jwt, "the configured token must have been presented")
	assert.Equal(t, "hd", role)
}

func TestCreateVaultClientStaticTokenUnchanged(t *testing.T) {
	client, err := createVaultClient(context.Background(), vaultConfig{
		addr:  stubVaultAddr,
		token: "static-token",
	})

	require.NoError(t, err)
	require.NotNil(t, client)
	assert.Equal(t, "static-token", client.Token())
}
