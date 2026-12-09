// Package config loads the workflow engine's settings from environment
// variables (optionally via a .env file), mirroring the original tool's
// config/config.rb.
package config

import (
	"fmt"
	"strings"

	"github.com/abradner/workflow/configload"
)

// Config holds every environment-driven setting the workflow engine needs.
type Config struct {
	// SourceDir is the immutable read-only clone.
	SourceDir string `env:"SOURCE_DIR,required"`
	// DestDir is a local clone of the workloads repo (RepoURL) that sync
	// writes app overlays into - a different repo from the one
	// ClusterAppsDir lives in.
	DestDir string `env:"DEST_DIR,required"`
	// ClusterAppsDir is where the ArgoCD App-of-Apps manifests go.
	ClusterAppsDir string `env:"CLUSTER_APPS_DIR,required"`

	// Talos bootstrap configuration.
	TalosItemID      string `env:"OP_TALOS_ITEM_ID"`
	TalosTemplateDir string `env:"TALOS_TEMPLATE_DIR,required"`

	// SourceEnv and Environments drive mapping and extraction.
	SourceEnv    string   `env:"SOURCE_ENV,required"`
	Environments []string `env:"TARGET_ENVS,required" envSeparator:","`

	// Application & environment parameters.
	AppPattern  string `env:"APP_PATTERN,required"`
	ProjectName string `env:"PROJECT_NAME,required"`
	TLD         string `env:"TLD,required"`
	// RepoURL is the git remote for DestDir: what sync commits into, and
	// what the generated ArgoCD ApplicationSet's source.repoURL points
	// ArgoCD at (see argocdApplicationSetManifest) - not the GitOps repo
	// ClusterAppsDir lives in.
	RepoURL string `env:"REPO_URL,required"`

	// AdditionalExactSecrets names AWS secrets that do not follow the
	// environment naming convention and so are invisible to the name filter
	// ExtractSecrets uses. Each entry may contain the placeholder
	// "{{source_env}}", expanded from SourceEnv by Load.
	//
	// The Ruby original used a literal '#{source_env}' inside single quotes -
	// a Ruby interpolation that deliberately does not interpolate, which reads
	// as a bug every time someone new sees it. An explicit placeholder costs
	// nothing and survives being copied into a shell.
	AdditionalExactSecrets []string `env:"ADDITIONAL_EXACT_SECRETS" envSeparator:","`

	// OPVaultName is the 1Password vault sync-1p writes its per-environment
	// Secure Notes into. Deliberately NOT `required`: only sync-1p needs it,
	// and making it mandatory here would fail `sync`, `setup-argo` and
	// `render-talos`, none of which address a vault by name. It is validated
	// at the point of use instead - see activities.SyncEnvSecrets.
	OPVaultName string `env:"OP_VAULT_NAME"`

	// Private container registry.
	RegistryHostname string `env:"REGISTRY_HOSTNAME,required"`
	Registry1PItemID string `env:"REGISTRY_1P_ITEM_ID,required"`

	// Keycloak admin bootstrap credentials.
	KeycloakAdmin         string `env:"KEYCLOAK_ADMIN" envDefault:"admin"`
	KeycloakAdminPassword string `env:"KEYCLOAK_ADMIN_PASSWORD" envDefault:"admin"`

	// Keycloak provisioning and lookup. None of these is `required` here:
	// only setup-keycloak and sync-1p touch Keycloak, and mandating them
	// would fail `sync`, `setup-argo` and `render-talos`. They are checked
	// where they are used - see ValidateKeycloakLookup and
	// ValidateKeycloakSetup.
	//
	// KeycloakRealm is the realm every environment provisions and queries.
	KeycloakRealm string `env:"KEYCLOAK_REALM"`
	// KeycloakClientID is the OIDC client imported into that realm.
	KeycloakClientID string `env:"KEYCLOAK_CLIENT_ID"`
	// KeycloakGroupDNs are the three group names created in the realm, in
	// the order admin, operator, read-only; the seed users are assigned
	// to them positionally. Comma-separated, so an entry cannot itself
	// contain a comma.
	KeycloakGroupDNs []string `env:"KEYCLOAK_GROUP_DNS" envSeparator:","`
	// KeycloakClientSecret is the secret given to the imported OIDC
	// client. Like the admin password it is blanked from LoadConfig's result
	// and read directly inside RunKeycloakSetup.
	KeycloakClientSecret string `env:"KEYCLOAK_CLIENT_SECRET"`
	// KeycloakHostPrefix is the first label of each environment's Keycloak
	// host: https://<prefix>.<project>.<env>.<tld>.
	KeycloakHostPrefix string `env:"KEYCLOAK_HOST_PREFIX"`
	// KeycloakAppDir is the directory under DestDir holding the Keycloak
	// app, whose overlay/<env>/ receives the exported SAML descriptor.
	KeycloakAppDir string `env:"KEYCLOAK_APP_DIR"`
	// KeycloakUserEmailDomain is the domain of the seed users' addresses.
	// Required by setup-keycloak: no default, so a forgotten value fails
	// loudly rather than seeding users with placeholder addresses.
	KeycloakUserEmailDomain string `env:"KEYCLOAK_USER_EMAIL_DOMAIN"`
	// KeycloakOperator* name the seed user joined to the operator group.
	// Required by setup-keycloak, with no defaults: a realm that already has
	// its operator user must keep it, so a forgotten value fails loudly
	// rather than seeding a second, differently named user.
	KeycloakOperatorUsername  string `env:"KEYCLOAK_OPERATOR_USERNAME"`
	KeycloakOperatorFirstName string `env:"KEYCLOAK_OPERATOR_FIRST_NAME"`
	KeycloakOperatorLastName  string `env:"KEYCLOAK_OPERATOR_LAST_NAME"`

	// ExternalSecretsAPIVersion is parametrized for easy upgrades - not
	// sourced from the environment, set below.
	ExternalSecretsAPIVersion string `env:"-"`
}

