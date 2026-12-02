// Copyright 2026 PayPal Inc.

// This Source Code Form is subject to the terms of the MIT License.
// If a copy of the MIT License was not distributed with this file,
// you can obtain one at https://mit-license.org/.

// Package hd-driver-vault enables Honeydipper to use secrets stored in Hashicorp Vault.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	vault "github.com/hashicorp/vault/api"
	approle "github.com/hashicorp/vault/api/auth/approle"
	auth "github.com/hashicorp/vault/api/auth/kubernetes"
	"github.com/honeydipper/honeydipper/v4/pkg/dipper"
	secureexec "github.com/honeydipper/honeydipper/v4/pkg/secure-exec"
)

// ErrSecretKeyNotFound means the secret is found but the key is not found.
var ErrSecretKeyNotFound = errors.New("secret key not found in the secret")

// errEmptyServiceAccountToken means the configured service account token file
// exists but holds no token at all. Such a file must not be handed to the vault
// library as an empty token, see checkServiceAccountTokenFile.
var errEmptyServiceAccountToken = errors.New("the service account token file is empty")

// errServiceAccountTokenNotRegular means the configured service account token path
// does not point at a regular file, see checkServiceAccountTokenFile.
var errServiceAccountTokenNotRegular = errors.New("the service account token path is not a regular file")

const (
	scopedPlaceholder = "{SCOPED}"
	scopedPrefixEnv   = "SECRET_PREFIX_"
)

// defaultServerName is used in messages when the config is not server specific.
const defaultServerName = "default"

// Kinds of resolved service account token sources.
const (
	tokenSourcePath    = "path"
	tokenSourceEnv     = "env"
	tokenSourceDefault = "default"
)

// vaultConfig holds vault connection configuration.
type vaultConfig struct {
	serverName  string
	addr        string
	token       string
	k8sRole     string
	appRoleID   string
	appSecretID string

	// k8sTokenPath is the file that holds the service account JWT used for the
	// kubernetes auth login. k8sTokenEnv is the NAME of an environment variable
	// that holds that JWT. Configure at most one of them; see
	// resolveK8sTokenSource for the precedence.
	k8sTokenPath string
	k8sTokenEnv  string
}

// describeServer returns a human readable identifier for the configured server.
func (c vaultConfig) describeServer() string {
	name := c.serverName
	if name == "" {
		name = defaultServerName
	}

	return fmt.Sprintf("vault server %q", name)
}

// tokenSourceWarned remembers which servers have already been warned about setting
// both k8sTokenPath and k8sTokenEnv. The configuration is read and the token source
// resolved on every RPC, so without this the very same warning would be logged on
// every single call.
var (
	tokenSourceWarnMu sync.Mutex
	tokenSourceWarned = map[string]struct{}{}
)

// warnTokenSourceConflictOnce logs the "both knobs are set" warning once per
// server.
func warnTokenSourceConflictOnce(cfg vaultConfig) {
	if dipper.Logger == nil {
		return
	}

	server := cfg.describeServer()

	tokenSourceWarnMu.Lock()
	_, warned := tokenSourceWarned[server]
	tokenSourceWarned[server] = struct{}{}
	tokenSourceWarnMu.Unlock()

	if warned {
		return
	}

	dipper.Logger.Warningf(
		"%s sets both k8sTokenPath (%q) and k8sTokenEnv (%q), using k8sTokenPath; unset one of them",
		server, cfg.k8sTokenPath, cfg.k8sTokenEnv,
	)
}

// resetTokenSourceWarnings forgets the already warned servers. It exists so tests
// do not depend on each other, production code never calls it.
func resetTokenSourceWarnings() {
	tokenSourceWarnMu.Lock()
	tokenSourceWarned = map[string]struct{}{}
	tokenSourceWarnMu.Unlock()
}

