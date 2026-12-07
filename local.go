package rocketflag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const sdkVersion = "2.1.0"

var (
	// ErrNotFound is returned in local evaluation mode when a flag ID is absent from the loaded snapshot.
	ErrNotFound = errors.New("flag not found in snapshot")
	// ErrSnapshotUnavailable is returned when local evaluation has no loaded snapshot and fallback is disabled.
	ErrSnapshotUnavailable = errors.New("local snapshot is not ready")
)

// AudienceCondition matches a single attribute against a list of values.
type AudienceCondition struct {
	Key    string   `json:"key"`
	Op     string   `json:"op"`
	Values []string `json:"values"`
}

// AudienceRule is a set of AND'd conditions.
type AudienceRule struct {
	Conditions []AudienceCondition `json:"conditions"`
}

// AudienceSnapshot is the embedded audience definition in a flag snapshot.
type AudienceSnapshot struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Rules []AudienceRule `json:"rules"`
}

// SnapshotEnvironment holds one environment's configuration in a multi-environment snapshot.
type SnapshotEnvironment struct {
	Enabled           bool              `json:"enabled"`
	TrafficPercentage int8              `json:"trafficPercentage"`
	Cohorts           []string          `json:"cohorts"`
	Audience          *AudienceSnapshot `json:"audience"`
}

// SnapshotFlag is one flag in a ProjectSnapshot.
type SnapshotFlag struct {
	ID                string                         `json:"id"`
	Name              string                         `json:"name"`
	Kind              string                         `json:"kind"`
	Environment       string                         `json:"environment,omitempty"`
	Enabled           *bool                          `json:"enabled,omitempty"`
	TrafficPercentage *int8                          `json:"trafficPercentage,omitempty"`
	Cohorts           []string                       `json:"cohorts,omitempty"`
	Audience          *AudienceSnapshot              `json:"audience,omitempty"`
	Environments      map[string]SnapshotEnvironment `json:"environments,omitempty"`
	UpdatedAt         int64                          `json:"updatedAt,omitempty"`
}

// ProjectSnapshot is the config snapshot returned by GET /api/v1/snapshot.
type ProjectSnapshot struct {
	SchemaVersion int            `json:"schemaVersion"`
	ProjectID     string         `json:"projectId"`
	ProjectType   string         `json:"projectType"`
	Environment   string         `json:"environment,omitempty"`
	Flags         []SnapshotFlag `json:"flags"`
}

// LocalConfig configures opt-in local snapshot evaluation using a project API token (rf_...).
type LocalConfig struct {
	Token             string
	Environment       string
	RefreshInterval   time.Duration
	ReportHits        *bool
	FlushInterval     time.Duration
	FallbackToRemote  *bool
	BootstrapSnapshot *ProjectSnapshot
	OnError           func(error)
}

type snapshotState struct {
	snapshot  *ProjectSnapshot
	flagsByID map[string]SnapshotFlag
}

type hitBucket struct {
	flagID       string
	environment  string
	hits         int64
	decisionTrue int64
}

type hitReportEntry struct {
	FlagID       string `json:"flagId"`
	Environment  string `json:"environment,omitempty"`
	Hits         int64  `json:"hits"`
	DecisionTrue int64  `json:"decisionTrue"`
}

