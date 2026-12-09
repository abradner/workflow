package workflows_test

import (
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"

	"github.com/abradner/workflow/internal/activities"
	"github.com/abradner/workflow/internal/config"
	"github.com/abradner/workflow/internal/workflows"
)

func TestSetupKeycloakWorkflow_DryRunDoesNothing(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.SetupKeycloakEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", DestDir: "/dest"})
	mockLoadConfig(env, a, cfg)

	// No other activities mocked: SetupKeycloak's provisioning work all
	// lives in the commit phase, which dry-run skips
	// entirely - any activity call here (besides LoadConfig, which always
	// runs) would fail the test.
	env.ExecuteWorkflow(workflows.SetupKeycloakWorkflow, workflows.SetupKeycloakInput{DryRun: true})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var result workflows.SetupKeycloakResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.True(t, result.DryRun)
	require.Equal(t, 0, result.EnvironmentsSucceeded)
}

func TestSetupKeycloakWorkflow_ProvisionsAReadyEnvironment(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.SetupKeycloakEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{
		Environments: []string{"dev4"},
		ProjectName:  "team-project",
		TLD:          "f-ck.xyz",
		DestDir:      "/dest",
	})
	mockLoadConfig(env, a, cfg)

	env.OnActivity(a.CheckKeycloakReady, mock.Anything, mock.Anything).
		Return(activities.CheckKeycloakReadyResult{Ready: true}, nil)
	// RunKeycloakSetup loads the admin credentials itself (see its doc
	// comment) rather than receiving them as input, so the mock only needs
	// to match on BaseURL.
	env.OnActivity(a.RunKeycloakSetup, mock.Anything, activities.RunKeycloakSetupInput{
		BaseURL: "https://keycloak.team-project.dev4.f-ck.xyz",
	}).Return(activities.RunKeycloakSetupResult{XML: "<xml/>", B64: "PHhtbC8+"}, nil)

	var written []activities.FileWrite
	env.OnActivity(a.WriteFiles, mock.Anything, mock.MatchedBy(func(in activities.WriteFilesInput) bool {
		written = in.Files
		return true
	})).Return(nil)

	env.ExecuteWorkflow(workflows.SetupKeycloakWorkflow, workflows.SetupKeycloakInput{DryRun: false})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var result workflows.SetupKeycloakResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, 1, result.EnvironmentsAttempted)
	require.Equal(t, 1, result.EnvironmentsSucceeded)

	require.Len(t, written, 2)
	paths := map[string]string{written[0].Path: written[0].Content, written[1].Path: written[1].Content}
	require.Equal(t, "<xml/>", paths["/dest/keycloak/overlay/dev4/sso.xml"])
	require.Equal(t, "PHhtbC8+", paths["/dest/keycloak/overlay/dev4/sso.xml.b64"])
}

func TestSetupKeycloakWorkflow_OneEnvironmentFailingDoesNotStopTheOthers(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.SetupKeycloakEnvWorkflow)
	var a *activities.Activities

	cfg := withKeycloakNames(config.Config{Environments: []string{"dev-broken", "dev-ok"}, ProjectName: "team-project", TLD: "f-ck.xyz", DestDir: "/dest"})
	mockLoadConfig(env, a, cfg)

	// dev-broken never becomes ready - the workflow gives up after
	// keycloakReadyMaxAttempts polls (durable-timer waits between them,
	// which the test environment fast-forwards through).
	env.OnActivity(a.CheckKeycloakReady, mock.Anything, mock.MatchedBy(func(in activities.CheckKeycloakReadyInput) bool {
		return in.BaseURL == "https://keycloak.team-project.dev-broken.f-ck.xyz"
	})).Return(activities.CheckKeycloakReadyResult{Ready: false}, nil)

	env.OnActivity(a.CheckKeycloakReady, mock.Anything, mock.MatchedBy(func(in activities.CheckKeycloakReadyInput) bool {
		return in.BaseURL == "https://keycloak.team-project.dev-ok.f-ck.xyz"
	})).Return(activities.CheckKeycloakReadyResult{Ready: true}, nil)

	env.OnActivity(a.RunKeycloakSetup, mock.Anything, mock.Anything).
		Return(activities.RunKeycloakSetupResult{XML: "<xml/>", B64: "PHhtbC8+"}, nil)
	env.OnActivity(a.WriteFiles, mock.Anything, mock.Anything).Return(nil)

	env.ExecuteWorkflow(workflows.SetupKeycloakWorkflow, workflows.SetupKeycloakInput{DryRun: false})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var result workflows.SetupKeycloakResult
	require.NoError(t, env.GetWorkflowResult(&result))
	require.Equal(t, 2, result.EnvironmentsAttempted)
	require.Equal(t, 1, result.EnvironmentsSucceeded, "dev-ok should succeed even though dev-broken never became ready")
}

// withKeycloakNames fills the Keycloak settings with neutral fixtures.
func withKeycloakNames(cfg config.Config) config.Config {
	cfg.KeycloakRealm = "example-realm"
	cfg.KeycloakClientID = "Example Client"
	cfg.KeycloakGroupDNs = []string{"CN=Example_Admins", "CN=Example_Team", "CN=Example_ReadOnly"}
	cfg.KeycloakHostPrefix = "keycloak"
	cfg.KeycloakAppDir = "keycloak"
	cfg.KeycloakUserEmailDomain = "example.org"
	cfg.KeycloakOperatorUsername = "operator"
	cfg.KeycloakOperatorFirstName = "The"
	cfg.KeycloakOperatorLastName = "Operator"
	return cfg
}

func TestSetupKeycloakWorkflow_MissingKeycloakSettingsFailsClearly(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflows.SetupKeycloakEnvWorkflow)
	var a *activities.Activities

	// No Keycloak settings at all; no other activity may run.
	mockLoadConfig(env, a, config.Config{Environments: []string{"dev4"}, ProjectName: "team-project", TLD: "f-ck.xyz", DestDir: "/dest"})

	env.ExecuteWorkflow(workflows.SetupKeycloakWorkflow, workflows.SetupKeycloakInput{DryRun: true})

	require.True(t, env.IsWorkflowCompleted())
	err := env.GetWorkflowError()
	require.Error(t, err)
	for _, name := range []string{"KEYCLOAK_REALM", "KEYCLOAK_CLIENT_ID", "KEYCLOAK_HOST_PREFIX", "KEYCLOAK_APP_DIR"} {
		require.Contains(t, err.Error(), name)
	}
}
