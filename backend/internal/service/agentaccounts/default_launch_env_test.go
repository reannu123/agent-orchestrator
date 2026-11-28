package agentaccounts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestDefaultLaunchEnvFollowsNewTaskAccount(t *testing.T) {
	ctx := context.Background()
	store := &memStore{
		accounts: []domain.AgentAccount{
			{ID: "team", Provider: domain.AgentAccountProviderClaude, Home: "/accounts/team", Email: "team@example.com"},
			{ID: "max", Provider: domain.AgentAccountProviderClaude, Home: "/accounts/max", Email: "max@example.com"},
		},
		defaults: map[domain.AgentAccountProvider]string{domain.AgentAccountProviderClaude: "team"},
		bindings: map[domain.SessionID]string{},
	}
	provider := &fakeClaude{signedInAs: map[string]string{"/accounts/team": "team@example.com", "/accounts/max": "max@example.com"}}
	svc := New(store, []ports.AgentAccountProviderCLI{provider}, t.TempDir(), nil, nil)
	assertHome := func(want string) {
		t.Helper()
		env, err := svc.DefaultLaunchEnv(ctx, domain.HarnessClaudeCode)
		if err != nil || env["CLAUDE_CONFIG_DIR"] != want {
			t.Fatalf("discovery home = %q, error = %v; want %q", env["CLAUDE_CONFIG_DIR"], err, want)
		}
		if len(store.bindings) != 0 {
			t.Fatal("discovery bound a session")
		}
	}
	assertHome("/accounts/team")
	if err := svc.SetDefault(ctx, "max"); err != nil {
		t.Fatal(err)
	}
	assertHome("/accounts/max")
	delete(provider.signedInAs, "/accounts/max")
	if _, err := svc.List(ctx, true); err != nil {
		t.Fatal(err)
	}
	assertHome("/accounts/team")
	delete(provider.signedInAs, "/accounts/team")
	if _, err := svc.List(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DefaultLaunchEnv(ctx, domain.HarnessClaudeCode); !errors.Is(err, ports.ErrAgentAccountDefaultUnusable) {
		t.Fatalf("unusable accounts error = %v", err)
	}
}

func TestDefaultLaunchEnvLeavesComputerLoginUnchanged(t *testing.T) {
	svc := New(&memStore{}, []ports.AgentAccountProviderCLI{&fakeClaude{}}, t.TempDir(), nil, nil)
	for _, harness := range []domain.AgentHarness{domain.HarnessClaudeCode, domain.HarnessCodex, "other"} {
		env, err := svc.DefaultLaunchEnv(context.Background(), harness)
		if err != nil || len(env) != 0 {
			t.Fatalf("computer login env = %v, error = %v", env, err)
		}
	}
}

type fakeCodex struct{ fakeClaude }

func (*fakeCodex) Provider() domain.AgentAccountProvider { return domain.AgentAccountProviderCodex }

func TestCustomCodexModelProviderStartsOnSignedOutDefault(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	store := &memStore{bindings: map[domain.SessionID]string{}}
	svc := New(store, []ports.AgentAccountProviderCLI{&fakeCodex{}}, t.TempDir(), nil, nil)
	if _, err := svc.List(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.BindSession(ctx, "openai", domain.HarnessCodex, ""); !errors.Is(err, ports.ErrAgentAccountDefaultUnusable) {
		t.Fatalf("signed-out default with the OpenAI provider: %v", err)
	}

	config := "model_provider = \"litellm\"\n[model_providers.litellm]\nenv_key = \"LITELLM_API_KEY\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	device := domain.DeviceAgentAccountID(domain.AgentAccountProviderCodex)
	if err := svc.BindSession(ctx, "litellm", domain.HarnessCodex, ""); err != nil || store.bindings["litellm"] != device {
		t.Fatalf("bind with a custom provider = %q, %v; want %q", store.bindings["litellm"], err, device)
	}
}

type reviewerCodexProvider struct{ fakeCodex }

func (p *reviewerCodexProvider) ReviewerIdentity(ctx context.Context, home string) (domain.AgentAccountIdentityCheck, error) {
	return p.Identity(ctx, home)
}

func (*reviewerCodexProvider) LaunchEnv(home string) map[string]string {
	return map[string]string{"CODEX_HOME": home, "OPENAI_API_KEY": ""}
}

func TestReviewerLaunchEnvUsesOnlyExplicitEnrolledLogin(t *testing.T) {
	ctx := context.Background()
	codex := domain.AgentAccountProviderCodex
	store := &memStore{
		accounts: []domain.AgentAccount{
			{ID: "worker", Provider: codex, Home: "/accounts/worker", Email: "worker@example.com"},
			{ID: "review", Provider: codex, Home: "/accounts/review", Email: "review@example.com"},
			{ID: "other-provider", Provider: domain.AgentAccountProviderClaude, Home: "/accounts/claude", Email: "review@example.com"},
		},
		defaults: map[domain.AgentAccountProvider]string{codex: "review"},
		bindings: map[domain.SessionID]string{"worker-1": "worker"},
	}
	provider := &reviewerCodexProvider{}
	provider.signedInAs = map[string]string{"/accounts/review": "review@example.com", "/accounts/worker": "worker@example.com"}
	svc := New(store, []ports.AgentAccountProviderCLI{provider}, t.TempDir(), nil, nil)
	assertReviewer := func() {
		t.Helper()
		env, err := svc.ReviewerLaunchEnv(ctx, "review")
		if err != nil || env.Env["CODEX_HOME"] != "/accounts/review" || env.Email != "review@example.com" || store.bindings["worker-1"] != "worker" || len(store.bindings) != 1 {
			t.Fatalf("reviewer account launch changed ownership or used the wrong login: %v", err)
		}
	}
	assertReviewer()
	store.defaults[codex] = "worker"
	assertReviewer()
	for _, id := range []string{"", "missing", "/accounts/review", domain.DeviceAgentAccountID(codex), "other-provider"} {
		if env, err := svc.ReviewerLaunchEnv(ctx, id); !errors.Is(err, ports.ErrAgentAccountUnknown) || env.Env != nil || env.Email != "" {
			t.Fatalf("explicit account should be rejected: %v", err)
		}
	}
	provider.signedInAs["/accounts/review"] = "different@example.com"
	if env, err := svc.ReviewerLaunchEnv(ctx, "review"); !errors.Is(err, ports.ErrAgentAccountSignedOut) || env.Env != nil || env.Email != "" {
		t.Fatalf("identity mismatch should be rejected: %v", err)
	}
	provider.failing = map[string]bool{"/accounts/review": true}
	if env, err := svc.ReviewerLaunchEnv(ctx, "review"); !errors.Is(err, ports.ErrAgentAccountSignedOut) || env.Env != nil || env.Email != "" {
		t.Fatalf("failed fresh identity probe should be rejected: %v", err)
	}
}
