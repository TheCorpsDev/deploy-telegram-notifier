package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultEnvFile  = "/etc/deploy-telegram-notifier.env"
	defaultStateDir = "/var/lib/deploy-telegram-notifier"
	stateFileName   = "state.json"
	stateMaxAge     = 30 * 24 * time.Hour
	releaseTimeout  = 10 * time.Minute
	delayThreshold  = 5 * time.Minute

	// Telegram accepts 4096 UTF-16 units, at most two for each character.
	plainMessageLimit = 2000
)

var errCorruptState = errors.New("the state file is not valid")

type config struct {
	BotToken       string
	ChatID         string
	ThreadID       string
	StateDir       string
	AppURL         string
	DelayThreshold time.Duration
	TelegramAPIURL string
	HTTPClient     *http.Client
	Now            func() time.Time
}

type metadata struct {
	Repository  string
	Branch      string
	BuildNumber string
	RunID       string
	PipelineURL string
	Commit      string
	Author      string
	Revision    string
}

type event struct {
	Project          string
	Service          string
	Status           string
	Stage            string
	ExpectedServices []string
	HealthURL        string
	AppURL           string
	PreviousOnline   bool
	Reason           string
	ReleaseFallback  string
	Metadata         metadata
	At               time.Time
}

type serviceState struct {
	Status string    `json:"status"`
	Stage  string    `json:"stage"`
	At     time.Time `json:"at"`
}

type release struct {
	Project           string                  `json:"project"`
	ReleaseID         string                  `json:"releaseId"`
	Metadata          metadata                `json:"metadata"`
	ExpectedServices  []string                `json:"expectedServices"`
	HealthURL         string                  `json:"healthUrl,omitempty"`
	AppURL            string                  `json:"appUrl,omitempty"`
	StartedAt         time.Time               `json:"startedAt"`
	UpdatedAt         time.Time               `json:"updatedAt"`
	Services          map[string]serviceState `json:"services"`
	NotifiedSuccess   bool                    `json:"notifiedSuccess"`
	NotifiedDelayed   bool                    `json:"notifiedDelayed"`
	NotifiedFailures  map[string]bool         `json:"notifiedFailures"`
	PreviousRevision  string                  `json:"previousRevision,omitempty"`
	PreviousReleaseID string                  `json:"previousReleaseId,omitempty"`
	Rollback          bool                    `json:"rollback"`
	LastFailureStage  string                  `json:"lastFailureStage,omitempty"`
	LastFailureAt     time.Time               `json:"lastFailureAt,omitempty"`
	// SupersededBy is the key of a newer release of the same project and
	// repository. A superseded release never sends further notifications:
	// the newer one reports the final outcome instead.
	SupersededBy string   `json:"supersededBy,omitempty"`
	Supersedes   []string `json:"supersedes,omitempty"`
}

type state struct {
	Releases map[string]*release `json:"releases"`
	// saved is the content of the state file, so that saveState can skip the
	// write when nothing changed.
	saved []byte
}

type notification struct {
	Kind       string
	ReleaseKey string
	FailureKey string
	Service    string
	Stage      string
	Reason     string
	PreviousOK bool
}

