package workflows_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	"github.com/abradner/workflow/internal/activities"
	"github.com/abradner/workflow/internal/config"
	"github.com/abradner/workflow/internal/domain"
	"github.com/abradner/workflow/internal/workflows"
)

func TestSync1PasswordWorkflow_FansOutOneChildPerEnvironment(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{
		SourceEnv:    "dev4",
		Environments: []string{"dev4", "dev5"},
		ProjectName:  "team-project",
		TLD:          "f-ck.xyz",
		OPVaultName:  "Tooling",
	})

	mockLoadConfig(env, a, cfg)

	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.MatchedBy(func(in activities.FetchSamlCredentialsInput) bool {
		return in.BaseURL == "https://keycloak.team-project.dev4.f-ck.xyz" && in.RealmName == "example-realm"
	})).Return(activities.FetchSamlCredentialsResult{Credentials: &domain.SamlCredentials{PublicKey: "fresh_key", SSOXML: "<xml/>"}}, nil)

	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.MatchedBy(func(in activities.FetchSamlCredentialsInput) bool {
		return in.BaseURL == "https://keycloak.team-project.dev5.f-ck.xyz"
	})).Return(activities.FetchSamlCredentialsResult{Credentials: nil}, nil)

	// SyncEnvSecrets bundles extraction, mapping, and ingestion into one
	// activity specifically so the actual secret values never appear as an
	// activity result or workflow input - see its doc comment in
	// internal/activities/activities.go. That means this workflow-level
	// test can only assert on what gets passed *into* it (each
	// environment's own KCPublicKey, correctly PEM-formatted where a fresh
	// key was found) - the actual mapping/injection behavior has its own
	// coverage in internal/activities/activities_test.go.
	var kcPublicKeys = map[string]string{}
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.MatchedBy(func(in activities.SyncEnvSecretsInput) bool {
		kcPublicKeys[in.TargetEnv] = in.KCPublicKey
		return in.ProjectName == "team-project" && in.SourceEnv == "dev4"
	})).Return(activities.SyncEnvSecretsResult{SecretsExtracted: 1}, nil)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{DryRun: false})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var result workflows.Sync1PasswordResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, 1, result.SecretsExtracted)
	require.Equal(t, 2, result.EnvironmentsSynced)

	expectedPEM := domain.SamlCredentials{PublicKey: "fresh_key"}.PEMPublicKey()
	require.Equal(t, expectedPEM, kcPublicKeys["dev4"], "dev4 has fresh Keycloak credentials, PEM-formatted")
	require.Equal(t, "", kcPublicKeys["dev5"], "dev5 had no reachable Keycloak, so no key is passed")
}

func TestSync1PasswordWorkflow_DryRunStillSyncsPerEnvironment(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev4", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", OPVaultName: "Tooling"})
	mockLoadConfig(env, a, cfg)

	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.Anything).
		Return(activities.FetchSamlCredentialsResult{Credentials: nil}, nil)

	// DryRun still flows through to SyncEnvSecrets - the activity itself
	// decides whether to skip the actual 1Password write (see
	// TestSyncEnvSecrets_DryRunSkipsIngestion), so this mock must still be
	// hit with DryRun: true.
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.MatchedBy(func(in activities.SyncEnvSecretsInput) bool {
		return in.DryRun
	})).Return(activities.SyncEnvSecretsResult{SecretsExtracted: 1}, nil)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{DryRun: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var result workflows.Sync1PasswordResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.True(t, result.DryRun)
	require.Equal(t, 1, result.SecretsExtracted)
}

// TestSync1PasswordWorkflow_SyncFailureIsNotRetried is the regression test
// for the "op item create isn't idempotent" fix: SyncEnvSecrets (which ends
// with `op item create`) must run with retries disabled, unlike every other
// activity in this workflow, so a failure never risks creating a duplicate
// 1Password item behind the scenes.
func TestSync1PasswordWorkflow_SyncFailureIsNotRetried(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev4", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", OPVaultName: "Tooling"})
	mockLoadConfig(env, a, cfg)

	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.Anything).
		Return(activities.FetchSamlCredentialsResult{Credentials: nil}, nil)
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.Anything).
		Return(activities.SyncEnvSecretsResult{}, errors.New("op item create: some transient failure"))

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{DryRun: false})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertActivityNumberOfCalls(t, "SyncEnvSecrets", 1)
}