// sourceEnvPlaceholder is substituted with Config.SourceEnv in every
// ADDITIONAL_EXACT_SECRETS entry.
const sourceEnvPlaceholder = "{{source_env}}"

// Load reads Config from the environment via the platform's configload
// harness (which loads a .env file first if one exists - missing is fine,
// same as the original tool's dotenv/load), then applies this tool's own
// post-processing.
func Load() (*Config, error) {
	cfg, err := configload.Load[Config]()
	if err != nil {
		return nil, err
	}
	cfg.ExternalSecretsAPIVersion = "external-secrets.io/v1"

	for _, dir := range []*string{&cfg.SourceDir, &cfg.DestDir, &cfg.ClusterAppsDir, &cfg.TalosTemplateDir} {
		expanded, err := configload.ExpandPath(*dir)
		if err != nil {
			return nil, fmt.Errorf("resolving path %q: %w", *dir, err)
		}
		*dir = expanded
	}

	for i, e := range cfg.Environments {
		cfg.Environments[i] = strings.TrimSpace(e)
	}

	// Expanded here rather than at the point of use so every consumer sees a
	// concrete secret name, and a malformed entry surfaces at startup.
	exact := cfg.AdditionalExactSecrets[:0]
	for _, name := range cfg.AdditionalExactSecrets {
		name = strings.TrimSpace(strings.ReplaceAll(name, sourceEnvPlaceholder, cfg.SourceEnv))
		if name != "" {
			exact = append(exact, name)
		}
	}
	cfg.AdditionalExactSecrets = exact

	for _, v := range []*string{&cfg.KeycloakRealm, &cfg.KeycloakClientID, &cfg.KeycloakClientSecret,
		&cfg.KeycloakHostPrefix, &cfg.KeycloakAppDir, &cfg.KeycloakUserEmailDomain,
		&cfg.KeycloakOperatorUsername, &cfg.KeycloakOperatorFirstName, &cfg.KeycloakOperatorLastName} {
		*v = strings.TrimSpace(*v)
	}

	dns := cfg.KeycloakGroupDNs[:0]
	for _, dn := range cfg.KeycloakGroupDNs {
		if dn = strings.TrimSpace(dn); dn != "" {
			dns = append(dns, dn)
		}
	}
	cfg.KeycloakGroupDNs = dns

	return cfg, nil
}

