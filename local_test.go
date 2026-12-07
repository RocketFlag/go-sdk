package rocketflag

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type vectorSuite struct {
	BucketVectors []struct {
		FlagID         string `json:"flagId"`
		Key            string `json:"key"`
		ExpectedBucket uint8  `json:"expectedBucket"`
	} `json:"bucketVectors"`
	EvalVectors []struct {
		Name     string         `json:"name"`
		Flag     SnapshotFlag   `json:"flag"`
		Context  map[string]any `json:"context"`
		Expected bool           `json:"expected"`
	} `json:"evalVectors"`
}

func TestCanonicalEvaluationVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "evaluation-vectors.json"))
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var suite vectorSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}

	for _, bv := range suite.BucketVectors {
		got := bucketFNV1a64(bv.FlagID, bv.Key)
		if got != bv.ExpectedBucket {
			t.Fatalf("bucket(%q, %q) = %d, want %d", bv.FlagID, bv.Key, got, bv.ExpectedBucket)
		}
	}

	for _, ev := range suite.EvalVectors {
		t.Run(ev.Name, func(t *testing.T) {
			ctx := make(UserContext, len(ev.Context))
			for k, v := range ev.Context {
				switch val := v.(type) {
				case string:
					ctx[k] = val
				case bool:
					if val {
						ctx[k] = "true"
					} else {
						ctx[k] = "false"
					}
				case float64:
					ctx[k] = jsonNumber(val)
				}
			}
			byID := map[string]SnapshotFlag{ev.Flag.ID: ev.Flag}
			got, _, err := evaluateSnapshotFlag(byID, ev.Flag.ID, ctx, "", "")
			if err != nil {
				t.Fatalf("evaluateSnapshotFlag error: %v", err)
			}
			if got.Enabled != ev.Expected {
				t.Fatalf("got enabled=%v, want %v", got.Enabled, ev.Expected)
			}
		})
	}
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func TestLocalEval_ETagAndHitReporting(t *testing.T) {
	var (
		mu          sync.Mutex
		snapshotReq int
		hitBatches  []hitReportEntry
		lastETag    string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/snapshot" {
			mu.Lock()
			snapshotReq++
			lastETag = r.Header.Get("If-None-Match")
			reqNum := snapshotReq
			mu.Unlock()

			if reqNum > 1 && lastETag == `"v1"` {
				w.Header().Set("ETag", `"v1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ProjectSnapshot{
				SchemaVersion: 1,
				ProjectID:     "p1",
				ProjectType:   "multi_environment",
				Environment:   "prod",
				Flags: []SnapshotFlag{
					{
						ID:                "flag_1",
						Name:              "Flag 1",
						Kind:              "groupflag",
						Environment:       "prod",
						Enabled:           boolPtr(true),
						TrafficPercentage: int8Ptr(100),
					},
				},
			})
			return
		}
		if r.URL.Path == "/api/v1/snapshot/hits" {
			var body struct {
				Entries []hitReportEntry `json:"entries"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			hitBatches = append(hitBatches, body.Entries...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"accepted":1,"skipped":0}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(
		WithAPIURL(srv.URL),
		WithLocalEval(LocalConfig{
			Token:           "rf_testtoken",
			Environment:     "prod",
			RefreshInterval: 5 * time.Second,
			FlushInterval:   10 * time.Second,
		}),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	res, err := c.GetFlag(ctx, "flag_1", nil)
	if err != nil || !res.Enabled {
		t.Fatalf("GetFlag: res=%+v err=%v", res, err)
	}
	if _, err := c.GetFlag(ctx, "missing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hitBatches) != 1 || hitBatches[0].FlagID != "flag_1" || hitBatches[0].Hits != 1 || hitBatches[0].DecisionTrue != 1 {
		t.Fatalf("unexpected hitBatches: %+v", hitBatches)
	}
}

func TestLocalEval_BootstrapOutageAndOptOutHits(t *testing.T) {
	var hitCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/snapshot/hits" {
			hitCalls.Add(1)
		}
		w.WriteHeader(http.StatusPaymentRequired)
	}))
	defer srv.Close()

	reportHits := false
	c := NewClient(
		WithAPIURL(srv.URL),
		WithLocalEval(LocalConfig{
			Token:      "rf_testtoken",
			ReportHits: &reportHits,
			BootstrapSnapshot: &ProjectSnapshot{
				SchemaVersion: 1,
				ProjectID:     "p1",
				ProjectType:   "single_environment",
				Flags: []SnapshotFlag{
					{
						ID:                "f1",
						Name:              "Flag 1",
						Kind:              "flag",
						Enabled:           boolPtr(true),
						TrafficPercentage: int8Ptr(100),
					},
				},
			},
		}),
	)

	ctx := context.Background()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	res, err := c.GetFlag(ctx, "f1", nil)
	if err != nil || !res.Enabled {
		t.Fatalf("expected bootstrap flag enabled, got %+v err=%v", res, err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if hitCalls.Load() != 0 {
		t.Fatalf("expected 0 hit calls when ReportHits=false, got %d", hitCalls.Load())
	}
}

func TestLocalEval_ConcurrentReadsAndRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/snapshot" {
			w.Header().Set("ETag", `"v1"`)
			_ = json.NewEncoder(w).Encode(ProjectSnapshot{
				SchemaVersion: 1,
				ProjectID:     "p1",
				ProjectType:   "single_environment",
				Flags: []SnapshotFlag{
					{
						ID:                "flag_123",
						Name:              "Sticky",
						Kind:              "flag",
						Enabled:           boolPtr(true),
						TrafficPercentage: int8Ptr(50),
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient(
		WithAPIURL(srv.URL),
		WithLocalEval(LocalConfig{Token: "rf_testtoken"}),
	)
	ctx := context.Background()
	if err := c.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if _, err := c.GetFlag(ctx, "flag_123", UserContext{"targetingKey": "user-42"}); err != nil {
					t.Errorf("GetFlag error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	_ = c.Close(ctx)
}

func BenchmarkLocalEval(b *testing.B) {
	le := &localEvaluator{reportHits: false}
	le.applySnapshot(&ProjectSnapshot{
		SchemaVersion: 1,
		ProjectID:     "p1",
		ProjectType:   "single_environment",
		Flags: []SnapshotFlag{
			{
				ID:                "flag_123",
				Name:              "Bench",
				Kind:              "flag",
				Enabled:           boolPtr(true),
				TrafficPercentage: int8Ptr(50),
				Audience: &AudienceSnapshot{
					ID:   "aud1",
					Name: "Pro",
					Rules: []AudienceRule{
						{Conditions: []AudienceCondition{{Key: "plan", Op: "in", Values: []string{"pro", "teams"}}}},
					},
				},
			},
		},
	}, "")
	uc := UserContext{"targetingKey": "user-42", "plan": "pro"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = le.evaluate("flag_123", uc)
	}
}

func boolPtr(v bool) *bool { return &v }
func int8Ptr(v int8) *int8 { return &v }