// An unset OP_VAULT_NAME fails before any child starts. Without the parent
// guard this would surface as one identical error per environment, each after
// its child had already fetched SAML credentials.
func TestSync1PasswordWorkflow_RefusesToRunWithNoVault(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	a := &activities.Activities{}

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev4", Environments: []string{"dev4", "dev5"}, ProjectName: "team-project", TLD: "f-ck.xyz"})
	mockLoadConfig(env, a, cfg)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{})

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	assert.Contains(t, env.GetWorkflowError().Error(), "OP_VAULT_NAME")
	env.AssertNotCalled(t, "SyncEnvSecrets", mock.Anything, mock.Anything)
}

// Dry-run plans without a vault: nothing is written, so nothing needs one.
func TestSync1PasswordWorkflow_DryRunDoesNotRequireAVault(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	a := &activities.Activities{}

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev4", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz"})
	mockLoadConfig(env, a, cfg)
	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.Anything).
		Return(activities.FetchSamlCredentialsResult{}, nil)
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.Anything).
		Return(activities.SyncEnvSecretsResult{SecretsExtracted: 3}, nil)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{DryRun: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}

// prune-1p is the only way fields get deleted, and it is a separate command
// rather than a flag precisely so it cannot happen by accident. This asserts
// the flag actually reaches the activity that acts on it.
func TestSync1PasswordWorkflow_PruneReachesTheActivity(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	a := &activities.Activities{}

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev3", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", OPVaultName: "Tooling"})
	mockLoadConfig(env, a, cfg)
	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.Anything).
		Return(activities.FetchSamlCredentialsResult{}, nil)

	var got activities.SyncEnvSecretsInput
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { got = args.Get(1).(activities.SyncEnvSecretsInput) }).
		Return(activities.SyncEnvSecretsResult{SecretsExtracted: 1, StaleFields: 2}, nil)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{Prune: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	assert.True(t, got.Prune, "prune-1p must reach the activity that deletes")
}

// The default must stay non-destructive: nothing infers pruning.
func TestSync1PasswordWorkflow_DoesNotPruneByDefault(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	a := &activities.Activities{}

	cfg := withKeycloakNames(config.Config{SourceEnv: "dev3", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", OPVaultName: "Tooling"})
	mockLoadConfig(env, a, cfg)
	env.OnActivity(a.FetchSamlCredentials, mock.Anything, mock.Anything).
		Return(activities.FetchSamlCredentialsResult{}, nil)

	var got activities.SyncEnvSecretsInput
	env.OnActivity(a.SyncEnvSecrets, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { got = args.Get(1).(activities.SyncEnvSecretsInput) }).
		Return(activities.SyncEnvSecretsResult{SecretsExtracted: 1}, nil)

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{})

	require.True(t, env.IsWorkflowCompleted())
	assert.False(t, got.Prune, "sync-1p must never delete")
}

// Regression for a silent-data-loss path: Sync1PasswordEnvInput is serialized
// into Temporal history, so its field NAMES are wire format. Renaming
// ExactSecrets to ExactSecretNames without pinning the wire name meant a child
// started by a previous release would decode it as empty, skip those secrets,
// classify their vault fields stale, and let prune-1p delete them.
//
// It does not fail loudly - that was the assumption that made this look
// acceptable. It succeeds with the field empty.
func TestSync1PasswordEnvInput_WireNamesAreStable(t *testing.T) {
	// A payload as an earlier release recorded it.
	recorded := []byte(`{
		"ProjectName":"team-project","VaultName":"Tooling",
		"ExactSecrets":["dev/cache/app-dev3-ro"],
		"SourceEnv":"dev3","TargetEnv":"dev4"
	}`)

	var in workflows.Sync1PasswordEnvInput
	require.NoError(t, json.Unmarshal(recorded, &in))

	assert.Equal(t, []string{"dev/cache/app-dev3-ro"}, in.ExactSecretNames,
		"history written before the rename must still decode; empty here means prune-1p deletes those fields")
}

func TestSync1PasswordWorkflow_MissingKeycloakSettingsFailsClearly(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.Sync1PasswordEnvWorkflow)
	var a *activities.Activities

	mockLoadConfig(env, a, config.Config{SourceEnv: "dev4", Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", OPVaultName: "Tooling"})

	env.ExecuteWorkflow(workflows.Sync1PasswordWorkflow, workflows.Sync1PasswordInput{DryRun: true})

	require.True(t, env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	require.Error(t, err)
	require.Contains(t, err.Error(), "KEYCLOAK_REALM")
	require.Contains(t, err.Error(), "KEYCLOAK_HOST_PREFIX")
}