// k8sTokenSource is the resolved location of the service account JWT used for the
// kubernetes auth login. kind is one of the tokenSource* constants, value is the file
// path or the environment variable name, and is empty for the library default, whose
// location this driver deliberately does not know.
type k8sTokenSource struct {
	kind  string
	value string
}

// describe renders the source for error messages. It names where the token is
// expected to be found and never the token itself.
func (s k8sTokenSource) describe() string {
	switch s.kind {
	case tokenSourcePath:
		return fmt.Sprintf("token file %q", s.value)
	case tokenSourceEnv:
		return fmt.Sprintf("token env var %q", s.value)
	default:
		return "library default service account token"
	}
}

// loginOptions converts the resolved source into the kubernetes auth login options.
//
// A configured source is translated into the hashicorp library's own option, so the
// token is read by upstream code and any upstream change to where or how it is read
// is inherited instead of being duplicated here. For the library default no option is
// passed at all, so the library resolves its own default exactly as it did before
// these knobs existed; its error message covers the case where there is no such token.
//
// The configured file is only stat'ed here, never read. WithServiceAccountTokenPath
// accepts a 0 byte file without an error: it sets the token field to "" and the
// NewKubernetesAuth gate that reads the default path while that field is empty then
// kicks in, so a momentarily empty projected token file would make the driver present
// the apiserver audience token to vault while the resolution above still named the
// configured path. A stat costs nothing, keeps the reading in the library, and turns
// that into an error naming what actually failed.
func (s k8sTokenSource) loginOptions() ([]auth.LoginOption, error) {
	switch s.kind {
	case tokenSourcePath:
		if err := checkServiceAccountTokenFile(s.value); err != nil {
			return nil, err
		}

		return []auth.LoginOption{auth.WithServiceAccountTokenPath(s.value)}, nil
	case tokenSourceEnv:
		return []auth.LoginOption{auth.WithServiceAccountTokenEnv(s.value)}, nil
	default:
		return nil, nil
	}
}

// checkServiceAccountTokenFile verifies that path is an existing regular file with
// something in it, without reading the token. It exists only to close the 0 byte hole
// described in loginOptions; the read itself stays in the vault library.
func checkServiceAccountTokenFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("unable to stat the service account token file: %w", err)
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q", errServiceAccountTokenNotRegular, path)
	}

	if info.Size() == 0 {
		return fmt.Errorf("%w: %q", errEmptyServiceAccountToken, path)
	}

	return nil
}

// resolveK8sTokenSource applies the precedence k8sTokenPath -> k8sTokenEnv ->
// library default.
//
// WithServiceAccountTokenPath and WithServiceAccountTokenEnv both end up writing the
// same KubernetesAuth field, and the library only falls back to its own default while
// that field is still empty, so handing the library more than one option would make
// the last variadic option silently win. Resolving the choice here keeps it explicit
// and lets us warn when both knobs are set; the warning is throttled to once per
// server because this runs on every RPC.
func resolveK8sTokenSource(cfg vaultConfig) k8sTokenSource {
	switch {
	case cfg.k8sTokenPath != "" && cfg.k8sTokenEnv != "":
		warnTokenSourceConflictOnce(cfg)

		return k8sTokenSource{kind: tokenSourcePath, value: cfg.k8sTokenPath}
	case cfg.k8sTokenPath != "":
		return k8sTokenSource{kind: tokenSourcePath, value: cfg.k8sTokenPath}
	case cfg.k8sTokenEnv != "":
		return k8sTokenSource{kind: tokenSourceEnv, value: cfg.k8sTokenEnv}
	default:
		return k8sTokenSource{kind: tokenSourceDefault}
	}
}