type localEvaluator struct {
	baseURL          string
	httpClient       *http.Client
	token            string
	environment      string
	refreshInterval  time.Duration
	reportHits       bool
	flushInterval    time.Duration
	fallbackToRemote bool
	onError          func(error)

	state atomic.Pointer[snapshotState]

	etagMu sync.Mutex
	etag   string

	hitsMu sync.Mutex
	hits   map[string]*hitBucket

	readyOnce sync.Once
	readyCh   chan struct{}
	readyErr  error

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func boolDefault(ptr *bool, def bool) bool {
	if ptr == nil {
		return def
	}
	return *ptr
}

func newLocalEvaluator(baseURL string, httpClient *http.Client, cfg LocalConfig) (*localEvaluator, error) {
	if cfg.Token == "" {
		return nil, errors.New("local evaluation requires a project API token")
	}
	refresh := cfg.RefreshInterval
	if refresh <= 0 {
		refresh = 30 * time.Second
	} else if refresh < 5*time.Second {
		refresh = 5 * time.Second
	}
	flush := cfg.FlushInterval
	if flush <= 0 {
		flush = 60 * time.Second
	} else if flush < 10*time.Second {
		flush = 10 * time.Second
	}

	ctx, cancel := context.WithCancel(context.Background())
	le := &localEvaluator{
		baseURL:          strings.TrimRight(baseURL, "/"),
		httpClient:       httpClient,
		token:            cfg.Token,
		environment:      cfg.Environment,
		refreshInterval:  refresh,
		reportHits:       boolDefault(cfg.ReportHits, true),
		flushInterval:    flush,
		fallbackToRemote: boolDefault(cfg.FallbackToRemote, true),
		onError:          cfg.OnError,
		hits:             make(map[string]*hitBucket),
		readyCh:          make(chan struct{}),
		ctx:              ctx,
		cancel:           cancel,
	}

	if cfg.BootstrapSnapshot != nil {
		le.applySnapshot(cfg.BootstrapSnapshot, "")
		le.markReady(nil)
	}

	le.wg.Add(1)
	go le.refreshLoop()

	if le.reportHits {
		le.wg.Add(1)
		go le.flushLoop()
	}

	return le, nil
}

func (le *localEvaluator) markReady(err error) {
	le.readyOnce.Do(func() {
		le.readyErr = err
		close(le.readyCh)
	})
}

func (le *localEvaluator) applySnapshot(snap *ProjectSnapshot, etag string) {
	byID := make(map[string]SnapshotFlag, len(snap.Flags))
	for _, f := range snap.Flags {
		byID[f.ID] = f
	}
	le.state.Store(&snapshotState{
		snapshot:  snap,
		flagsByID: byID,
	})
	if etag != "" {
		le.etagMu.Lock()
		le.etag = etag
		le.etagMu.Unlock()
	}
}

func (le *localEvaluator) hasSnapshot() bool {
	return le.state.Load() != nil
}

func (le *localEvaluator) WaitReady(ctx context.Context) error {
	select {
	case <-le.readyCh:
		return le.readyErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (le *localEvaluator) Close(ctx context.Context) error {
	le.cancel()
	le.wg.Wait()
	if le.reportHits {
		return le.flushHits(ctx)
	}
	return nil
}

func (le *localEvaluator) notifyError(err error) {
	if le.onError != nil && err != nil {
		le.onError(err)
	}
}

func (le *localEvaluator) refreshLoop() {
	defer le.wg.Done()
	failures := 0

	for {
		err, terminalAuth := le.refreshOnce(le.ctx)
		if err == nil {
			failures = 0
		} else if le.ctx.Err() != nil {
			return
		} else {
			le.notifyError(err)
			if terminalAuth && !le.hasSnapshot() && !le.fallbackToRemote {
				le.markReady(err)
				return
			}
			failures++
		}

		wait := le.refreshInterval
		if failures > 0 {
			shift := failures
			if shift > 5 {
				shift = 5
			}
			wait = le.refreshInterval * time.Duration(1<<shift)
			if wait > 5*time.Minute {
				wait = 5 * time.Minute
			}
			wait += time.Duration(rand.Int63n(int64(time.Second)))
		}

		timer := time.NewTimer(wait)
		select {
		case <-le.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (le *localEvaluator) refreshOnce(ctx context.Context) (error, bool) {
	u, err := url.Parse(le.baseURL + "/api/v1/snapshot")
	if err != nil {
		return err, false
	}
	if le.environment != "" {
		q := u.Query()
		q.Set("env", le.environment)
		u.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err, false
	}
	req.Header.Set("Authorization", "Bearer "+le.token)
	req.Header.Set("X-RocketFlag-Client", "go-sdk/"+sdkVersion)

	le.etagMu.Lock()
	if le.etag != "" {
		req.Header.Set("If-None-Match", le.etag)
	}
	le.etagMu.Unlock()

	resp, err := le.httpClient.Do(req)
	if err != nil {
		return err, false
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		le.markReady(nil)
		return nil, false
	}
	if resp.StatusCode != http.StatusOK {
		terminal := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
		return fmt.Errorf("snapshot fetch failed: %s", resp.Status), terminal
	}

	var snap ProjectSnapshot
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&snap); err != nil {
		return fmt.Errorf("decode snapshot: %w", err), false
	}
	le.applySnapshot(&snap, resp.Header.Get("ETag"))
	le.markReady(nil)
	return nil, false
}

func (le *localEvaluator) flushLoop() {
	defer le.wg.Done()
	ticker := time.NewTicker(le.flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-le.ctx.Done():
			return
		case <-ticker.C:
			if err := le.flushHits(le.ctx); err != nil && le.ctx.Err() == nil {
				le.notifyError(err)
			}
		}
	}
}

func (le *localEvaluator) recordHit(flagID, environment string, enabled bool) {
	if !le.reportHits {
		return
	}
	key := flagID + "\x00" + environment
	le.hitsMu.Lock()
	b, ok := le.hits[key]
	if !ok {
		b = &hitBucket{flagID: flagID, environment: environment}
		le.hits[key] = b
	}
	b.hits++
	if enabled {
		b.decisionTrue++
	}
	le.hitsMu.Unlock()
}

func (le *localEvaluator) flushHits(ctx context.Context) error {
	le.hitsMu.Lock()
	if len(le.hits) == 0 {
		le.hitsMu.Unlock()
		return nil
	}
	snapshotMap := le.hits
	le.hits = make(map[string]*hitBucket)
	le.hitsMu.Unlock()

	entries := make([]hitReportEntry, 0, len(snapshotMap))
	for _, b := range snapshotMap {
		entries = append(entries, hitReportEntry{
			FlagID:       b.flagID,
			Environment:  b.environment,
			Hits:         b.hits,
			DecisionTrue: b.decisionTrue,
		})
	}

	body, err := json.Marshal(struct {
		Entries []hitReportEntry `json:"entries"`
	}{Entries: entries})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, le.baseURL+"/api/v1/snapshot/hits", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+le.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-RocketFlag-Client", "go-sdk/"+sdkVersion)

	resp, err := le.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hit report failed: %s", resp.Status)
	}
	return nil
}

func (le *localEvaluator) evaluate(flagID string, userContext UserContext) (*FlagStatus, error) {
	st := le.state.Load()
	if st == nil {
		return nil, ErrSnapshotUnavailable
	}
	status, env, err := evaluateSnapshotFlag(st.flagsByID, flagID, userContext, le.environment, st.snapshot.Environment)
	if err != nil {
		return nil, err
	}
	le.recordHit(flagID, env, status.Enabled)
	return status, nil
}

func bucketFNV1a64(flagID, key string) uint8 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(flagID))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(key))
	return uint8(h.Sum64() % 100)
}

func isValidCohortRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '.' || r == '_' || r == '-' || r == '+' || r == '@' || r == ':'
}

func isValidCohort(cohort string) bool {
	if cohort == "" {
		return true
	}
	for _, r := range cohort {
		if !isValidCohortRune(r) {
			return false
		}
	}
	return true
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func matchCondition(cond AudienceCondition, userContext UserContext) bool {
	val, ok := userContext[cond.Key]
	if !ok || len(cond.Values) == 0 {
		return false
	}
	switch cond.Op {
	case "in":
		return containsString(cond.Values, val)
	case "not_in":
		return !containsString(cond.Values, val)
	case "starts_with":
		for _, prefix := range cond.Values {
			if strings.HasPrefix(val, prefix) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func matchAudience(aud *AudienceSnapshot, userContext UserContext) bool {
	if aud == nil || len(aud.Rules) == 0 {
		return false
	}
	for _, rule := range aud.Rules {
		if len(rule.Conditions) == 0 {
			continue
		}
		allMatch := true
		for _, cond := range rule.Conditions {
			if !matchCondition(cond, userContext) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

func decideLocal(flagID string, enabled bool, pct int8, cohorts []string, aud *AudienceSnapshot, userContext UserContext, cohort, targetingKey string) bool {
	if !enabled {
		return false
	}
	hasCohorts := len(cohorts) > 0
	if hasCohorts && cohort != "" && containsString(cohorts, cohort) {
		return true
	}
	if aud != nil {
		if !matchAudience(aud, userContext) {
			return false
		}
	} else if hasCohorts {
		return false
	}

	if pct >= 100 {
		return true
	}
	if pct <= 0 {
		return false
	}
	key := targetingKey
	if key == "" {
		key = cohort
	}
	if key != "" {
		return bucketFNV1a64(flagID, key) < uint8(pct)
	}
	return rand.Intn(100) < int(pct)
}

func evaluateSnapshotFlag(flagsByID map[string]SnapshotFlag, flagID string, userContext UserContext, defaultEnv, snapshotEnv string) (*FlagStatus, string, error) {
	flag, ok := flagsByID[flagID]
	if !ok {
		return nil, "", ErrNotFound
	}
	cohort := userContext["cohort"]
	if !isValidCohort(cohort) {
		return nil, "", fmt.Errorf("invalid cohort query parameter: %q", cohort)
	}
	targetingKey := userContext["targetingKey"]

	if flag.Kind == "flag" || flag.Enabled != nil {
		enabled := false
		if flag.Enabled != nil {
			var pct int8
			if flag.TrafficPercentage != nil {
				pct = *flag.TrafficPercentage
			}
			enabled = decideLocal(flag.ID, *flag.Enabled, pct, flag.Cohorts, flag.Audience, userContext, cohort, targetingKey)
		}
		return &FlagStatus{ID: flag.ID, Name: flag.Name, Enabled: enabled}, flag.Environment, nil
	}

	env := userContext["env"]
	if env == "" {
		env = defaultEnv
	}
	if env == "" {
		env = snapshotEnv
	}
	envCfg, exists := flag.Environments[env]
	if !exists {
		return &FlagStatus{ID: flag.ID, Name: flag.Name, Enabled: false}, env, nil
	}
	enabled := decideLocal(flag.ID, envCfg.Enabled, envCfg.TrafficPercentage, envCfg.Cohorts, envCfg.Audience, userContext, cohort, targetingKey)
	return &FlagStatus{ID: flag.ID, Name: flag.Name, Enabled: enabled}, env, nil
}