type dockerImage struct {
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func main() {
	if len(os.Args) < 2 {
		fatal("usage: deploy-telegram-notifier <event|pending|sweep|history|test|install|version>")
	}
	// version and install never talk to Telegram: they run inside the
	// installer container, which has no notifier configuration.
	switch os.Args[1] {
	case "version":
		fmt.Println(version)
		return
	case "install":
		terminated := notifyTermination()
		executable, err := os.Executable()
		if err == nil {
			err = runInstall(os.Args[2:], executable, os.Stdout, terminated)
		}
		if err != nil {
			fatal(err.Error())
		}
		return
	}
	cfg, err := loadConfig()
	if err != nil {
		fatal(err.Error())
	}

	switch os.Args[1] {
	case "event":
		err = runEvent(cfg, os.Args[2:], os.Stdin)
	case "pending":
		err = runPending(cfg, os.Args[2:], os.Stdin)
	case "sweep":
		err = runSweep(cfg)
	case "history":
		err = runHistory(cfg, os.Args[2:])
	case "test":
		err = runTest(cfg, os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fatal(err.Error())
	}
}

func fatal(message string) {
	fmt.Fprintln(os.Stderr, "deploy-telegram-notifier:", message)
	os.Exit(1)
}

// loadSettings returns the lookup used for every setting: the process
// environment first, then the protected configuration file. The notifier reads
// the file itself so that the updater does not need the bot token in its own
// environment, which every command it starts would inherit.
func loadSettings() (func(string) string, error) {
	path := os.Getenv("DEPLOY_NOTIFIER_ENV_FILE")
	required := path != ""
	if !required {
		path = defaultEnvFile
	}
	contents, err := os.ReadFile(path)
	if err != nil && required {
		return nil, fmt.Errorf("read DEPLOY_NOTIFIER_ENV_FILE: %w", err)
	}
	values := parseEnvFile(string(contents))
	return func(name string) string {
		if value := os.Getenv(name); value != "" {
			return value
		}
		return values[name]
	}, nil
}

// parseEnvFile reads the KEY=VALUE lines of a systemd environment file.
func parseEnvFile(contents string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		values[strings.TrimSpace(name)] = value
	}
	return values
}

func loadConfig() (config, error) {
	getenv, err := loadSettings()
	if err != nil {
		return config{}, err
	}
	stateDir := getenv("DEPLOY_NOTIFIER_STATE_DIR")
	if stateDir == "" {
		stateDir = defaultStateDir
	}
	delay := delayThreshold
	if value := getenv("DEPLOY_NOTIFIER_DELAY_THRESHOLD"); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed <= 0 {
			return config{}, fmt.Errorf("DEPLOY_NOTIFIER_DELAY_THRESHOLD must be a positive duration")
		}
		delay = parsed
	}
	cfg := config{
		BotToken:       getenv("TELEGRAM_BOT_TOKEN"),
		ChatID:         getenv("TELEGRAM_CHAT_ID"),
		ThreadID:       getenv("TELEGRAM_MESSAGE_THREAD_ID"),
		StateDir:       stateDir,
		AppURL:         getenv("DEPLOY_NOTIFIER_APP_URL"),
		DelayThreshold: delay,
		TelegramAPIURL: getenv("TELEGRAM_API_BASE_URL"),
		HTTPClient:     &http.Client{Timeout: 10 * time.Second},
		Now:            func() time.Time { return time.Now().UTC() },
	}
	if cfg.TelegramAPIURL == "" {
		cfg.TelegramAPIURL = "https://api.telegram.org"
	}
	if cfg.BotToken == "" || cfg.ChatID == "" {
		return config{}, fmt.Errorf("TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID are required")
	}
	if _, err := url.ParseRequestURI(cfg.TelegramAPIURL); err != nil {
		return config{}, fmt.Errorf("TELEGRAM_API_BASE_URL is invalid: %w", err)
	}
	if cfg.AppURL != "" && !validHTTPURL(cfg.AppURL) {
		return config{}, fmt.Errorf("DEPLOY_NOTIFIER_APP_URL is invalid")
	}
	return cfg, nil
}

