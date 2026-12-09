package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/internal/config"
)

func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for k, v := range vars {
		t.Setenv(k, v)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()

	setEnv(t, map[string]string{
		"SOURCE_DIR":          filepath.Join(dir, "source"),
		"DEST_DIR":            filepath.Join(dir, "dest"),
		"CLUSTER_APPS_DIR":    filepath.Join(dir, "cluster-apps"),
		"TALOS_TEMPLATE_DIR":  filepath.Join(dir, "talos"),
		"SOURCE_ENV":          "dev3",
		"TARGET_ENVS":         " dev4 , dev5 ",
		"APP_PATTERN":         "wtf-*",
		"PROJECT_NAME":        "wtf",
		"TLD":                 "f-ck.xyz",
		"REPO_URL":            "https://example.com/repo.git",
		"REGISTRY_HOSTNAME":   "cr.infra.fqdn",
		"REGISTRY_1P_ITEM_ID": "12345",
	})

	cfg, err := config.Load()
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(dir, "source"), cfg.SourceDir)
	assert.Equal(t, []string{"dev4", "dev5"}, cfg.Environments, "whitespace around each env should be trimmed")
	assert.Equal(t, "external-secrets.io/v1", cfg.ExternalSecretsAPIVersion)
	assert.Equal(t, "admin", cfg.KeycloakAdmin, "defaults to admin when unset")
	assert.Equal(t, "admin", cfg.KeycloakAdminPassword)
	assert.Empty(t, cfg.TalosItemID, "optional field with no default")
}

func TestLoad_MissingRequiredVar(t *testing.T) {
	setEnv(t, map[string]string{
		"DEST_DIR":            "/dest",
		"CLUSTER_APPS_DIR":    "/cluster-apps",
		"TALOS_TEMPLATE_DIR":  "/talos",
		"SOURCE_ENV":          "dev3",
		"TARGET_ENVS":         "dev4",
		"APP_PATTERN":         "wtf-*",
		"PROJECT_NAME":        "wtf",
		"TLD":                 "f-ck.xyz",
		"REPO_URL":            "https://example.com/repo.git",
		"REGISTRY_HOSTNAME":   "cr.infra.fqdn",
		"REGISTRY_1P_ITEM_ID": "12345",
	})
	// SOURCE_DIR deliberately left unset - make sure it really is, in case
	// the ambient test process environment happens to carry one.
	original, wasSet := os.LookupEnv("SOURCE_DIR")
	require.NoError(t, os.Unsetenv("SOURCE_DIR"))
	t.Cleanup(func() {
		if wasSet {
			os.Setenv("SOURCE_DIR", original)
		}
	})

	_, err := config.Load()
	require.Error(t, err)
}

func TestLoad_ExpandsRelativePaths(t *testing.T) {
	// EvalSymlinks, not t.TempDir() directly: on macOS TempDir hands back a
	// path under /var, which is a symlink to /private/var. Load resolves
	// relative paths with filepath.Abs, which consults os.Getwd(), and after
	// the Chdir below that returns the *resolved* /private/var form. Comparing
	// the unresolved expectation against the resolved actual fails on macOS
	// while passing on Linux, where /tmp is not symlinked.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	setEnv(t, map[string]string{
		"SOURCE_DIR":          "relative-source",
		"DEST_DIR":            "relative-dest",
		"CLUSTER_APPS_DIR":    "relative-cluster",
		"TALOS_TEMPLATE_DIR":  "relative-talos",
		"SOURCE_ENV":          "dev3",
		"TARGET_ENVS":         "dev4",
		"APP_PATTERN":         "wtf-*",
		"PROJECT_NAME":        "wtf",
		"TLD":                 "f-ck.xyz",
		"REPO_URL":            "https://example.com/repo.git",
		"REGISTRY_HOSTNAME":   "cr.infra.fqdn",
		"REGISTRY_1P_ITEM_ID": "12345",
	})

	cfg, err := config.Load()
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(cfg.SourceDir))
	assert.Equal(t, filepath.Join(dir, "relative-source"), cfg.SourceDir)
}

