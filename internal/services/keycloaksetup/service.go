// Package keycloaksetup provisions a fresh Keycloak realm: the OIDC/SAML
// clients, groups, and seed users each environment needs.
//
// It intentionally does NOT wait for Keycloak to become reachable - that
// polling loop lives in the Temporal workflow layer instead
// (internal/workflows/setupkeycloak.go), using workflow.Sleep so the wait is
// a durable timer rather than a blocking in-process sleep.
package keycloaksetup

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
)

// Settings are the deployment-specific names Setup provisions, supplied by
// configuration rather than fixed in code.
type Settings struct {
	// RealmName and ClientID are the realm and OIDC client every
	// environment provisions.
	RealmName string
	ClientID  string
	// ClientSecret is the secret given to the OIDC client.
	ClientSecret string
	// GroupDNs are the groups to create, in the order admin, operator,
	// read-only. The seed users take them positionally.
	GroupDNs []string
	// EmailDomain is the domain of the seed users' addresses.
	EmailDomain string
	// Operator is the seed user joined to the operator group (index 1).
	Operator SeedUser
}

// SeedUser names one configurable seed user.
type SeedUser struct {
	Username  string
	FirstName string
	LastName  string
}

// KeycloakClient is the subset of the Keycloak client this service needs.
type KeycloakClient interface {
	BaseURL() string
	Authenticate(ctx context.Context, username, password string) error
	CreateRealm(ctx context.Context, realmName string) error
	ImportClient(ctx context.Context, realmName string, payload map[string]any) error
	CreateGroup(ctx context.Context, realmName, groupName string) error
	CreateUser(ctx context.Context, realmName string, payload map[string]any) (string, error)
	GetUsers(ctx context.Context, realmName, username string) ([]map[string]any, error)
	GetGroups(ctx context.Context, realmName, search string) ([]map[string]any, error)
	AddUserToGroup(ctx context.Context, realmName, userID, groupID string) error
	FetchSAMLDescriptor(ctx context.Context, realmName string) (string, error)
}

// Logger is the minimal logging interface this service accepts.
type Logger interface {
	Info(msg string, keyvals ...any)
}

// Descriptors is the exported SAML SP descriptor, in both raw XML and
// base64 forms - the shapes each downstream consumer (Quarkus config vs.
// raw file) wants.
type Descriptors struct {
	XML string
	B64 string
}

// Service provisions Keycloak. It has no concept of "waiting for ready" -
// the caller must ensure Keycloak is reachable first.
type Service struct {
	client   KeycloakClient
	logger   Logger
	settings Settings
}

// New builds a Service. logger may be nil.
func New(client KeycloakClient, logger Logger, settings Settings) *Service {
	return &Service{client: client, logger: logger, settings: settings}
}

// Setup authenticates, creates the realm and its clients/groups/users, and
// returns the exported SAML descriptor.
func (s *Service) Setup(ctx context.Context, adminUsername, adminPassword string) (Descriptors, error) {
	users := s.provisionedUsers()
	if len(s.settings.GroupDNs) != len(users) {
		return Descriptors{}, fmt.Errorf("keycloaksetup: need %d group names (one per seed user), got %d",
			len(users), len(s.settings.GroupDNs))
	}
	for _, f := range []struct{ name, value string }{
		{"realm name", s.settings.RealmName},
		{"client ID", s.settings.ClientID},
		{"client secret", s.settings.ClientSecret},
		{"email domain", s.settings.EmailDomain},
		{"operator seed username", s.settings.Operator.Username},
		{"operator seed first name", s.settings.Operator.FirstName},
		{"operator seed last name", s.settings.Operator.LastName},
	} {
		if strings.TrimSpace(f.value) == "" {
			return Descriptors{}, fmt.Errorf("keycloaksetup: %s is empty", f.name)
		}
	}
	s.log("Authenticating as %s...", adminUsername)
	if err := s.client.Authenticate(ctx, adminUsername, adminPassword); err != nil {
		return Descriptors{}, err
	}

	s.log("Creating realm '%s'...", s.settings.RealmName)
	if err := s.client.CreateRealm(ctx, s.settings.RealmName); err != nil {
		return Descriptors{}, err
	}

	s.log("Importing client '%s'...", s.settings.ClientID)
	if err := s.importClients(ctx); err != nil {
		return Descriptors{}, err
	}

	if err := s.setupGroups(ctx); err != nil {
		return Descriptors{}, err
	}
	if err := s.setupUsers(ctx); err != nil {
		return Descriptors{}, err
	}

	s.log("Exporting SAML descriptor...")
	descriptor, err := s.client.FetchSAMLDescriptor(ctx, s.settings.RealmName)
	if err != nil {
		return Descriptors{}, err
	}

	return Descriptors{
		XML: descriptor,
		B64: base64.StdEncoding.EncodeToString([]byte(descriptor)),
	}, nil
}