func runEvent(cfg config, args []string, input io.Reader) error {
	flags := flag.NewFlagSet("event", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	project := flags.String("project", "", "project name")
	service := flags.String("service", "", "service name")
	status := flags.String("status", "", "started, succeeded, or failed")
	stage := flags.String("stage", "", "deployment stage")
	expected := flags.String("expected-services", "", "comma-separated service names")
	healthURL := flags.String("health-url", "", "public health URL")
	appURL := flags.String("app-url", "", "public application URL")
	previousOnline := flags.Bool("previous-online", false, "whether the prior release is still online")
	fallback := flags.String("release-fallback", "", "release identifier when image metadata is unavailable")
	reason := flags.String("reason", "", "safe, short failure reason")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *project == "" || *service == "" {
		return fmt.Errorf("--project and --service are required")
	}
	if *status != "started" && *status != "succeeded" && *status != "failed" {
		return fmt.Errorf("--status must be started, succeeded, or failed")
	}
	meta, err := readMetadata(input)
	if err != nil {
		return fmt.Errorf("read image metadata: %w", err)
	}
	services := splitCSV(*expected)
	if len(services) == 0 {
		services = []string{*service}
	}
	return process(cfg, event{
		Project: *project, Service: *service, Status: *status, Stage: *stage,
		ExpectedServices: services, HealthURL: *healthURL, AppURL: *appURL, PreviousOnline: *previousOnline,
		ReleaseFallback: *fallback, Reason: *reason, Metadata: meta, At: cfg.Now(),
	})
}

func runSweep(cfg config) error {
	st, err := openState(cfg)
	if err != nil {
		return err
	}
	now := cfg.Now()
	cleanup(st, now)
	var notifications []notification
	for key, rel := range st.Releases {
		// A reported failure already told that this release is not online: a
		// delay or timeout message about it would only repeat the news.
		if rel.NotifiedSuccess || rel.SupersededBy != "" || hasNotifiedFailure(rel) {
			continue
		}
		if now.Sub(rel.StartedAt) >= cfg.DelayThreshold && !rel.NotifiedDelayed {
			notifications = append(notifications, notification{Kind: "delayed", ReleaseKey: key})
		}
		if now.Sub(rel.StartedAt) >= releaseTimeout {
			notifications = append(notifications, notification{Kind: "incomplete", ReleaseKey: key, FailureKey: "incomplete", Stage: "release incomplete"})
		}
	}
	return persistAndSend(cfg, st, notifications)
}

func runHistory(cfg config, args []string) error {
	flags := flag.NewFlagSet("history", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	project := flags.String("project", "", "optional project name")
	limit := flags.Int("limit", 20, "maximum number of releases")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *limit <= 0 {
		return fmt.Errorf("--limit must be positive")
	}
	st, err := loadState(cfg)
	if err != nil {
		return err
	}
	items := make([]*release, 0, len(st.Releases))
	for _, rel := range st.Releases {
		if *project == "" || rel.Project == *project {
			items = append(items, rel)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].UpdatedAt.After(items[j].UpdatedAt) })
	fmt.Fprintln(os.Stdout, "TIME\tSTATUS\tPROJECT\tBUILD\tREVISION\tDURATION")
	for index, rel := range items {
		if index >= *limit {
			break
		}
		fmt.Fprintf(os.Stdout, "%s\t%s\t%s\t#%s\t%s\t%s\n",
			rel.UpdatedAt.Local().Format(time.RFC3339), historyStatus(rel), rel.Project,
			fallback(rel.Metadata.BuildNumber, "?"), shortRevision(rel.Metadata.Revision), rel.UpdatedAt.Sub(rel.StartedAt).Round(time.Second))
	}
	return nil
}

// runPending exits successfully only while a known release still needs a
// terminal notification. The updater asks at every cycle, for containers that
// already run the latest image: this is how it retries a failed health check
// without turning its polling into uptime monitoring.
func runPending(cfg config, args []string, input io.Reader) error {
	flags := flag.NewFlagSet("pending", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	project := flags.String("project", "", "project name")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *project == "" {
		return fmt.Errorf("--project is required")
	}
	meta, err := readMetadata(input)
	if err != nil {
		return fmt.Errorf("read image metadata: %w", err)
	}
	if meta.RunID == "" && meta.Revision == "" {
		return fmt.Errorf("release metadata is unavailable")
	}
	st, err := loadState(cfg)
	if err != nil {
		return err
	}
	rel := findRelease(st, *project, meta)
	if rel == nil || rel.NotifiedSuccess || rel.SupersededBy != "" {
		return fmt.Errorf("release is not pending")
	}
	return nil
}

// findRelease looks up the release of a running image. Without a run ID the
// events are stored under the image digest, which the image does not contain:
// the latest release of the same revision is the one.
func findRelease(st *state, project string, meta metadata) *release {
	if meta.RunID != "" {
		return st.Releases[project+":"+meta.RunID]
	}
	var latest *release
	for _, rel := range st.Releases {
		if rel.Project != project || rel.Metadata.RunID != "" || rel.Metadata.Revision != meta.Revision {
			continue
		}
		if latest == nil || rel.StartedAt.After(latest.StartedAt) {
			latest = rel
		}
	}
	return latest
}

func runTest(cfg config, args []string) error {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	scenario := flags.String("scenario", "", "failure, recovery, delayed, or rollback")
	appURL := flags.String("app-url", "", "optional public application URL for the test button")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *appURL != "" {
		if !validHTTPURL(*appURL) {
			return fmt.Errorf("--app-url is invalid")
		}
		cfg.AppURL = *appURL
	}
	if *scenario == "" {
		message := "<b>🟢 Deploy Telegram Notifier test</b>\n\nThe Telegram delivery configuration is working."
		if err := sendTelegram(cfg, message, "", cfg.AppURL); err != nil {
			return err
		}
		fmt.Println("test notification sent")
		return nil
	}

	// The scenarios move the clock and rewrite the state: they work on a
	// temporary copy, so they never touch a deployment in progress.
	stateDir, err := os.MkdirTemp("", "deploy-notifier-test-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stateDir)
	cfg.StateDir = stateDir

	now := cfg.Now()
	runID := fmt.Sprintf("test-%s-%d", *scenario, now.UnixNano())
	project := "deploy-notifier-test-" + *scenario
	meta := metadata{Repository: "example/deploy-notifier", Branch: "test", BuildNumber: "0", RunID: runID, PipelineURL: "https://github.com/example/deploy-notifier/actions", Commit: "synthetic notification test", Author: "Deploy Telegram Notifier", Revision: "test000"}
	eventFor := func(service, status, stage, reason string) event {
		return event{Project: project, Service: service, Status: status, Stage: stage, Reason: reason, ExpectedServices: []string{"api", "web"}, PreviousOnline: true, Metadata: meta, At: cfg.Now()}
	}
	switch *scenario {
	case "failure":
		if err := process(cfg, eventFor("api", "failed", "migration", "synthetic migration failure")); err != nil {
			return err
		}
	case "recovery":
		if err := process(cfg, eventFor("api", "failed", "healthcheck", "synthetic healthcheck failure")); err != nil {
			return err
		}
		if err := process(cfg, eventFor("api", "succeeded", "healthcheck", "")); err != nil {
			return err
		}
		if err := process(cfg, eventFor("web", "succeeded", "healthcheck", "")); err != nil {
			return err
		}
	case "delayed":
		if err := process(cfg, eventFor("api", "started", "pull", "")); err != nil {
			return err
		}
		cfg.Now = func() time.Time { return now.Add(cfg.DelayThreshold + time.Second) }
		if err := runSweep(cfg); err != nil {
			return err
		}
	case "rollback":
		deployTestRelease := func(id, revision string) error {
			meta.RunID, meta.Revision = id, revision
			for _, service := range []string{"api", "web"} {
				if err := process(cfg, eventFor(service, "succeeded", "healthcheck", "")); err != nil {
					return err
				}
			}
			now = now.Add(time.Second)
			cfg.Now = func() time.Time { return now }
			return nil
		}
		if err := deployTestRelease(runID+"-first", "aaaaaaa"); err != nil {
			return err
		}
		if err := deployTestRelease(runID+"-second", "bbbbbbb"); err != nil {
			return err
		}
		if err := deployTestRelease(runID+"-rollback", "aaaaaaa"); err != nil {
			return err
		}
	default:
		return fmt.Errorf("--scenario must be failure, recovery, delayed, or rollback")
	}
	fmt.Printf("%s test notification sent\n", *scenario)
	return nil
}

func process(cfg config, ev event) error {
	st, err := openState(cfg)
	if err != nil {
		return err
	}
	cleanup(st, ev.At)
	key, rel := getRelease(st, ev)
	rel.UpdatedAt = ev.At
	mergeMetadata(&rel.Metadata, ev.Metadata)
	if ev.HealthURL != "" {
		rel.HealthURL = ev.HealthURL
	}
	if ev.AppURL != "" {
		rel.AppURL = ev.AppURL
	}
	rel.ExpectedServices = unionServices(rel.ExpectedServices, ev.ExpectedServices)
	rel.Services[ev.Service] = serviceState{Status: ev.Status, Stage: ev.Stage, At: ev.At}

	var notifications []notification
	if rel.SupersededBy != "" {
		// A newer release already replaced this one: keep its history, stay silent.
	} else if ev.Status == "failed" {
		failureKey := ev.Service + ":" + ev.Stage
		if !rel.NotifiedFailures[failureKey] {
			notifications = append(notifications, notification{Kind: "failure", ReleaseKey: key, FailureKey: failureKey, Service: ev.Service, Stage: ev.Stage, Reason: ev.Reason, PreviousOK: ev.PreviousOnline})
		}
	} else if ev.Status == "succeeded" && allSucceeded(rel) && !rel.NotifiedSuccess {
		if err := checkPublicHealth(cfg, rel.HealthURL); err != nil {
			failureKey := "public-health"
			if !rel.NotifiedFailures[failureKey] {
				notifications = append(notifications, notification{Kind: "failure", ReleaseKey: key, FailureKey: failureKey, Service: "web", Stage: "public health check", Reason: err.Error(), PreviousOK: false})
			}
		} else {
			kind := "success"
			if hasNotifiedFailure(rel) {
				kind = "recovered"
			} else if rel.Rollback {
				kind = "rollback"
			}
			notifications = append(notifications, notification{Kind: kind, ReleaseKey: key})
		}
	}
	return persistAndSend(cfg, st, notifications)
}

func getRelease(st *state, ev event) (string, *release) {
	releaseID := ev.Metadata.RunID
	if releaseID == "" {
		releaseID = ev.ReleaseFallback
	}
	if releaseID == "" {
		releaseID = ev.Metadata.Revision
	}
	if releaseID == "" {
		releaseID = "unknown"
	}
	key := ev.Project + ":" + releaseID
	early := takeEarlyRelease(st, ev, key)
	if existing := st.Releases[key]; existing != nil {
		existing.absorb(early)
		return key, existing
	}
	rel := &release{
		Project: ev.Project, ReleaseID: releaseID, Metadata: ev.Metadata,
		ExpectedServices: unionServices(nil, ev.ExpectedServices), HealthURL: ev.HealthURL, AppURL: ev.AppURL,
		StartedAt: ev.At, UpdatedAt: ev.At, Services: map[string]serviceState{}, NotifiedFailures: map[string]bool{},
	}
	if previous := latestSuccessful(st, ev.Project, ""); previous != nil {
		rel.PreviousRevision = previous.Metadata.Revision
		rel.PreviousReleaseID = previous.ReleaseID
		rel.Rollback = ev.Metadata.Revision != "" && ev.Metadata.Revision != previous.Metadata.Revision && hasSuccessfulRevision(st, ev.Project, ev.Metadata.Revision)
	}
	rel.absorb(early)
	supersede(st, key, rel)
	st.Releases[key] = rel
	return key, rel
}

// takeEarlyRelease removes and returns what was recorded about this image
// before its metadata was available. A failed pull knows only the digest; when
// the same digest is deployed later, its events carry the run ID and the two
// records are one release.
func takeEarlyRelease(st *state, ev event, key string) *release {
	earlyKey := ev.Project + ":" + ev.ReleaseFallback
	early := st.Releases[earlyKey]
	if early == nil || earlyKey == key {
		return nil
	}
	delete(st.Releases, earlyKey)
	return early
}

// absorb merges the history of an early release, so that a success after a
// reported failure is announced as a recovery.
func (rel *release) absorb(early *release) {
	if early == nil {
		return
	}
	if early.StartedAt.Before(rel.StartedAt) {
		rel.StartedAt = early.StartedAt
	}
	for service, status := range early.Services {
		if _, known := rel.Services[service]; !known {
			rel.Services[service] = status
		}
	}
	for failure := range early.NotifiedFailures {
		rel.NotifiedFailures[failure] = true
	}
	rel.NotifiedDelayed = rel.NotifiedDelayed || early.NotifiedDelayed
	if early.LastFailureAt.After(rel.LastFailureAt) {
		rel.LastFailureStage, rel.LastFailureAt = early.LastFailureStage, early.LastFailureAt
	}
}

// supersede links a newly seen release to the other releases of the same
// project and repository. Older releases still waiting for an outcome are
// replaced by the new one, because the shared image tag already points past
// them and they can never become fully healthy. A release that turns up
// after a newer one (a late event) is itself marked as superseded.
func supersede(st *state, key string, rel *release) {
	if rel.Metadata.RunID == "" {
		return
	}
	for otherKey, other := range st.Releases {
		if other.Project != rel.Project || other.Metadata.RunID == "" || other.Metadata.Repository != rel.Metadata.Repository {
			continue
		}
		if isNewer(other, rel) {
			if rel.SupersededBy == "" {
				rel.SupersededBy = otherKey
			}
			continue
		}
		if other.NotifiedSuccess || other.SupersededBy != "" {
			continue
		}
		other.SupersededBy = key
		rel.Supersedes = appendUnique(rel.Supersedes, other.Supersedes...)
		rel.Supersedes = appendUnique(rel.Supersedes, buildLabel(other))
	}
	sort.Strings(rel.Supersedes)
}

// isNewer reports whether a was published after b. Build numbers of the same
// repository are authoritative; without them the first time each release was
// seen decides, and a tie favours the release seen last (b).
func isNewer(a, b *release) bool {
	aBuild, aErr := strconv.Atoi(a.Metadata.BuildNumber)
	bBuild, bErr := strconv.Atoi(b.Metadata.BuildNumber)
	if aErr == nil && bErr == nil && aBuild != bBuild {
		return aBuild > bBuild
	}
	return a.StartedAt.After(b.StartedAt)
}

func buildLabel(rel *release) string {
	if rel.Metadata.BuildNumber != "" {
		return "#" + rel.Metadata.BuildNumber
	}
	return shortRevision(rel.Metadata.Revision)
}

func appendUnique(items []string, values ...string) []string {
	for _, value := range values {
		found := false
		for _, item := range items {
			if item == value {
				found = true
				break
			}
		}
		if !found {
			items = append(items, value)
		}
	}
	return items
}

func latestSuccessful(st *state, project, skipKey string) *release {
	var latest *release
	for key, rel := range st.Releases {
		if key == skipKey || rel.Project != project || !rel.NotifiedSuccess {
			continue
		}
		if latest == nil || rel.UpdatedAt.After(latest.UpdatedAt) {
			latest = rel
		}
	}
	return latest
}

func hasSuccessfulRevision(st *state, project, revision string) bool {
	for _, rel := range st.Releases {
		if rel.Project == project && rel.NotifiedSuccess && rel.Metadata.Revision == revision {
			return true
		}
	}
	return false
}

func hasNotifiedFailure(rel *release) bool {
	return len(rel.NotifiedFailures) > 0
}

func allSucceeded(rel *release) bool {
	for _, service := range rel.ExpectedServices {
		if rel.Services[service].Status != "succeeded" {
			return false
		}
	}
	return len(rel.ExpectedServices) > 0
}

func historyStatus(rel *release) string {
	if rel.NotifiedSuccess {
		if hasNotifiedFailure(rel) {
			return "recovered"
		}
		if rel.Rollback {
			return "rollback"
		}
		return "succeeded"
	}
	if rel.SupersededBy != "" {
		return "superseded"
	}
	if hasNotifiedFailure(rel) {
		return "failed"
	}
	if rel.NotifiedDelayed {
		return "delayed"
	}
	return "in progress"
}

func persistAndSend(cfg config, st *state, notifications []notification) error {
	if err := saveState(cfg, st); err != nil {
		return err
	}
	for _, item := range notifications {
		rel := st.Releases[item.ReleaseKey]
		if rel == nil {
			continue
		}
		message := formatNotification(rel, item, cfg.Now())
		appURL := rel.AppURL
		if appURL == "" {
			appURL = cfg.AppURL
		}
		if err := sendTelegram(cfg, message, rel.Metadata.PipelineURL, appURL); err != nil {
			fmt.Fprintln(os.Stderr, "deploy-telegram-notifier: Telegram delivery failed:", err)
			continue
		}
		switch item.Kind {
		case "success", "recovered", "rollback":
			rel.NotifiedSuccess = true
		case "delayed":
			rel.NotifiedDelayed = true
		case "failure", "incomplete":
			rel.NotifiedFailures[item.FailureKey] = true
			rel.LastFailureStage = item.Stage
			rel.LastFailureAt = cfg.Now()
		}
	}
	return saveState(cfg, st)
}

// openState loads the state for a command that is going to update it. A
// damaged file would silence every future notification, so it is set aside,
// reported once, and replaced by an empty state.
func openState(cfg config) (*state, error) {
	st, err := loadState(cfg)
	if !errors.Is(err, errCorruptState) {
		return st, err
	}
	path := filepath.Join(cfg.StateDir, stateFileName)
	if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
		return nil, fmt.Errorf("%w, and it cannot be set aside: %v", err, renameErr)
	}
	fmt.Fprintln(os.Stderr, "deploy-telegram-notifier: state reset:", err)
	message := "<b>🟠 Deploy Notifier State Reset</b>\n\nThe state file was damaged. It is kept as " + html.EscapeString(path) + ".corrupt and the release history starts again."
	if sendErr := sendTelegram(cfg, message, "", ""); sendErr != nil {
		fmt.Fprintln(os.Stderr, "deploy-telegram-notifier: Telegram delivery failed:", sendErr)
	}
	return &state{Releases: map[string]*release{}}, nil
}

func loadState(cfg config) (*state, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	contents, err := os.ReadFile(filepath.Join(cfg.StateDir, stateFileName))
	if os.IsNotExist(err) {
		return &state{Releases: map[string]*release{}}, nil
	}
	if err != nil {
		return nil, err
	}
	st := &state{saved: contents}
	if err := json.Unmarshal(contents, st); err != nil {
		return nil, fmt.Errorf("%w: %v", errCorruptState, err)
	}
	if st.Releases == nil {
		st.Releases = map[string]*release{}
	}
	for key, rel := range st.Releases {
		if rel == nil {
			delete(st.Releases, key)
			continue
		}
		if rel.Services == nil {
			rel.Services = map[string]serviceState{}
		}
		if rel.NotifiedFailures == nil {
			rel.NotifiedFailures = map[string]bool{}
		}
	}
	return st, nil
}

func saveState(cfg config, st *state) error {
	contents, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if bytes.Equal(contents, st.saved) {
		return nil
	}
	temp, err := os.CreateTemp(cfg.StateDir, ".state-*.json")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(contents); err != nil {
		temp.Close()
		return err
	}
	// Without this, a power loss right after the rename can leave an empty file.
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, filepath.Join(cfg.StateDir, stateFileName)); err != nil {
		return err
	}
	st.saved = contents
	return nil
}

func cleanup(st *state, now time.Time) {
	for key, rel := range st.Releases {
		if now.Sub(rel.UpdatedAt) > stateMaxAge {
			delete(st.Releases, key)
		}
	}
}

func readMetadata(input io.Reader) (metadata, error) {
	contents, err := io.ReadAll(input)
	if err != nil {
		return metadata{}, err
	}
	if len(bytes.TrimSpace(contents)) == 0 {
		return metadata{}, nil
	}
	var images []dockerImage
	if err := json.Unmarshal(contents, &images); err != nil {
		return metadata{}, err
	}
	if len(images) == 0 {
		return metadata{}, nil
	}
	labels := images[0].Config.Labels
	return metadata{
		Repository:  labels["io.github.deploy-notifier.repository"],
		Branch:      labels["io.github.deploy-notifier.branch"],
		BuildNumber: labels["io.github.deploy-notifier.build-number"],
		RunID:       labels["io.github.deploy-notifier.run-id"],
		PipelineURL: labels["io.github.deploy-notifier.pipeline-url"],
		Commit:      labels["io.github.deploy-notifier.commit"],
		Author:      labels["io.github.deploy-notifier.author"],
		Revision:    labels["org.opencontainers.image.revision"],
	}, nil
}

func mergeMetadata(target *metadata, incoming metadata) {
	if incoming.Repository != "" {
		target.Repository = incoming.Repository
	}
	if incoming.Branch != "" {
		target.Branch = incoming.Branch
	}
	if incoming.BuildNumber != "" {
		target.BuildNumber = incoming.BuildNumber
	}
	if incoming.RunID != "" {
		target.RunID = incoming.RunID
	}
	if incoming.PipelineURL != "" {
		target.PipelineURL = incoming.PipelineURL
	}
	if incoming.Commit != "" {
		target.Commit = incoming.Commit
	}
	if incoming.Author != "" {
		target.Author = incoming.Author
	}
	if incoming.Revision != "" {
		target.Revision = incoming.Revision
	}
}

func splitCSV(value string) []string {
	var result []string
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			result = append(result, item)
		}
	}
	return unionServices(nil, result)
}