// getVaultConfig retrieves vault configuration from driver options or environment
// variables.
//
// A key is looked up in exactly one option location, and serverName picks it: with a
// server name the location is "data.<serverName>.<key>", otherwise "data.<key>".
// The two are not chained; dipper.GetMapData is a plain path walk over the staged
// configuration, so "data.<key>" is never consulted when a server name is given.
// When that option is missing or empty, the key's environment variable is used:
//
//	key                option                             env
//	addr               data[.<server>].addr               VAULT_ADDR
//	token              data[.<server>].token              VAULT_TOKEN
//	k8sRole            data[.<server>].k8sRole            VAULT_K8S_ROLE
//	k8sTokenPath       data[.<server>].k8sTokenPath       VAULT_K8S_TOKEN_PATH
//	k8sTokenEnv        data[.<server>].k8sTokenEnv        VAULT_K8S_TOKEN_ENV
//	approle.role_id    data[.<server>].approle.role_id    VAULT_ROLE_ID
//	approle.secret_id  data[.<server>].approle.secret_id  VAULT_SECRET_ID
//
// So an operator using named servers (paths like "vault1:secret/data/app") has to
// configure data.vault1.*, a bare data.k8sTokenPath only covers the unnamed server.
//
// k8sTokenPath and k8sTokenEnv exist so a pod can keep a vault audience token
// somewhere other than the hashicorp library's own default service account token
// path. Set only one of them: when both are configured k8sTokenPath wins and a
// warning is logged once per server. When neither is set no login option is passed
// at all, so the library resolves its own default exactly as it did before.
func getVaultConfig(serverName string) vaultConfig {
	cfg := vaultConfig{serverName: serverName}
	keyPrefix := "data."
	if serverName != "" {
		keyPrefix = "data." + serverName + "."
	}

	cfg.addr, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"addr")
	if cfg.addr == "" {
		cfg.addr = os.Getenv("VAULT_ADDR")
	}

	cfg.token, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"token")
	if cfg.token == "" {
		cfg.token = os.Getenv("VAULT_TOKEN")
	}

	cfg.k8sRole, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"k8sRole")
	if cfg.k8sRole == "" {
		cfg.k8sRole = os.Getenv("VAULT_K8S_ROLE")
	}

	cfg.k8sTokenPath, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"k8sTokenPath")
	if cfg.k8sTokenPath == "" {
		cfg.k8sTokenPath = os.Getenv("VAULT_K8S_TOKEN_PATH")
	}

	cfg.k8sTokenEnv, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"k8sTokenEnv")
	if cfg.k8sTokenEnv == "" {
		cfg.k8sTokenEnv = os.Getenv("VAULT_K8S_TOKEN_ENV")
	}

	cfg.appRoleID, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"approle.role_id")
	if cfg.appRoleID == "" {
		cfg.appRoleID = os.Getenv("VAULT_ROLE_ID")
	}

	cfg.appSecretID, _ = dipper.GetMapDataStr(driver.Options, keyPrefix+"approle.secret_id")
	if cfg.appSecretID == "" {
		cfg.appSecretID = os.Getenv("VAULT_SECRET_ID")
	}

	return cfg
}

// createVaultClient creates and authenticates a vault client using the provided configuration.
//
// The client is deliberately built on every RPC instead of being cached, because
// that is what makes projected service account token rotation work.
//
// For the kubernetes auth login the service account token source is resolved and
// sanity checked here, and reported through the returned error, so a pod with no
// usable token gets a diagnosable error naming the server, the role and the
// configured source.
//
// The error contract is deliberately mixed: the k8sRole branch returns errors, while
// the other two branches keep their pre-existing panicking behaviour (the client
// constructor and the approle login still go through dipper.Must). Only the k8s
// branch is in scope here, and leaving the other two untouched is what keeps
// approle and static token behaviour unchanged.
func createVaultClient(ctx context.Context, cfg vaultConfig) (*vault.Client, error) {
	c := vault.DefaultConfig()
	c.Address = cfg.addr
	client := dipper.Must(vault.NewClient(c)).(*vault.Client)

	switch {
	case cfg.k8sRole != "":
		source := resolveK8sTokenSource(cfg)

		options, err := source.loginOptions()
		if err != nil {
			return nil, fmt.Errorf(
				"failed to set up kubernetes auth for %s (role %q, %s): %w",
				cfg.describeServer(), cfg.k8sRole, source.describe(), err,
			)
		}

		k8sAuth, err := auth.NewKubernetesAuth(cfg.k8sRole, options...)
		if err != nil {
			return nil, fmt.Errorf(
				"failed to set up kubernetes auth for %s (role %q, %s): %w",
				cfg.describeServer(), cfg.k8sRole, source.describe(), err,
			)
		}

		if _, err := client.Auth().Login(ctx, k8sAuth); err != nil {
			return nil, fmt.Errorf(
				"failed to log in to %s with kubernetes auth (role %q, %s): %w",
				cfg.describeServer(), cfg.k8sRole, source.describe(), err,
			)
		}
	case cfg.appRoleID != "":
		appRoleAuth := dipper.Must(approle.NewAppRoleAuth(cfg.appRoleID, &approle.SecretID{FromString: cfg.appSecretID})).(*approle.AppRoleAuth)
		_ = dipper.Must(client.Auth().Login(ctx, appRoleAuth))
	default:
		client.SetToken(cfg.token)
	}

	return client, nil
}