func TestLoad_ExpandsAdditionalExactSecrets(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	setEnv(t, map[string]string{
		"SOURCE_DIR": dir, "DEST_DIR": dir, "CLUSTER_APPS_DIR": dir, "TALOS_TEMPLATE_DIR": dir,
		"SOURCE_ENV": "dev3", "TARGET_ENVS": "dev4", "APP_PATTERN": "wtf-*",
		"PROJECT_NAME": "wtf", "TLD": "f-ck.xyz", "REPO_URL": "https://example.com/repo.git",
		"REGISTRY_HOSTNAME": "cr.infra.fqdn", "REGISTRY_1P_ITEM_ID": "12345",
		// trailing empty entry and surrounding spaces are both realistic
		"ADDITIONAL_EXACT_SECRETS": " dev/cache/app-{{source_env}}-ro , dev/cache/app-{{source_env}}-rw ,",
	})

	cfg, err := config.Load()
	require.NoError(t, err)
	assert.Equal(t, []string{"dev/cache/app-dev3-ro", "dev/cache/app-dev3-rw"}, cfg.AdditionalExactSecrets)
}

func TestLoad_AdditionalExactSecretsIsOptional(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	setEnv(t, map[string]string{
		"SOURCE_DIR": dir, "DEST_DIR": dir, "CLUSTER_APPS_DIR": dir, "TALOS_TEMPLATE_DIR": dir,
		"SOURCE_ENV": "dev3", "TARGET_ENVS": "dev4", "APP_PATTERN": "wtf-*",
		"PROJECT_NAME": "wtf", "TLD": "f-ck.xyz", "REPO_URL": "https://example.com/repo.git",
		"REGISTRY_HOSTNAME": "cr.infra.fqdn", "REGISTRY_1P_ITEM_ID": "12345",
	})

	cfg, err := config.Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.AdditionalExactSecrets)
}

func TestLoad_KeycloakSettings(t *testing.T) {
	clearKeycloakEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	setEnv(t, map[string]string{
		"SOURCE_DIR": dir, "DEST_DIR": dir, "CLUSTER_APPS_DIR": dir, "TALOS_TEMPLATE_DIR": dir,
		"SOURCE_ENV": "dev3", "TARGET_ENVS": "dev4", "APP_PATTERN": "wtf-*",
		"PROJECT_NAME": "wtf", "TLD": "f-ck.xyz", "REPO_URL": "https://example.com/repo.git",
		"REGISTRY_HOSTNAME": "cr.infra.fqdn", "REGISTRY_1P_ITEM_ID": "12345",
		"KEYCLOAK_REALM":             "example-realm",
		"KEYCLOAK_CLIENT_ID":         "Example Client",
		"KEYCLOAK_GROUP_DNS":         " CN=Example_Admins , CN=Example_Team,CN=Example_ReadOnly ,",
		"KEYCLOAK_CLIENT_SECRET":     "example-secret",
		"KEYCLOAK_HOST_PREFIX":       "keycloak",
		"KEYCLOAK_APP_DIR":           "keycloak",
		"KEYCLOAK_USER_EMAIL_DOMAIN": "example.org",
	})

	cfg, err := config.Load()
	require.NoError(t, err)
	assert.Equal(t, "example-realm", cfg.KeycloakRealm)
	assert.Equal(t, "Example Client", cfg.KeycloakClientID)
	assert.Equal(t, []string{"CN=Example_Admins", "CN=Example_Team", "CN=Example_ReadOnly"}, cfg.KeycloakGroupDNs)
	assert.Equal(t, "example-secret", cfg.KeycloakClientSecret)
	assert.Equal(t, "keycloak", cfg.KeycloakHostPrefix)
	assert.Equal(t, "keycloak", cfg.KeycloakAppDir)
	assert.Equal(t, "example.org", cfg.KeycloakUserEmailDomain)
	// No defaults for the operator seed user: an upgrade that forgets them
	// must fail loudly, not seed a second user beside the one it has.
	assert.Empty(t, cfg.KeycloakOperatorUsername)
	assert.Empty(t, cfg.KeycloakOperatorFirstName)
	assert.Empty(t, cfg.KeycloakOperatorLastName)
	err = cfg.ValidateKeycloakSetup()
	require.Error(t, err)
	for _, name := range []string{"KEYCLOAK_OPERATOR_USERNAME", "KEYCLOAK_OPERATOR_FIRST_NAME", "KEYCLOAK_OPERATOR_LAST_NAME"} {
		assert.Contains(t, err.Error(), name)
	}
	require.NoError(t, cfg.ValidateKeycloakLookup(), "sync-1p needs no seed user")

	t.Setenv("KEYCLOAK_OPERATOR_USERNAME", "op1")
	t.Setenv("KEYCLOAK_OPERATOR_FIRST_NAME", "Op")
	t.Setenv("KEYCLOAK_OPERATOR_LAST_NAME", "One")
	cfg, err = config.Load()
	require.NoError(t, err)
	assert.Equal(t, "op1", cfg.KeycloakOperatorUsername)
	assert.Equal(t, "Op", cfg.KeycloakOperatorFirstName)
	assert.Equal(t, "One", cfg.KeycloakOperatorLastName)
	require.NoError(t, cfg.ValidateKeycloakSetup())
}