func unionServices(existing, incoming []string) []string {
	set := map[string]bool{}
	for _, item := range append(append([]string{}, existing...), incoming...) {
		if item != "" {
			set[item] = true
		}
	}
	result := make([]string, 0, len(set))
	for item := range set {
		result = append(result, item)
	}
	sort.Strings(result)
	return result
}

func checkPublicHealth(cfg config, healthURL string) error {
	if healthURL == "" {
		return nil
	}
	parsed, err := url.Parse(healthURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return fmt.Errorf("invalid public health URL")
	}
	parsed.Path = "/" + strings.TrimLeft(parsed.Path, "/")
	healthURL = parsed.String()
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		response, err := cfg.HTTPClient.Get(healthURL)
		if err == nil && response != nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("unexpected status %d", response.StatusCode)
		}
		lastErr = err
		if attempt < 4 {
			time.Sleep(2 * time.Second)
		}
	}
	return lastErr
}

func formatNotification(rel *release, item notification, now time.Time) string {
	switch item.Kind {
	case "success":
		return "<b>🟢 Deploy Succeeded</b>\n\n" + details(rel, "") + "\nDuration: " + html.EscapeString(now.Sub(rel.StartedAt).Round(time.Second).String()) + "\nServices: " + html.EscapeString(strings.Join(rel.ExpectedServices, ", "))
	case "recovered":
		return "<b>🟡 Deploy Recovered</b>\n\n" + details(rel, "") + "\nPreviously failed at: " + html.EscapeString(fallback(rel.LastFailureStage, "Unknown")) + "\nRecovery duration: " + html.EscapeString(recoveryDuration(rel, now)) + "\nTotal duration: " + html.EscapeString(now.Sub(rel.StartedAt).Round(time.Second).String()) + "\nServices: " + html.EscapeString(strings.Join(rel.ExpectedServices, ", "))
	case "rollback":
		return "<b>↩️ Rollback Succeeded</b>\n\n" + details(rel, "") + "\nFrom: " + html.EscapeString(shortRevision(rel.PreviousRevision)) + "\nTo: " + html.EscapeString(shortRevision(rel.Metadata.Revision)) + "\nDuration: " + html.EscapeString(now.Sub(rel.StartedAt).Round(time.Second).String()) + "\nServices: " + html.EscapeString(strings.Join(rel.ExpectedServices, ", "))
	case "delayed":
		return "<b>🟠 Deploy Delayed</b>\n\n" + details(rel, "") + "\nWaiting for: " + html.EscapeString(strings.Join(waitingServices(rel), ", ")) + "\nElapsed: " + html.EscapeString(now.Sub(rel.StartedAt).Round(time.Second).String())
	case "incomplete":
		return "<b>🔴 Deploy Failed</b>\n\n" + details(rel, "") + "\nStage: " + html.EscapeString(item.Stage) + "\nWaiting for: " + html.EscapeString(strings.Join(waitingServices(rel), ", ")) + "\nElapsed: " + html.EscapeString(now.Sub(rel.StartedAt).Round(time.Second).String())
	default:
		message := "<b>🔴 Deploy Failed</b>\n\n" + details(rel, "") + "\nService: " + html.EscapeString(item.Service) + "\nStage: " + html.EscapeString(item.Stage)
		if item.Reason != "" {
			message += "\nReason: " + html.EscapeString(truncate(item.Reason, 180))
		}
		return message + "\nPrevious release online: " + map[bool]string{true: "yes", false: "no"}[item.PreviousOK]
	}
}