// mustCreateVaultClient is createVaultClient for the RPC handlers, which report
// failures by panicking. The panic is deliberate and safe: the rpc router in
// pkg/dipper/rpc.go wraps every handler in a defer/recover and turns a recovered
// panic into an error reply, and the NoWait path goes through SafeExitOnError, so
// the RPC caller sees exactly the reply it saw before this change. The gain over
// the old code is the content of that reply, which now names the server, the role
// and the resolved token source. Not panicking here would mean returning a nil
// client and trading this recovered panic for a nil pointer panic inside the
// handler.
func mustCreateVaultClient(ctx context.Context, cfg vaultConfig) *vault.Client {
	client, err := createVaultClient(ctx, cfg)
	if err != nil {
		panic(err)
	}

	return client
}

// parsePath splits a vault path into server name, mount point, and secret path.
// Format: [serverName:]mount/data/path
// Returns: serverName (or ""), mount (or "secret" default), path.
func parsePath(pathStr string) (string, string, string) {
	// Check for server prefix
	parts := strings.SplitN(pathStr, ":", 2)
	serverName := ""
	actualPath := pathStr

	if len(parts) > 1 {
		serverName = parts[0]
		actualPath = parts[1]
	}

	// Parse mount and path
	mountParts := strings.SplitN(actualPath, "/data/", 2)
	var mount, path string

	if len(mountParts) > 1 {
		mount = mountParts[0]
		path = mountParts[1]
	} else {
		mount = "secret"
		path = actualPath
	}

	return serverName, mount, path
}

// buildMetadataListPath builds KV v2 metadata path for listing child secrets.
func buildMetadataListPath(mount, path string) string {
	cleanPath := strings.Trim(path, "/")
	if cleanPath == "" {
		return mount + "/metadata"
	}

	return mount + "/metadata/" + cleanPath
}

func deleteSecretKey(data map[string]interface{}, key string) (map[string]interface{}, error) {
	if _, found := data[key]; !found {
		return nil, ErrSecretKeyNotFound
	}

	delete(data, key)

	return data, nil
}

func initFlags() {
	flag.Usage = func() {
		fmt.Printf("%s [ -h ] <service name>\n", os.Args[0])
		fmt.Printf("    This driver supports all services including engine, receiver, workflow, operator etc")
		fmt.Printf("  This program provides honeydipper with capability of decrypting with vault")
	}
}

var driver *secureexec.SecureExec

func main() {
	initFlags()
	flag.Parse()

	driver = secureexec.NewDriver(os.Args[1], "vault")
	driver.RPCHandlers["lookup"] = lookup
	driver.RPCHandlers["set"] = set
	driver.RPCHandlers["list_keys"] = listKeys
	driver.RPCHandlers["list_secrets"] = listSecrets
	driver.RPCHandlers["delete_key"] = deleteKey
	driver.RPCHandlers["delete_secret"] = deleteSecret
	driver.Run()
}