// KeycloakGroupCount is how many entries KEYCLOAK_GROUP_DNS must hold.
const KeycloakGroupCount = 3

// ValidateKeycloakLookup checks what sync-1p needs to find an environment's
// Keycloak and read its SAML public key. It reads no secret field, so it is
// safe to call on LoadConfig's result inside workflow code.
func (c Config) ValidateKeycloakLookup() error {
	return missingVars(map[string]string{
		"KEYCLOAK_REALM":       c.KeycloakRealm,
		"KEYCLOAK_HOST_PREFIX": c.KeycloakHostPrefix,
	}, []string{"KEYCLOAK_REALM", "KEYCLOAK_HOST_PREFIX"}, "sync-1p")
}

// ValidateKeycloakNames checks every non-secret setting setup-keycloak needs.
// Like ValidateKeycloakLookup it is safe to call from workflow code.
func (c Config) ValidateKeycloakNames() error {
	return c.validateKeycloakSetup(false)
}

// ValidateKeycloakSetup is ValidateKeycloakNames plus the client secret. Call
// it only where the secret is actually loaded (activities.RunKeycloakSetup);
// LoadConfig's result has the secret blanked.
func (c Config) ValidateKeycloakSetup() error {
	return c.validateKeycloakSetup(true)
}

func (c Config) validateKeycloakSetup(withSecret bool) error {
	order := []string{"KEYCLOAK_REALM", "KEYCLOAK_CLIENT_ID", "KEYCLOAK_HOST_PREFIX", "KEYCLOAK_APP_DIR",
		"KEYCLOAK_USER_EMAIL_DOMAIN", "KEYCLOAK_OPERATOR_USERNAME", "KEYCLOAK_OPERATOR_FIRST_NAME", "KEYCLOAK_OPERATOR_LAST_NAME"}
	values := map[string]string{
		"KEYCLOAK_REALM":               c.KeycloakRealm,
		"KEYCLOAK_CLIENT_ID":           c.KeycloakClientID,
		"KEYCLOAK_HOST_PREFIX":         c.KeycloakHostPrefix,
		"KEYCLOAK_APP_DIR":             c.KeycloakAppDir,
		"KEYCLOAK_USER_EMAIL_DOMAIN":   c.KeycloakUserEmailDomain,
		"KEYCLOAK_OPERATOR_USERNAME":   c.KeycloakOperatorUsername,
		"KEYCLOAK_OPERATOR_FIRST_NAME": c.KeycloakOperatorFirstName,
		"KEYCLOAK_OPERATOR_LAST_NAME":  c.KeycloakOperatorLastName,
	}
	if withSecret {
		order = append(order, "KEYCLOAK_CLIENT_SECRET")
		values["KEYCLOAK_CLIENT_SECRET"] = c.KeycloakClientSecret
	}
	if err := missingVars(values, order, "setup-keycloak"); err != nil {
		return err
	}
	if strings.ContainsAny(c.KeycloakUserEmailDomain, "@\uff20 \t") {
		return fmt.Errorf("setup-keycloak needs KEYCLOAK_USER_EMAIL_DOMAIN to be a bare domain (e.g. example.org), not an address or a value with spaces or an at-sign")
	}
	if len(c.KeycloakGroupDNs) != KeycloakGroupCount {
		return fmt.Errorf("setup-keycloak needs KEYCLOAK_GROUP_DNS to hold exactly %d comma-separated entries (admin, operator, read-only), got %d",
			KeycloakGroupCount, len(c.KeycloakGroupDNs))
	}
	return nil
}

func missingVars(values map[string]string, order []string, command string) error {
	var missing []string
	for _, name := range order {
		if strings.TrimSpace(values[name]) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s needs %s to be set (see .env.example)", command, strings.Join(missing, ", "))
}