func recoveryDuration(rel *release, now time.Time) string {
	if rel.LastFailureAt.IsZero() {
		return "Unknown"
	}
	return now.Sub(rel.LastFailureAt).Round(time.Second).String()
}

func waitingServices(rel *release) []string {
	var waiting []string
	for _, service := range rel.ExpectedServices {
		if rel.Services[service].Status != "succeeded" {
			waiting = append(waiting, service)
		}
	}
	if len(waiting) == 0 {
		return []string{"public health check"}
	}
	return waiting
}

func details(rel *release, _ string) string {
	meta := rel.Metadata
	superseded := ""
	if len(rel.Supersedes) > 0 {
		superseded = "\nSupersedes: " + html.EscapeString(strings.Join(rel.Supersedes, ", "))
	}
	return "Project: " + html.EscapeString(fallback(rel.Project, "Unknown")) +
		"\nRepo: " + html.EscapeString(fallback(meta.Repository, "Unknown")) +
		"\nBranch: " + html.EscapeString(fallback(meta.Branch, "Unknown")) +
		"\nBuild: #" + html.EscapeString(fallback(meta.BuildNumber, "Unknown")) +
		"\nCommit: " + html.EscapeString(truncate(fallback(meta.Commit, "Unavailable"), 240)) +
		"\nAuthor: " + html.EscapeString(fallback(meta.Author, "Unknown")) +
		"\nRevision: " + html.EscapeString(shortRevision(meta.Revision)) + superseded
}