func (s *Service) importClients(ctx context.Context) error {
	redirectURIs := []any{
		"http://localhost:8080/*",
		"http://host.docker.internal:8080/*",
		"https://*",
	}

	oidcPayload := map[string]any{
		"clientId":                  s.settings.ClientID,
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"directAccessGrantsEnabled": true,
		"publicClient":              false,
		"secret":                    s.settings.ClientSecret,
		"redirectUris":              redirectURIs,
		"webOrigins":                []any{"*"},
	}

	samlPayload := map[string]any{
		"clientId":     s.client.BaseURL() + "/realms/" + s.settings.RealmName,
		"enabled":      true,
		"protocol":     "saml",
		"redirectUris": redirectURIs,
		"attributes": map[string]any{
			"saml.assertion.signature": "false",
			"saml.server.signature":    "true", // Quarkus expects the assertion or response to be signed
			"saml.client.signature":    "false",
			"saml.encrypt":             "false",
			"saml.authnstatement":      "true",
			"saml.force.post.binding":  "true",
		},
	}

	if err := s.client.ImportClient(ctx, s.settings.RealmName, oidcPayload); err != nil {
		return err
	}
	return s.client.ImportClient(ctx, s.settings.RealmName, samlPayload)
}

func (s *Service) setupGroups(ctx context.Context) error {
	for _, group := range s.settings.GroupDNs {
		s.log("Creating group '%s'...", group)
		if err := s.client.CreateGroup(ctx, s.settings.RealmName, group); err != nil {
			return err
		}
	}
	return nil
}

type provisionedUser struct {
	Username  string
	FirstName string
	LastName  string
	// GroupIndex selects the user's group from Settings.GroupDNs.
	GroupIndex int
}

func (s *Service) provisionedUsers() []provisionedUser {
	op := s.settings.Operator
	return []provisionedUser{
		{Username: "admin", FirstName: "The", LastName: "Admin", GroupIndex: 0},
		{Username: op.Username, FirstName: op.FirstName, LastName: op.LastName, GroupIndex: 1},
		{Username: "readonly", FirstName: "read", LastName: "only", GroupIndex: 2},
	}
}

func (s *Service) setupUsers(ctx context.Context) error {
	for _, u := range s.provisionedUsers() {
		s.log("Creating user '%s'...", u.Username)

		payload := map[string]any{
			"username":  u.Username,
			"email":     u.Username + "@" + s.settings.EmailDomain,
			"firstName": u.FirstName,
			"lastName":  u.LastName,
			"enabled":   true,
			"credentials": []any{
				map[string]any{"type": "password", "value": u.Username, "temporary": false},
			},
		}

		userID, err := s.client.CreateUser(ctx, s.settings.RealmName, payload)
		if err != nil {
			return err
		}

		// The user may already exist (e.g. re-running setup) - the CLI
		// wrapper reports no ID for that case, so look it up instead.
		if userID == "" {
			existing, err := s.client.GetUsers(ctx, s.settings.RealmName, u.Username)
			if err != nil {
				return err
			}
			if len(existing) > 0 {
				if id, ok := existing[0]["id"].(string); ok {
					userID = id
				}
			}
		}

		if userID != "" {
			if err := s.assignUserToGroup(ctx, userID, u.Username, s.settings.GroupDNs[u.GroupIndex]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) assignUserToGroup(ctx context.Context, userID, username, groupName string) error {
	groups, err := s.client.GetGroups(ctx, s.settings.RealmName, groupName)
	if err != nil {
		return err
	}
	if len(groups) == 0 {
		return nil
	}

	groupID, _ := groups[0]["id"].(string)
	if groupID == "" {
		return nil
	}

	s.log("Adding user '%s' to group '%s'...", username, groupName)
	return s.client.AddUserToGroup(ctx, s.settings.RealmName, userID, groupID)
}

func (s *Service) log(format string, args ...any) {
	if s.logger != nil {
		s.logger.Info(fmt.Sprintf(format, args...))
	}
}
