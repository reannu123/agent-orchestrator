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
	beforeStart    func(ReviewerChatStart)
	preflightErr   error
	startErr       error
	initialSendErr error
	alive          bool
	stopCount      int
	stopErr        error
}

func (c *boundReviewChat) PreflightReviewChat(context.Context, domain.AgentHarness, string) error {
	return c.preflightErr
}

func (c *boundReviewChat) StartReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	c.beforeStart(cfg)
	if c.startErr != nil {
		return "", c.startErr
	}
	providerID, err := c.sqliteReviewChatController.StartReviewChat(ctx, cfg)
	if err != nil {
		return "", err
	}
	if _, err := c.store.ClaimReviewChatController(ctx, cfg.ReviewID, providerID, "chat-generation", time.Now()); err != nil {
		return "", err
	}
	c.alive = true
	if c.initialSendErr != nil {
		// Like the daemon adapter, try stopping after a failed dispatch and
		// return a launch error without a handle even if stop also fails.
		_ = c.StopReviewChat(ctx, cfg.ReviewID)
		return "", c.initialSendErr
	}
	return providerID, nil
}

func (c *boundReviewChat) RestoreReviewChat(ctx context.Context, cfg ReviewerChatStart) (string, error) {
	return c.StartReviewChat(ctx, cfg)
}

func (c *boundReviewChat) ReviewChatAlive(string) bool { return c.alive }