func fallback(value, alternative string) string {
	if value == "" {
		return alternative
	}
	return value
}

func shortRevision(value string) string {
	if len(value) > 7 {
		return value[:7]
	}
	return fallback(value, "Unknown")
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit-1]) + "…"
}

func sendTelegram(cfg config, message, pipelineURL, appURL string) error {
	type button struct {
		Text string `json:"text"`
		URL  string `json:"url"`
	}
	type keyboard struct {
		InlineKeyboard [][]button `json:"inline_keyboard"`
	}
	payload := map[string]any{"chat_id": cfg.ChatID, "text": message, "parse_mode": "HTML", "disable_web_page_preview": true}
	if cfg.ThreadID != "" {
		payload["message_thread_id"] = cfg.ThreadID
	}
	buttons := []button{}
	if validHTTPURL(pipelineURL) {
		buttons = append(buttons, button{Text: "🔍 View Pipeline", URL: pipelineURL})
	}
	if validHTTPURL(appURL) {
		buttons = append(buttons, button{Text: "🌐 Open Application", URL: appURL})
	}
	if len(buttons) > 0 {
		payload["reply_markup"] = keyboard{InlineKeyboard: [][]button{buttons}}
	}
	err := postTelegram(cfg, payload)
	var refused *telegramError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		return err
	}
	// Telegram refuses this very message, for example because it is too long
	// or a button URL is not acceptable. Sending it again would never work, so
	// the text goes out alone. If that is refused too, the problem is the chat.
	delete(payload, "parse_mode")
	delete(payload, "reply_markup")
	payload["text"] = plainText(message)
	if plainErr := postTelegram(cfg, payload); plainErr != nil {
		return plainErr
	}
	fmt.Fprintln(os.Stderr, "deploy-telegram-notifier: sent as plain text:", err)
	return nil
}