func TestValidateKeycloak_NamesEveryMissingVariable(t *testing.T) {
	err := config.Config{}.ValidateKeycloakSetup()
	require.Error(t, err)
	for _, name := range []string{"KEYCLOAK_REALM", "KEYCLOAK_CLIENT_ID", "KEYCLOAK_HOST_PREFIX", "KEYCLOAK_APP_DIR", "KEYCLOAK_USER_EMAIL_DOMAIN", "KEYCLOAK_OPERATOR_USERNAME", "KEYCLOAK_OPERATOR_FIRST_NAME", "KEYCLOAK_OPERATOR_LAST_NAME"} {
		assert.Contains(t, err.Error(), name)
	}

	err = config.Config{}.ValidateKeycloakLookup()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KEYCLOAK_REALM")
	assert.Contains(t, err.Error(), "KEYCLOAK_HOST_PREFIX")
	assert.NotContains(t, err.Error(), "KEYCLOAK_CLIENT_ID", "sync-1p does not need the client")
}

func TestValidateKeycloak_GroupCountAndSecret(t *testing.T) {
	cfg := config.Config{
		KeycloakRealm: "r", KeycloakClientID: "c", KeycloakHostPrefix: "h", KeycloakAppDir: "d",
		KeycloakUserEmailDomain: "example.org", KeycloakOperatorUsername: "operator",
		KeycloakOperatorFirstName: "The", KeycloakOperatorLastName: "Operator",
		KeycloakGroupDNs: []string{"CN=A", "CN=B"},
	}
	err := cfg.ValidateKeycloakNames()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KEYCLOAK_GROUP_DNS")

	cfg.KeycloakGroupDNs = append(cfg.KeycloakGroupDNs, "CN=C")
	require.NoError(t, cfg.ValidateKeycloakNames(), "names need no secret")
	err = cfg.ValidateKeycloakSetup()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "KEYCLOAK_CLIENT_SECRET")
}

// clearKeycloakEnv blanks every KEYCLOAK_* variable the developer's shell may
// export, so tests see only what they set.
func clearKeycloakEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "KEYCLOAK_") {
			t.Setenv(name, "")
		}
	}
}