func (c *boundReviewChat) StopReviewChat(context.Context, string) error {
	c.stopCount++
	if c.stopErr != nil {
		return c.stopErr
	}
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

type boundReviewWriteFailure struct {
	*sqlite.Store
	afterSpawn bool
	operation  string
	err        error
}

func (s *boundReviewWriteFailure) UpsertReview(ctx context.Context, review domain.Review) error {
	if s.afterSpawn && s.operation == "persist review" {
		return s.err
	}
	return s.Store.UpsertReview(ctx, review)
}

func (s *boundReviewWriteFailure) TransitionReviewRunsForOlderSHA(ctx context.Context, id domain.SessionID, prURL, sha string, from []domain.ReviewRunStatus, to domain.ReviewRunStatus, patch domain.ReviewRunPatch) ([]string, error) {
	if s.afterSpawn && s.operation == "supersede older runs" {
		return nil, s.err
	}
	return s.Store.TransitionReviewRunsForOlderSHA(ctx, id, prURL, sha, from, to, patch)
}

func (s *boundReviewWriteFailure) TransitionReviewRun(ctx context.Context, id string, from []domain.ReviewRunStatus, to domain.ReviewRunStatus, patch domain.ReviewRunPatch) (bool, error) {
	if s.afterSpawn && s.operation == "mark run running" && to == domain.ReviewRunRunning {
		return false, s.err
	}
	return s.Store.TransitionReviewRun(ctx, id, from, to, patch)
}

func TestBoundReviewerPostSpawnFailureRestoresPreviousLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, operation  string
		previousUnbound  bool
		shutdownFails    bool
		initialSendFails bool
	}{
		{name: "supersede older runs", operation: "supersede older runs"},
		{name: "persist review", operation: "persist review"},
		{name: "mark run running", operation: "mark run running"},
		{name: "restore unbound reviewer", operation: "persist review", previousUnbound: true},
		{name: "shutdown unconfirmed", operation: "persist review", shutdownFails: true},
		{name: "initial send and shutdown fail", shutdownFails: true, initialSendFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := newSQLiteReviewStore(t)
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerCodex
			seedReviewWorker(t, store, worker)
			now := time.Now()
			previous := domain.Review{
				ID: "previous-review", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
				InterfaceMode: domain.ReviewerInterfaceChat, ReviewerActivityState: domain.ActivityIdle,
				AgentSessionID: "old-thread", ProviderConversationID: "old-thread", ReviewerLaunchID: "old-launch",
				LaunchBinding: domain.ReviewerLaunchBinding{AccountID: "previous-account", Model: "gpt-6.2-sol", Effort: "low"},
				CreatedAt:     now, UpdatedAt: now,
			}
			if tc.shutdownFails {
				previous.LaunchBinding.AccountID = "replacement-account"
				previous.LaunchBinding.Effort = "high"
			}
			if tc.previousUnbound {
				previous.LaunchBinding = domain.ReviewerLaunchBinding{}
			}
			if err := store.UpsertReview(ctx, previous); err != nil {
				t.Fatal(err)
			}
			conversation, err := store.CreateReviewConversation(ctx, "review-conversation", previous.ID, worker.ProjectID, worker.ID, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ClaimReviewChatController(ctx, previous.ID, previous.ProviderConversationID, "old-generation", now); err != nil {
				t.Fatal(err)
			}

			previousSettings := domain.ConversationSettings{
				Model: "previous-model", ReasoningEffort: "high", ApprovalMode: domain.PermissionModeAuto,
			}
			if err := store.SetConversationSettings(ctx, conversation.ID, previousSettings, now); err != nil {
				t.Fatal(err)
			}

			fault := &boundReviewWriteFailure{Store: store, operation: tc.operation, err: errors.New("post-spawn write failed")}
			chat := &boundReviewChat{sqliteReviewChatController: sqliteReviewChatController{store: store}, alive: true}
			extraStop := 0
			if tc.initialSendFails {
				chat.initialSendErr = errors.New("initial send failed")
				extraStop = 1
			}
			chat.beforeStart = func(cfg ReviewerChatStart) {
				row, found, err := store.GetReviewByID(ctx, cfg.ReviewID)
				if err != nil || !found || row.LaunchBinding.AccountID != "replacement-account" ||
					row.ReviewerLaunchID == previous.ReviewerLaunchID || row.ProviderConversationID != "" {
					t.Fatalf("replacement launch was not checkpointed: %+v, %v", row, err)
				}
				if err := store.SetConversationSettings(ctx, conversation.ID, domain.ConversationSettings{
					Model: cfg.Model, ReasoningEffort: cfg.Effort, ApprovalMode: domain.PermissionModeAuto,
				}, now); err != nil {
					t.Fatal(err)
				}
				if err := store.CreateAndActivateReviewConversationBranch(ctx, cfg.ReviewID, domain.ConversationBranch{
					ID: "replacement-branch", ConversationID: conversation.ID, SessionID: worker.ID, ReviewID: cfg.ReviewID,
					ProviderConversationID: "provider-conversation", ParentBranchID: conversation.ActiveBranchID,
					CreatedAt: now,
				}, "replacement-generation", now); err != nil {
					t.Fatal(err)
				}
				fault.afterSpawn = true
				if tc.shutdownFails {
					chat.stopErr = errors.New("replacement shutdown unconfirmed")
				}
			}
			resolve := func(context.Context, string) (ports.ReviewerAccountLaunch, error) {
				return ports.ReviewerAccountLaunch{
					Env: map[string]string{"CODEX_HOME": "/accounts/replacement"}, Email: "replacement@example.test",
				}, nil
			}
			launcher := NewLauncher(singleReviewerResolver{reviewer: codexreview.New()}, nil, t.TempDir(),
				WithReviewerChat(chat), WithReviewerAccountEnv(resolve))
			sha := strings.Repeat("a", 40)
			engine := New(Deps{Store: fault, Sessions: store, PRs: prAt(sha), Launcher: launcher})
			opts := TriggerOptions{
				Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceChat,
				PRURL: "https://github.com/o/r/pull/1", ExpectedHeadSHA: sha, ReviewerAccountID: "replacement-account",
				Config: domain.AgentConfig{Model: "gpt-6.2-sol", Effort: "low"},
			}
			_, err = engine.TriggerWithOptions(ctx, worker.ID, opts)
			if tc.shutdownFails {
				gotLaunchError := errors.Is(err, fault.err)
				if tc.initialSendFails {
					// The launcher redacts provider errors for bound reviews.
					gotLaunchError = err != nil && strings.Contains(err.Error(), "bound reviewer Chat could not start or resume")
				}
				if !gotLaunchError || !errors.Is(err, chat.stopErr) || !chat.alive || chat.stopCount != 2+extraStop {
					t.Fatalf("expected failed replacement with a surviving host: stops=%d alive=%v err=%v", chat.stopCount, chat.alive, err)
				}
				pending, found, err := store.GetReviewByID(ctx, previous.ID)
				if err != nil || !found || pending.ReviewerLaunchID == previous.ReviewerLaunchID ||
					pending.ProviderConversationID != "provider-conversation" || pending.LaunchBinding.Effort != "low" ||
					pending.ControllerError != domain.ReviewReplacementShutdownPending {
					t.Fatalf("restored the previous tuple before shutdown: %+v, %v", pending, err)
				}

				// A replacement daemon must retry shutdown, never attach to the
				// surviving host, even though both passes use the same account.
				chat.beforeStart = func(ReviewerChatStart) { t.Fatal("restore adopted a surviving replacement host") }
				engine = New(Deps{Store: fault, Sessions: store, PRs: prAt(sha), Launcher: launcher})
				if err := engine.RecoverChatReviewers(ctx); err == nil || !chat.alive || chat.stopCount != 3+extraStop {
					t.Fatalf("boot recovery did not retry shutdown: stops=%d alive=%v err=%v", chat.stopCount, chat.alive, err)
				}
				if result, err := engine.RestoreReviewer(ctx, worker.ID); err == nil || result.Restored || chat.stopCount != 4+extraStop {
					t.Fatalf("explicit restore did not retry shutdown: %+v, %v", result, err)
				}
				if _, err := engine.TriggerWithOptions(ctx, worker.ID, opts); !errors.Is(err, errFailedReplacementShutdown) || chat.stopCount != 5+extraStop {
					t.Fatalf("trigger did not honor the pending shutdown fence: %v", err)
				}
				chat.stopErr = nil
				if result, err := engine.RestoreReviewer(ctx, worker.ID); err != nil || result.Restored || chat.alive || chat.stopCount != 6+extraStop {
					t.Fatalf("confirmed shutdown did not retire the replacement: %+v, %v", result, err)
				}
				retired, found, err := store.GetReviewByID(ctx, previous.ID)
				if err != nil || !found || !retired.IsArchived || retired.ProviderConversationID != "" || retired.ControllerGeneration != "" {
					t.Fatalf("failed replacement checkpoint was not retired: %+v, %v", retired, err)
				}
				return
			}
			if !errors.Is(err, fault.err) || !fault.afterSpawn || chat.alive || chat.stopCount != 2 {
				t.Fatalf("replacement did not fail and stop after spawn: stops=%d alive=%v err=%v", chat.stopCount, chat.alive, err)
			}
			row, found, err := store.GetReviewByID(ctx, previous.ID)
			if err != nil || !found || row.LaunchBinding != previous.LaunchBinding ||
				row.ProviderConversationID != previous.ProviderConversationID || row.AgentSessionID != previous.AgentSessionID ||
				row.ReviewerLaunchID != previous.ReviewerLaunchID || row.ControllerGeneration != "" ||
				row.ReviewerActivityState != domain.ActivityExited {
				t.Fatalf("did not restore the previous launch: %+v, %v", row, err)
			}
			current, err := store.ConversationForReview(ctx, previous.ID)
			if err != nil || current.ActiveBranchID != conversation.ActiveBranchID {
				t.Fatalf("did not restore the prior active branch: %q, %v", current.ActiveBranchID, err)
			}
			if current.Settings != previousSettings {
				t.Fatalf("did not restore previous conversation settings: got %+v, want %+v", current.Settings, previousSettings)
			}
			runs, err := store.ListReviewRunsBySession(ctx, worker.ID)
			if err != nil || len(runs) != 1 || runs[0].Status != domain.ReviewRunFailed ||
				runs[0].FailureReason != domain.ReviewFailureLaunchFailed {
				t.Fatalf("replacement run was not settled: %+v, %v", runs, err)
			}
		})
	}
}

