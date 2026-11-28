package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	codexreview "github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type boundReviewChat struct {
	sqliteReviewChatController
	beforeStart func(ReviewerChatStart)
	alive       bool
	stopCount   int
}

func (c *boundReviewChat) StartReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	c.beforeStart(cfg)
	providerID, err := c.sqliteReviewChatController.StartReviewChat(ctx, cfg)
	if err != nil {
		return "", err
	}
	if _, err := c.store.ClaimReviewChatController(ctx, cfg.ReviewID, providerID, "chat-generation", time.Now()); err != nil {
		return "", err
	}
	c.alive = true
	return providerID, nil
}

func (c *boundReviewChat) RestoreReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	return c.StartReviewChat(ctx, cfg)
}

func (c *boundReviewChat) ReviewChatAlive(string) bool { return c.alive }

func (c *boundReviewChat) StopReviewChat(context.Context, string) error {
	c.stopCount++
	c.alive = false
	return nil
}

func TestBoundReviewerKeepsAccountAndSettingsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	worker := liveWorker()
	worker.ReviewerHarness = domain.ReviewerCodex
	seedReviewWorker(t, store, worker)
	sha := strings.Repeat("a", 40)
	binding := domain.ReviewerLaunchBinding{AccountID: "enrolled-reviewer", Model: "gpt-6.2-sol", Effort: "low"}
	opts := TriggerOptions{
		Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceChat,
		PRURL: "https://github.com/o/r/pull/1", ExpectedHeadSHA: sha, ReviewerAccountID: binding.AccountID,
		Config: domain.AgentConfig{Model: binding.Model, Effort: binding.Effort},
	}
	resolvable := true
	resolve := func(_ context.Context, id string) (ports.ReviewerAccountLaunch, error) {
		if !resolvable || id != binding.AccountID {
			return ports.ReviewerAccountLaunch{}, errors.New("private provider output")
		}
		return ports.ReviewerAccountLaunch{Env: map[string]string{"CODEX_HOME": "/accounts/reviewer", "OPENAI_API_KEY": ""}, Email: "reviewer@example.test"}, nil
	}
	t.Setenv("CODEX_HOME", "/accounts/worker-or-default")
	worker.ReviewerConfig = domain.AgentConfig{Model: "preference", Effort: "high"}
	newEngine := func() (*Engine, *boundReviewChat) {
		chat := &boundReviewChat{sqliteReviewChatController: sqliteReviewChatController{store: store}}
		launcher := NewLauncher(singleReviewerResolver{reviewer: codexreview.New()}, nil, dataDir,
			WithReviewerChat(chat), WithReviewerAccountEnv(resolve))
		engine := New(Deps{Store: store, Sessions: fakeSessions{rec: worker, ok: true}, PRs: prAt(sha), Launcher: launcher})
		return engine, chat
	}
	assertLaunch := func(cfg ReviewerChatStart, providerID string) {
		t.Helper()
		if !cfg.PinnedSettings || cfg.ReviewerAccountEmail != "reviewer@example.test" || cfg.Env["CODEX_HOME"] != "/accounts/reviewer" ||
			cfg.Env["OPENAI_API_KEY"] != "" || cfg.Model != binding.Model || cfg.Effort != binding.Effort ||
			cfg.ProviderConversationID != providerID {
			t.Fatalf("unexpected reviewer launch: pinned=%v model=%q effort=%q provider=%q",
				cfg.PinnedSettings, cfg.Model, cfg.Effort, cfg.ProviderConversationID)
		}
		row, found, err := store.GetReviewByID(ctx, cfg.ReviewID)
		if err != nil || !found || row.LaunchBinding != binding || row.ReviewerLaunchID == "" ||
			row.InterfaceMode != domain.ReviewerInterfaceChat || row.ProviderConversationID != providerID {
			t.Fatalf("binding was not checkpointed before controller startup: %+v, %v", row, err)
		}
	}
	engine, chat := newEngine()
	chat.beforeStart = func(cfg ReviewerChatStart) { assertLaunch(cfg, "") }

	wrongHead := opts
	wrongHead.ExpectedHeadSHA = strings.Repeat("b", 40)
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, wrongHead); !errors.Is(err, ErrReviewHeadMismatch) {
		t.Fatalf("head mismatch: %v", err)
	}
	wrongMode := opts
	wrongMode.InterfaceMode = domain.ReviewerInterfaceTUI
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, wrongMode); !errors.Is(err, ErrReviewerAccountUnsupported) {
		t.Fatalf("unsupported mode: %v", err)
	}
	resolvable = false
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, opts); !errors.Is(err, ErrReviewerAccountUnavailable) || strings.Contains(err.Error(), "private provider") {
		t.Fatalf("unavailable account: %v", err)
	}
	if rows, err := store.ListReviewsBySession(ctx, worker.ID); err != nil || len(rows) != 0 || chat.alive {
		t.Fatalf("rejected trigger changed reviewer state: %v, %v", rows, err)
	}
	resolvable = true
	result, err := engine.TriggerWithOptions(ctx, worker.ID, opts)
	if err != nil || !result.Created || result.Run.TargetSHA != sha || !chat.alive {
		t.Fatalf("pinned trigger did not start the expected head: %+v, %v", result, err)
	}
	incompatible := opts
	incompatible.Config.Effort = "high"
	incompatible.Rerun = true
	if _, err := engine.TriggerWithOptions(ctx, worker.ID, incompatible); !errors.Is(err, ErrReviewAlreadyRunning) || chat.stopCount != 0 {
		t.Fatalf("incompatible trigger disturbed the active reviewer: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	worker.ReviewerConfig = domain.AgentConfig{Model: "new-default", Effort: "medium"}
	t.Setenv("CODEX_HOME", "/accounts/new-default")
	engine, chat = newEngine()
	chat.beforeStart = func(cfg ReviewerChatStart) { assertLaunch(cfg, "provider-conversation") }
	resolvable = false
	if err := engine.RecoverChatReviewers(ctx); !errors.Is(err, ErrReviewerAccountUnavailable) || strings.Contains(err.Error(), "private provider") || chat.alive {
		t.Fatalf("unavailable recovery: live=%v err=%v", chat.alive, err)
	}
	resolvable = true
	if err := engine.RecoverChatReviewers(ctx); err != nil || !chat.alive {
		t.Fatalf("pinned recovery did not restore the reviewer: live=%v err=%v", chat.alive, err)
	}
}