func plainText(message string) string {
	return truncate(html.UnescapeString(strings.NewReplacer("<b>", "", "</b>", "").Replace(message)), plainMessageLimit)
}

type telegramError struct {
	Status      int
	Description string
}

func (e *telegramError) Error() string {
	return fmt.Sprintf("Telegram returned HTTP %d: %s", e.Status, fallback(e.Description, "no description"))
}

func postTelegram(cfg config, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, strings.TrimRight(cfg.TelegramAPIURL, "/")+"/bot"+cfg.BotToken+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return withoutToken(cfg, err)
	}
	request.Header.Set("Content-Type", "application/json")
	// The Bot API never redirects; following one would send the URL, and the
	// token in it, to another address.
	client := *cfg.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return withoutToken(cfg, err)
	}
	defer response.Body.Close()
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &telegramError{Status: response.StatusCode, Description: result.Description}
	}
	if decodeErr != nil {
		return withoutToken(cfg, decodeErr)
	}
	if !result.OK {
		return &telegramError{Status: response.StatusCode, Description: result.Description}
	}
	return nil
}

// withoutToken makes an HTTP error safe to log. The Bot API has the token in
// the URL, and Go puts the URL in its errors.
func withoutToken(cfg config, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return errors.New(strings.ReplaceAll(err.Error(), cfg.BotToken, "[token]"))
}

func validHTTPURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != ""
}