func TestBoundReviewerFirstLaunchFailureRetiresCheckpointAndAllowsRetry(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		preflightErr, startErr error
		wantError              string
		wantReason             domain.ReviewFailureReason
		attempts               int
	}{
		{name: "preflight", preflightErr: errors.New("sandbox unavailable"), wantError: "reviewer preflight", wantReason: domain.ReviewFailurePreflightFailed},
		{name: "app-server start", startErr: ports.ErrChatReviewerAccountMismatch, wantError: ErrReviewerAccountUnavailable.Error(), wantReason: domain.ReviewFailureLaunchFailed, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := newSQLiteReviewStore(t)
			worker := liveWorker()
			worker.ReviewerHarness = domain.ReviewerClaudeCode
			seedReviewWorker(t, store, worker)
			sha := strings.Repeat("a", 40)
			binding := domain.ReviewerLaunchBinding{AccountID: "enrolled-reviewer", Model: "gpt-6.2-sol", Effort: "low"}
			opts := TriggerOptions{
				Harness: domain.ReviewerCodex, InterfaceMode: domain.ReviewerInterfaceChat,
				PRURL: "https://github.com/o/r/pull/1", ExpectedHeadSHA: sha, ReviewerAccountID: binding.AccountID,
				Config: domain.AgentConfig{Model: binding.Model, Effort: binding.Effort}, RejectReviewedHead: true,
			}
			chat := &boundReviewChat{
				sqliteReviewChatController: sqliteReviewChatController{store: store},
				preflightErr:               tc.preflightErr,
				startErr:                   tc.startErr,
			}
			attempts := 0
			chat.beforeStart = func(cfg ReviewerChatStart) {
				attempts++
				row, found, err := store.GetReviewByID(ctx, cfg.ReviewID)
				if err != nil || !found || row.IsArchived || row.LaunchBinding != binding ||
					row.ReviewerLaunchID == "" || row.ProviderConversationID != "" {
					t.Fatalf("first launch was not checkpointed before Chat start: %+v, %v", row, err)
				}
			}
			resolve := func(context.Context, string) (ports.ReviewerAccountLaunch, error) {
				return ports.ReviewerAccountLaunch{
					Env: map[string]string{"CODEX_HOME": "/accounts/reviewer"}, Email: "reviewer@example.test",
				}, nil
			}
			runtime := &fakeRuntime{}
			launcher := NewLauncher(singleReviewerResolver{reviewer: codexreview.New()}, runtime, t.TempDir(),
				WithReviewerChat(chat), WithReviewerAccountEnv(resolve))
			engine := New(Deps{Store: store, Sessions: store, PRs: prAt(sha), Launcher: launcher})

			if _, err := engine.TriggerWithOptions(ctx, worker.ID, opts); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("first launch error = %v, want %s", err, tc.wantError)
			}
			retired, found, err := store.GetReviewBySessionAndHarness(ctx, worker.ID, domain.ReviewerCodex)
			if err != nil || !found || !retired.IsArchived || retired.ReviewerActivityState != domain.ActivityExited ||
				retired.LaunchBinding != (domain.ReviewerLaunchBinding{}) || retired.ReviewerLaunchID != "" ||
				retired.ProviderConversationID != "" || retired.ControllerGeneration != "" || retired.ReviewerHandleID != "" {
				t.Fatalf("first launch checkpoint was not retired: %+v, %v", retired, err)
			}
			runs, err := store.ListReviewRunsBySession(ctx, worker.ID)
			if err != nil || len(runs) != 1 || runs[0].Status != domain.ReviewRunFailed ||
				runs[0].FailureReason != tc.wantReason {
				t.Fatalf("first launch failure was not recorded: %+v, %v", runs, err)
			}
			if _, err := engine.SwitchReviewer(ctx, worker.ID, domain.ReviewerCodex, domain.AgentConfig{}); err != nil {
				t.Fatalf("configure Codex after failed bound launch: %v", err)
			}
			configured, found, err := store.GetReviewByID(ctx, retired.ID)
			if err != nil || !found || !configured.IsArchived || configured.ControllerError != retiredBoundReviewer ||
				runtime.created || attempts != tc.attempts {
				t.Fatalf("configuring Codex reopened the failed reviewer: %+v, %v", configured, err)
			}

			if result, err := engine.RestoreReviewer(ctx, worker.ID); err != nil || result.Restored || attempts != tc.attempts {
				t.Fatalf("restore tried to reopen the retired reviewer: %+v, %v", result, err)
			}

			if _, err := engine.TriggerWithOptions(ctx, worker.ID, TriggerOptions{}); !errors.Is(err, ErrReviewerAccountUnsupported) || runtime.created {
				t.Fatalf("unbound trigger reopened the failed reviewer: %v", err)
			}

			chat.preflightErr, chat.startErr = nil, nil
			result, err := engine.TriggerWithOptions(ctx, worker.ID, opts)
			if err != nil || !result.Created || !chat.alive || attempts != tc.attempts+1 || result.Run.ReviewID != retired.ID {
				t.Fatalf("explicit retry did not reopen the reviewer: %+v, %v", result, err)
			}
		})
	}
}