// .env.example must not pass validation as copied: every Keycloak setting is
// left empty there, so a deployment that forgets one fails loudly instead of
// running against a placeholder realm, host or published example secret.
func TestEnvExample_FailsKeycloakValidationUntilEdited(t *testing.T) {
	clearKeycloakEnv(t)
	example, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	require.NoError(t, err)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), example, 0o600))
	// Load copies .env into the process environment and nothing undoes it;
	// register every key first so t.Setenv's cleanup restores each one, then
	// unset it so the file's value is the one loaded.
	for _, line := range strings.Split(string(example), "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok && name != "" && !strings.HasPrefix(name, "#") {
			t.Setenv(name, "")
			require.NoError(t, os.Unsetenv(name))
		}
	}
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	cfg, err := config.Load()
	require.NoError(t, err)
	err = cfg.ValidateKeycloakLookup()
	require.Error(t, err, "sync-1p must refuse an unedited .env.example")
	assert.Contains(t, err.Error(), "KEYCLOAK_REALM")
	assert.Contains(t, err.Error(), "KEYCLOAK_HOST_PREFIX")
	err = cfg.ValidateKeycloakSetup()
	require.Error(t, err)
	for _, name := range []string{"KEYCLOAK_REALM", "KEYCLOAK_CLIENT_ID", "KEYCLOAK_HOST_PREFIX", "KEYCLOAK_APP_DIR",
		"KEYCLOAK_USER_EMAIL_DOMAIN", "KEYCLOAK_OPERATOR_USERNAME", "KEYCLOAK_CLIENT_SECRET"} {
		assert.Contains(t, err.Error(), name)
	}
}

func TestLoad_TrimsKeycloakValuesAndRefusesAnAddressAsTheDomain(t *testing.T) {
	clearKeycloakEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })
	setEnv(t, map[string]string{
		"SOURCE_DIR": filepath.Join(dir, "source"), "DEST_DIR": filepath.Join(dir, "dest"),
		"CLUSTER_APPS_DIR": filepath.Join(dir, "cluster-apps"), "TALOS_TEMPLATE_DIR": filepath.Join(dir, "talos"),
		"SOURCE_ENV": "dev3", "TARGET_ENVS": "dev4", "APP_PATTERN": "app-*", "PROJECT_NAME": "team-project",
		"TLD": "example.test", "REPO_URL": "https://example.com/repo.git", "REGISTRY_HOSTNAME": "registry.example.test",
		"REGISTRY_1P_ITEM_ID": "12345",
	})
	setAll := func(domain string) *config.Config {
		for k, v := range map[string]string{
			"KEYCLOAK_REALM": " example-realm ", "KEYCLOAK_CLIENT_ID": " Example Client ", "KEYCLOAK_HOST_PREFIX": " keycloak ",
			"KEYCLOAK_APP_DIR": " keycloak ", "KEYCLOAK_CLIENT_SECRET": " s3cret ", "KEYCLOAK_USER_EMAIL_DOMAIN": domain,
			"KEYCLOAK_GROUP_DNS":         "CN=A,CN=B,CN=C",
			"KEYCLOAK_OPERATOR_USERNAME": " op1 ", "KEYCLOAK_OPERATOR_FIRST_NAME": " Op ", "KEYCLOAK_OPERATOR_LAST_NAME": " One ",
		} {
			t.Setenv(k, v)
		}
		cfg, err := config.Load()
		require.NoError(t, err)
		return cfg
	}

	cfg := setAll(" example.org ")
	assert.Equal(t, "example-realm", cfg.KeycloakRealm)
	assert.Equal(t, "Example Client", cfg.KeycloakClientID)
	assert.Equal(t, "keycloak", cfg.KeycloakHostPrefix)
	assert.Equal(t, "keycloak", cfg.KeycloakAppDir)
	assert.Equal(t, "s3cret", cfg.KeycloakClientSecret)
	assert.Equal(t, "example.org", cfg.KeycloakUserEmailDomain)
	assert.Equal(t, "op1", cfg.KeycloakOperatorUsername)
	assert.Equal(t, "Op", cfg.KeycloakOperatorFirstName)
	assert.Equal(t, "One", cfg.KeycloakOperatorLastName)
	require.NoError(t, cfg.ValidateKeycloakSetup())

	for _, bad := range []string{"@example.org", "\uff20example.org", "ops@example.org", "example .org"} {
		cfg := setAll(bad)
		err := cfg.ValidateKeycloakSetup()
		require.Error(t, err, "%q", bad)
		assert.Contains(t, err.Error(), "KEYCLOAK_USER_EMAIL_DOMAIN")
	}
}
