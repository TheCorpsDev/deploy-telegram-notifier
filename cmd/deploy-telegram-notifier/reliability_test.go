package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const secretToken = "123456:SECRET-bot_token"

func releaseEvent(cfg config, service, status, stage string, services ...string) event {
	return event{
		Project: "demo", Service: service, Status: status, Stage: stage, ExpectedServices: services,
		PreviousOnline: true, ReleaseFallback: "sha256:digest", At: cfg.Now(),
		Metadata: metadata{RunID: "7", BuildNumber: "7", Repository: "owner/app", Revision: "abcdef1"},
	}
}

func mustProcess(t *testing.T, cfg config, ev event) {
	t.Helper()
	if err := process(cfg, ev); err != nil {
		t.Fatal(err)
	}
}

// sweepFor runs the sweep once a minute, as the updater does.
func sweepFor(t *testing.T, cfg *config, now *time.Time, minutes int) {
	t.Helper()
	cfg.Now = func() time.Time { return *now }
	for range minutes {
		*now = now.Add(time.Minute)
		if err := runSweep(*cfg); err != nil {
			t.Fatal(err)
		}
	}
}

func titles(messages []string) string {
	var result []string
	for _, message := range messages {
		title, _, _ := strings.Cut(message, "\n")
		result = append(result, title)
	}
	return strings.Join(result, " | ")
}

func TestTelegramErrorsNeverContainTheToken(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, address := range map[string]string{"unreachable": closed.URL, "invalid address": "http://exa mple"} {
		cfg := testConfig(t, address)
		cfg.BotToken = secretToken
		err := sendTelegram(cfg, "message", "", "")
		if err == nil {
			t.Fatalf("%s: want an error", name)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("%s: the token is in the error: %v", name, err)
		}
	}
}

func TestTelegramRedirectIsNotFollowed(t *testing.T) {
	followed := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	telegram := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer telegram.Close()
	if err := sendTelegram(testConfig(t, telegram.URL), "message", "", ""); err == nil || followed {
		t.Fatalf("err = %v, followed = %v", err, followed)
	}
}

func TestRefusedMessageIsSentAsPlainText(t *testing.T) {
	var delivered map[string]any
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if len([]rune(payload["text"].(string))) > 4096 || payload["reply_markup"] != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: message is too long"}`))
			return
		}
		delivered = payload
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer telegram.Close()
	cfg := testConfig(t, telegram.URL)
	ev := releaseEvent(cfg, "api", "succeeded", "healthcheck", "api")
	ev.Metadata.Author = "<Ada> " + strings.Repeat("a", 5000)
	mustProcess(t, cfg, ev)

	text, _ := delivered["text"].(string)
	if !strings.HasPrefix(text, "🟢 Deploy Succeeded\n") || !strings.Contains(text, "Author: <Ada>") || delivered["parse_mode"] != nil {
		t.Fatalf("unexpected plain message: %#v", delivered)
	}
	st, err := loadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Releases["demo:7"].NotifiedSuccess {
		t.Fatal("a message delivered as plain text must not be retried")
	}
}