func TestRecoverChatReviewersRetriesPendingShutdownWithoutProviderThread(t *testing.T) {
	for _, mode := range []domain.ReviewerInterfaceMode{domain.ReviewerInterfaceTUI, domain.ReviewerInterfaceChat} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			store, err := sqlite.Open(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			worker := liveWorker()
			seedReviewWorker(t, store, worker)
			now := time.Now()
			handle := "replacement-terminal"
			if mode == domain.ReviewerInterfaceChat {
				handle = reviewerChatHandlePrefix + "failed-replacement"
			}
			review := domain.Review{
				ID: "failed-replacement", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerCodex,
				InterfaceMode: mode, ControllerError: domain.ReviewReplacementShutdownPending, ReviewerHandleID: handle,
				ReviewerLaunchID: "replacement-launch", ReviewerActivityState: domain.ActivityActive,
				CreatedAt: now, UpdatedAt: now,
			}
			if err := store.UpsertReview(ctx, review); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := sqlite.Open(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			store = reopened

			stopErr := errors.New("replacement still running")
			launcher := &fakeLauncher{destroyErr: stopErr}
			engine := newEngineForTest(store, store, fakePRs{}, fakeProjects{}, launcher)
			if err := engine.RecoverChatReviewers(ctx); !errors.Is(err, stopErr) ||
				launcher.destroyCalls != 1 || launcher.destroyedHandle != handle || launcher.restored || launcher.spawned {
				t.Fatalf("boot recovery did not retry the failed shutdown: calls=%d handle=%q err=%v",
					launcher.destroyCalls, launcher.destroyedHandle, err)
			}
			current, found, err := store.GetReviewByID(ctx, review.ID)
			if err != nil || !found || current.IsArchived || current.ControllerError != domain.ReviewReplacementShutdownPending ||
				current.ReviewerHandleID != handle || current.ReviewerLaunchID != review.ReviewerLaunchID {
				t.Fatalf("pending shutdown checkpoint changed: %+v, %v", current, err)
			}

			launcher.destroyErr = nil
			if err := engine.RecoverChatReviewers(ctx); err != nil || launcher.destroyCalls != 2 ||
				launcher.restored || launcher.spawned {
				t.Fatalf("boot recovery did not complete shutdown: calls=%d err=%v", launcher.destroyCalls, err)
			}
			retired, found, err := store.GetReviewByID(ctx, review.ID)
			if err != nil || !found || !retired.IsArchived || retired.ControllerError != "" ||
				retired.ReviewerHandleID != "" || retired.ReviewerLaunchID != "" {
				t.Fatalf("confirmed shutdown did not retire the reviewer: %+v, %v", retired, err)
			}
			if err := engine.RecoverChatReviewers(ctx); err != nil || launcher.destroyCalls != 2 {
				t.Fatalf("retired reviewer was recovered again: calls=%d err=%v", launcher.destroyCalls, err)
			}
		})
	}
}
