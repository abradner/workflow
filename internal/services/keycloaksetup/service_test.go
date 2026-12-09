package keycloaksetup_test

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/abradner/workflow/internal/services/keycloaksetup"
)

type fakeKeycloakClient struct {
	baseURL string

	authenticateCalls    int
	createRealmCalls     int
	importClientPayloads []map[string]any
	createGroupCalls     int
	createUserCalls      int
	createUserReturn     func(callIndex int) string
	getUsersCalls        int
	getGroupsCalls       int
	addUserToGroupCalls  int
	fetchDescriptorCalls int

	realms        []string
	groups        []string
	groupSearches []string
	userPayloads  []map[string]any
}

func (f *fakeKeycloakClient) BaseURL() string { return f.baseURL }

func (f *fakeKeycloakClient) Authenticate(context.Context, string, string) error {
	f.authenticateCalls++
	return nil
}

func (f *fakeKeycloakClient) CreateRealm(_ context.Context, realm string) error {
	f.createRealmCalls++
	f.realms = append(f.realms, realm)
	return nil
}

func (f *fakeKeycloakClient) ImportClient(_ context.Context, _ string, payload map[string]any) error {
	f.importClientPayloads = append(f.importClientPayloads, payload)
	return nil
}

func (f *fakeKeycloakClient) CreateGroup(_ context.Context, _, group string) error {
	f.createGroupCalls++
	f.groups = append(f.groups, group)
	return nil
}

func (f *fakeKeycloakClient) CreateUser(_ context.Context, _ string, payload map[string]any) (string, error) {
	f.userPayloads = append(f.userPayloads, payload)
	idx := f.createUserCalls
	f.createUserCalls++
	if f.createUserReturn != nil {
		return f.createUserReturn(idx), nil
	}
	return "fake_user_id", nil
}

func (f *fakeKeycloakClient) GetUsers(context.Context, string, string) ([]map[string]any, error) {
	f.getUsersCalls++
	return []map[string]any{{"id": "looked-up-user-id"}}, nil
}

func (f *fakeKeycloakClient) GetGroups(_ context.Context, _, search string) ([]map[string]any, error) {
	f.getGroupsCalls++
	f.groupSearches = append(f.groupSearches, search)
	return []map[string]any{{"id": "fake_group_id"}}, nil
}

func (f *fakeKeycloakClient) AddUserToGroup(context.Context, string, string, string) error {
	f.addUserToGroupCalls++
	return nil
}

func (f *fakeKeycloakClient) FetchSAMLDescriptor(context.Context, string) (string, error) {
	f.fetchDescriptorCalls++
	return "<xml/>", nil
}

func testSettings() keycloaksetup.Settings {
	return keycloaksetup.Settings{
		RealmName:    "example-realm",
		ClientID:     "Example Client",
		ClientSecret: "example-secret",
		GroupDNs:     []string{"CN=Example_Admins", "CN=Example_Team", "CN=Example_ReadOnly"},
		EmailDomain:  "example.test",
		Operator:     keycloaksetup.SeedUser{Username: "ops-user", FirstName: "Ops", LastName: "User"},
	}
}

func TestSetup_ConfiguredValuesReachTheClient(t *testing.T) {
	client := &fakeKeycloakClient{baseURL: "http://keycloak.example"}
	svc := keycloaksetup.New(client, nil, testSettings())

	_, err := svc.Setup(context.Background(), "admin", "pass")
	require.NoError(t, err)

	assert.Equal(t, []string{"example-realm"}, client.realms)
	assert.Equal(t, "Example Client", client.importClientPayloads[0]["clientId"])
	assert.Equal(t, "example-secret", client.importClientPayloads[0]["secret"])
	assert.Equal(t, "http://keycloak.example/realms/example-realm", client.importClientPayloads[1]["clientId"])
	assert.Equal(t, []string{"CN=Example_Admins", "CN=Example_Team", "CN=Example_ReadOnly"}, client.groups)
	assert.Equal(t, []string{"CN=Example_Admins", "CN=Example_Team", "CN=Example_ReadOnly"}, client.groupSearches, "users join groups positionally")
	assert.Equal(t, "admin@example.test", client.userPayloads[0]["email"])
	assert.Equal(t, "readonly@example.test", client.userPayloads[2]["email"])
	assert.Equal(t, "ops-user", client.userPayloads[1]["username"], "operator seed user is configured")
	assert.Equal(t, "ops-user@example.test", client.userPayloads[1]["email"])
	assert.Equal(t, "Ops", client.userPayloads[1]["firstName"])
	assert.Equal(t, "User", client.userPayloads[1]["lastName"])
}