func TestChatProblemIsRetriedAndExplained(t *testing.T) {
	telegram := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`))
	}))
	defer telegram.Close()
	cfg := testConfig(t, telegram.URL)
	if err := sendTelegram(cfg, "message", "", ""); err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("the reason is missing: %v", err)
	}
	mustProcess(t, cfg, releaseEvent(cfg, "api", "succeeded", "healthcheck", "api"))
	st, err := loadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st.Releases["demo:7"].NotifiedSuccess {
		t.Fatal("the release must stay eligible for a retry")
	}
}

func TestFailedPullThenSuccessIsOneRecoveredRelease(t *testing.T) {
	telegram, messages := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	now := cfg.Now()
	cfg.Now = func() time.Time { return now }

	pull := releaseEvent(cfg, "api", "failed", "pull", "api", "web")
	pull.Metadata = metadata{}
	mustProcess(t, cfg, pull)
	now = now.Add(time.Minute)
	for _, service := range []string{"api", "web"} {
		mustProcess(t, cfg, releaseEvent(cfg, service, "started", "pull", "api", "web"))
		mustProcess(t, cfg, releaseEvent(cfg, service, "succeeded", "healthcheck", "api", "web"))
	}
	sweepFor(t, &cfg, &now, 20)

	if len(*messages) != 2 || !strings.Contains((*messages)[0], "Deploy Failed") || !strings.Contains((*messages)[1], "Deploy Recovered") || !strings.Contains((*messages)[1], "Previously failed at: pull") {
		t.Fatalf("unexpected messages: %#v", *messages)
	}
	st, err := loadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Releases) != 1 || st.Releases["demo:7"] == nil {
		t.Fatalf("the two records were not merged: %#v", st.Releases)
	}
}

// Each service has its own image, so its own digest: the failure of one must
// join the release that the other has already opened.
func TestFailedPullJoinsTheReleaseOpenedByAnotherService(t *testing.T) {
	telegram, messages := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	now := cfg.Now()
	cfg.Now = func() time.Time { return now }
	send := func(service, status, stage string, known bool) {
		ev := releaseEvent(cfg, service, status, stage, "api", "web")
		ev.ReleaseFallback = "sha256:" + service
		if !known {
			ev.Metadata = metadata{}
		}
		mustProcess(t, cfg, ev)
	}
	send("api", "succeeded", "healthcheck", true)
	send("web", "failed", "pull", false)
	now = now.Add(time.Minute)
	send("web", "started", "pull", true)
	send("web", "succeeded", "healthcheck", true)
	sweepFor(t, &cfg, &now, 20)

	if len(*messages) != 2 || !strings.Contains((*messages)[0], "Deploy Failed") || !strings.Contains((*messages)[1], "Deploy Recovered") {
		t.Fatalf("unexpected messages: %s", titles(*messages))
	}
	st, err := loadState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Releases) != 1 || st.Releases["demo:7"] == nil {
		t.Fatalf("the two records were not merged: %#v", st.Releases)
	}
}

func TestReportedFailureIsNotRepeatedBySweep(t *testing.T) {
	telegram, messages := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	now := cfg.Now()
	mustProcess(t, cfg, releaseEvent(cfg, "api", "failed", "migration", "api"))
	sweepFor(t, &cfg, &now, 20)
	if len(*messages) != 1 || !strings.Contains((*messages)[0], "Previous release online: yes") {
		t.Fatalf("unexpected messages: %s", titles(*messages))
	}
}

func TestStuckReleaseIsDelayedThenIncomplete(t *testing.T) {
	telegram, messages := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	now := cfg.Now()
	mustProcess(t, cfg, releaseEvent(cfg, "api", "started", "pull", "api", "web"))
	sweepFor(t, &cfg, &now, 20)
	if len(*messages) != 2 || !strings.Contains((*messages)[0], "Deploy Delayed") || !strings.Contains((*messages)[1], "Stage: release incomplete\nWaiting for: api, web") {
		t.Fatalf("unexpected messages: %#v", *messages)
	}
	// The sweep does not know whether the previous release is still online.
	if strings.Contains((*messages)[1], "Previous release online") {
		t.Fatalf("unfounded statement: %s", (*messages)[1])
	}
}

func TestDamagedStateIsSetAsideAndReportedOnce(t *testing.T) {
	for name, contents := range map[string]string{"empty": "", "truncated": `{"releases":{"demo:1":{"proj`, "other type": `{"releases":[]}`} {
		t.Run(name, func(t *testing.T) {
			telegram, messages := recordingTelegram(t)
			cfg := testConfig(t, telegram.URL)
			path := filepath.Join(cfg.StateDir, stateFileName)
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadState(cfg); !errors.Is(err, errCorruptState) {
				t.Fatalf("err = %v", err)
			}
			mustProcess(t, cfg, releaseEvent(cfg, "api", "failed", "migration", "api"))
			mustProcess(t, cfg, releaseEvent(cfg, "api", "succeeded", "healthcheck", "api"))
			if len(*messages) != 3 || !strings.Contains((*messages)[0], "State Reset") || !strings.Contains((*messages)[2], "Deploy Recovered") {
				t.Fatalf("unexpected messages: %s", titles(*messages))
			}
			if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != contents {
				t.Fatalf("the damaged file was not kept: %q, %v", kept, err)
			}
		})
	}
}

func TestIdleSweepDoesNotRewriteTheState(t *testing.T) {
	telegram, _ := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	mustProcess(t, cfg, releaseEvent(cfg, "api", "succeeded", "healthcheck", "api"))
	path := filepath.Join(cfg.StateDir, stateFileName)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := runSweep(cfg); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the state file was replaced although nothing changed")
	}
}

func TestPendingFindsReleaseWithoutRunID(t *testing.T) {
	telegram, _ := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	pending := func() error {
		return runPending(cfg, []string{"--project", "demo"}, strings.NewReader(`[{"Config":{"Labels":{"org.opencontainers.image.revision":"abcdef1"}}}]`))
	}
	ev := releaseEvent(cfg, "api", "failed", "healthcheck", "api")
	ev.Metadata = metadata{Revision: "abcdef1"}
	mustProcess(t, cfg, ev)
	if err := pending(); err != nil {
		t.Fatalf("the failed release must be pending: %v", err)
	}
	ev.Status = "succeeded"
	mustProcess(t, cfg, ev)
	if pending() == nil {
		t.Fatal("the recovered release must not be pending")
	}
}

func TestScenariosLeaveTheRealStateAlone(t *testing.T) {
	telegram, messages := recordingTelegram(t)
	cfg := testConfig(t, telegram.URL)
	mustProcess(t, cfg, releaseEvent(cfg, "api", "started", "pull", "api"))
	path := filepath.Join(cfg.StateDir, stateFileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"failure": "Deploy Failed", "recovery": "Deploy Recovered", "delayed": "Deploy Delayed", "rollback": "Rollback Succeeded"}
	for scenario, title := range want {
		*messages = nil
		if err := runTest(cfg, []string{"--scenario", scenario}); err != nil {
			t.Fatal(err)
		}
		if len(*messages) == 0 || !strings.Contains((*messages)[len(*messages)-1], title) || strings.Contains(strings.Join(*messages, ""), "Project: demo") {
			t.Fatalf("%s: unexpected messages: %s", scenario, titles(*messages))
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("a test scenario changed the real state")
	}
}

func TestSettingsComeFromTheEnvironmentThenTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notifier.env")
	contents := "# comment\n; comment\n\nTELEGRAM_BOT_TOKEN=\"" + secretToken + "\"\nTELEGRAM_CHAT_ID = '-100'\nTELEGRAM_MESSAGE_THREAD_ID=42\r\nDEPLOY_NOTIFIER_DELAY_THRESHOLD=7m\nnot a setting\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "TELEGRAM_API_BASE_URL", "DEPLOY_NOTIFIER_STATE_DIR", "DEPLOY_NOTIFIER_APP_URL", "DEPLOY_NOTIFIER_DELAY_THRESHOLD"} {
		t.Setenv(name, "")
	}
	t.Setenv("DEPLOY_NOTIFIER_ENV_FILE", path)
	t.Setenv("TELEGRAM_MESSAGE_THREAD_ID", "43")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BotToken != secretToken || cfg.ChatID != "-100" || cfg.ThreadID != "43" || cfg.DelayThreshold != 7*time.Minute {
		t.Fatalf("unexpected settings: chat %q, thread %q, delay %s", cfg.ChatID, cfg.ThreadID, cfg.DelayThreshold)
	}
	t.Setenv("DEPLOY_NOTIFIER_ENV_FILE", path+".missing")
	if _, err := loadConfig(); err == nil {
		t.Fatal("a configured file that does not exist must be an error")
	}
}