// lookupSinglePath attempts to lookup a single secret path and returns the value if found.
// Returns the value string and a boolean indicating if it was found (nil error).
func lookupSinglePath(ctx context.Context, client *vault.Client, singleQuery string) (string, error) {
	_, mount, path := parsePath(singleQuery)

	// Extract version and key from path
	pathParts := strings.SplitN(path, "@", 2)
	version := -1
	if len(pathParts) > 1 {
		version = dipper.Must(strconv.Atoi(pathParts[1])).(int)
	}

	keyParts := strings.SplitN(pathParts[0], "#", 2)
	path = keyParts[0]
	key := keyParts[1]

	var (
		secret *vault.KVSecret
		err    error
	)
	if version >= 0 {
		secret, err = client.KVv2(mount).GetVersion(ctx, path, version)
	} else {
		secret, err = client.KVv2(mount).Get(ctx, path)
	}

	if err != nil {
		return "", fmt.Errorf("failed to read vault secret %s/%s: %w", mount, path, err)
	}

	value, found := secret.Data[key]
	if !found {
		return "", ErrSecretKeyNotFound
	}

	return value.(string), nil
}

func getScopedPrefixes() []string {
	type scopedEntry struct {
		key   string
		value string
	}

	entries := []scopedEntry{}
	for _, e := range os.Environ() {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) != 2 {
			continue
		}
		if !strings.HasPrefix(parts[0], scopedPrefixEnv) {
			continue
		}

		scopeKey := strings.TrimPrefix(parts[0], scopedPrefixEnv)
		if scopeKey == "" || parts[1] == "" {
			continue
		}

		entries = append(entries, scopedEntry{key: strings.ToLower(scopeKey), value: parts[1]})
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].key < entries[j].key
	})

	prefixes := make([]string, 0, len(entries))
	for _, entry := range entries {
		prefixes = append(prefixes, entry.value)
	}

	return prefixes
}

func expandScopedQueries(queryStr string) []string {
	queries := strings.Split(queryStr, ";")
	prefixes := getScopedPrefixes()

	expanded := []string{}
	for _, rawQuery := range queries {
		singleQuery := strings.TrimSpace(rawQuery)
		if singleQuery == "" {
			continue
		}

		if strings.Contains(singleQuery, scopedPlaceholder) {
			if len(prefixes) == 0 {
				expanded = append(expanded, singleQuery)

				continue
			}

			for _, prefix := range prefixes {
				expanded = append(expanded, strings.ReplaceAll(singleQuery, scopedPlaceholder, prefix))
			}

			continue
		}

		expanded = append(expanded, singleQuery)
	}

	return expanded
}

func lookup(msg *dipper.Message) {
	queryStr := string(msg.Payload.([]byte))
	queries := expandScopedQueries(queryStr)

	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	clients := map[string]*vault.Client{}

	// Try each query path in order, return the first one found
	for _, singleQuery := range queries {
		serverName, _, _ := parsePath(singleQuery)
		client, found := clients[serverName]
		if !found {
			cfg := getVaultConfig(serverName)
			client = mustCreateVaultClient(ctx, cfg)
			clients[serverName] = client
		}

		value, err := lookupSinglePath(ctx, client, singleQuery)
		if err == nil {
			// Found a valid secret, return it
			msg.Reply <- dipper.Message{
				Payload: []byte(value),
				IsRaw:   true,
			}

			return
		}
	}

	// No valid secret found in any of the paths
	panic(fmt.Errorf("%w: %s", ErrSecretKeyNotFound, queryStr))
}