func TestSetup_RejectsWrongGroupCount(t *testing.T) {
	client := &fakeKeycloakClient{baseURL: "http://keycloak.example"}
	s := testSettings()
	s.GroupDNs = s.GroupDNs[:2]

	_, err := keycloaksetup.New(client, nil, s).Setup(context.Background(), "admin", "pass")
	require.Error(t, err)
	assert.Equal(t, 0, client.authenticateCalls, "fails before touching Keycloak")
}

func TestSetup_OrchestratesRealmClientGroupAndUserCreation(t *testing.T) {
	client := &fakeKeycloakClient{baseURL: "http://keycloak.example"}
	svc := keycloaksetup.New(client, nil, testSettings())

	result, err := svc.Setup(context.Background(), "admin", "pass")
	require.NoError(t, err)

	assert.Equal(t, 1, client.authenticateCalls)
	assert.Equal(t, 1, client.createRealmCalls)

	require.Len(t, client.importClientPayloads, 2)
	assert.Equal(t, "openid-connect", client.importClientPayloads[0]["protocol"])
	assert.Equal(t, "saml", client.importClientPayloads[1]["protocol"])

	assert.Equal(t, 3, client.createGroupCalls)
	assert.Equal(t, 3, client.createUserCalls)
	assert.Equal(t, 3, client.getGroupsCalls)
	assert.Equal(t, 3, client.addUserToGroupCalls)
	assert.Equal(t, 0, client.getUsersCalls, "should not need the existing-user lookup when CreateUser succeeds")

	assert.Equal(t, 1, client.fetchDescriptorCalls)
	assert.Equal(t, "<xml/>", result.XML)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("<xml/>")), result.B64)
}

func TestSetup_FallsBackToLookupWhenUserAlreadyExists(t *testing.T) {
	client := &fakeKeycloakClient{
		baseURL:          "http://keycloak.example",
		createUserReturn: func(int) string { return "" }, // simulate "already exists"
	}
	svc := keycloaksetup.New(client, nil, testSettings())

	_, err := svc.Setup(context.Background(), "admin", "pass")
	require.NoError(t, err)

	assert.Equal(t, 3, client.getUsersCalls)
	assert.Equal(t, 3, client.addUserToGroupCalls, "should still assign the looked-up user to its group")
}

func TestSetup_RefusesIncompleteSettingsBeforeTouchingKeycloak(t *testing.T) {
	cases := map[string]func(*keycloaksetup.Settings){
		"realm":             func(s *keycloaksetup.Settings) { s.RealmName = "" },
		"client id":         func(s *keycloaksetup.Settings) { s.ClientID = "" },
		"client secret":     func(s *keycloaksetup.Settings) { s.ClientSecret = " " },
		"email domain":      func(s *keycloaksetup.Settings) { s.EmailDomain = "" },
		"operator username": func(s *keycloaksetup.Settings) { s.Operator.Username = "" },
		"operator names":    func(s *keycloaksetup.Settings) { s.Operator.FirstName, s.Operator.LastName = "", "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			client := &fakeKeycloakClient{baseURL: "http://keycloak.example"}
			s := testSettings()
			mutate(&s)
			_, err := keycloaksetup.New(client, nil, s).Setup(context.Background(), "admin", "pass")
			require.Error(t, err)
			assert.Equal(t, 0, client.authenticateCalls, "fails before touching Keycloak")
		})
	}
}