func set(msg *dipper.Message) {
	msg = dipper.DeserializePayload(msg)
	payload := msg.Payload.(map[string]interface{})

	pathStr := dipper.MustGetMapDataStr(payload, "path")
	key := dipper.MustGetMapDataStr(payload, "key")
	value := dipper.MustGetMapDataStr(payload, "value")

	serverName, mount, path := parsePath(pathStr)

	cfg := getVaultConfig(serverName)
	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	client := mustCreateVaultClient(ctx, cfg)

	// Get existing secret data and merge with new key-value
	var data map[string]interface{}
	existingSecret, err := client.KVv2(mount).Get(ctx, path)
	if err == nil && existingSecret != nil {
		// Existing secret found, use its data and merge
		data = existingSecret.Data
	} else {
		// New secret or error, create fresh map
		data = make(map[string]interface{})
	}

	// Set the new key-value pair
	data[key] = value

	// Put the updated secret
	_ = dipper.Must(client.KVv2(mount).Put(ctx, path, data))

	msg.Reply <- dipper.Message{
		Payload: []byte("OK"),
		IsRaw:   true,
	}
}

func listKeys(msg *dipper.Message) {
	query := string(msg.Payload.([]byte))
	serverName, mount, path := parsePath(query)

	cfg := getVaultConfig(serverName)
	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	client := mustCreateVaultClient(ctx, cfg)

	secret := dipper.Must(client.KVv2(mount).Get(ctx, path)).(*vault.KVSecret)

	// Extract keys from the secret data
	keys := make([]string, 0, len(secret.Data))
	for k := range secret.Data {
		keys = append(keys, k)
	}

	msg.Reply <- dipper.Message{
		Payload: keys,
	}
}

func listSecrets(msg *dipper.Message) {
	query := string(msg.Payload.([]byte))
	serverName, mount, path := parsePath(query)

	cfg := getVaultConfig(serverName)
	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	client := mustCreateVaultClient(ctx, cfg)

	listPath := buildMetadataListPath(mount, path)
	listed := dipper.Must(client.Logical().ListWithContext(ctx, listPath)).(*vault.Secret)

	secrets := []string{}
	if listed != nil {
		if keysRaw, found := listed.Data["keys"]; found {
			switch keys := keysRaw.(type) {
			case []interface{}:
				for _, key := range keys {
					if keyStr, ok := key.(string); ok {
						secrets = append(secrets, keyStr)
					}
				}
			case []string:
				secrets = append(secrets, keys...)
			}
		}
	}

	secretsJSON := dipper.Must(dipper.SerializeContent(secrets)).([]byte)

	msg.Reply <- dipper.Message{
		Payload: secretsJSON,
		IsRaw:   true,
	}
}

func deleteKey(msg *dipper.Message) {
	msg = dipper.DeserializePayload(msg)
	payload := msg.Payload.(map[string]interface{})

	pathStr := dipper.MustGetMapDataStr(payload, "path")
	key := dipper.MustGetMapDataStr(payload, "key")

	serverName, mount, path := parsePath(pathStr)

	cfg := getVaultConfig(serverName)
	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	client := mustCreateVaultClient(ctx, cfg)
	secret := dipper.Must(client.KVv2(mount).Get(ctx, path)).(*vault.KVSecret)

	updatedData, err := deleteSecretKey(secret.Data, key)
	if err != nil {
		panic(err)
	}

	if len(updatedData) == 0 {
		_ = dipper.Must(client.KVv2(mount).DeleteMetadata(ctx, path))
	} else {
		_ = dipper.Must(client.KVv2(mount).Put(ctx, path, updatedData))
	}

	msg.Reply <- dipper.Message{
		Payload: []byte("OK"),
		IsRaw:   true,
	}
}

func deleteSecret(msg *dipper.Message) {
	query := string(msg.Payload.([]byte))
	serverName, mount, path := parsePath(query)

	cfg := getVaultConfig(serverName)
	ctx, cancel := driver.GetContext(msg)
	defer cancel()

	client := mustCreateVaultClient(ctx, cfg)
	_ = dipper.Must(client.KVv2(mount).DeleteMetadata(ctx, path))

	msg.Reply <- dipper.Message{
		Payload: []byte("OK"),
		IsRaw:   true,
	}
}
