package internal

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadConfigBackend(t *testing.T) {
	dir := t.TempDir()
	yml := `backend: KERN
kern_url: https://kern.example.com/api/v1/
project: demo-app
`
	if err := os.WriteFile(filepath.Join(dir, ".ciwatch.yml"), []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Backend != "kern" || cfg.KernURL != "https://kern.example.com/api/v1/" || cfg.Project != "demo-app" {
		t.Fatalf("unexpected backend config: %+v", cfg)
	}

	if err := os.WriteFile(filepath.Join(dir, ".ciwatch.yml"), []byte("backend: gitlab\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("expected error for unsupported backend")
	}
}

func TestKernWaitTransitionsRerunAndLogs(t *testing.T) {
	var pollCount atomic.Int32
	var rerunCalled atomic.Bool
	var authSeen string
	now := time.Now().UTC()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authSeen = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs":
			if r.URL.Query().Get("pr") == "42" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"runs": []kernRun{{
						ID:           "11111111-1111-1111-1111-111111111111",
						RunNumber:    17,
						Ref:          "feat/kern",
						SHA:          "abc12345",
						Status:       "in_progress",
						WorkflowName: "CI",
						WorkflowPath: ".github/workflows/ci.yml",
						ProjectSlug:  "demo",
						CreatedAt:    now,
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runs": []kernRun{{
					ID:           "11111111-1111-1111-1111-111111111111",
					RunNumber:    17,
					Ref:          "main",
					SHA:          "abc12345",
					Status:       "running",
					WorkflowName: "CI",
					WorkflowPath: ".github/workflows/ci.yml",
					ProjectSlug:  "demo",
					CreatedAt:    now,
				}},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/11111111-1111-1111-1111-111111111111":
			n := pollCount.Add(1)
			started := now.Add(-10 * time.Second)
			completed := now
			var jobs []kernJob
			switch {
			case n == 1:
				jobs = []kernJob{{
					ID:     "job-1",
					Name:   "test",
					Status: "queued",
					Steps:  []kernStep{{ID: "step-1", Number: 1, Name: "go test", Status: "queued"}},
				}}
			case n == 2 && !rerunCalled.Load():
				jobs = []kernJob{{
					ID:          "job-1",
					Name:        "test",
					Status:      "completed",
					Conclusion:  "failure",
					StartedAt:   &started,
					CompletedAt: &completed,
					Steps: []kernStep{{
						ID: "step-1", Number: 1, Name: "go test", Status: "completed", Conclusion: "failure",
					}},
				}}
			default:
				jobs = []kernJob{{
					ID:          "job-1",
					Name:        "test",
					Status:      "completed",
					Conclusion:  "success",
					StartedAt:   &started,
					CompletedAt: &completed,
					Steps: []kernStep{{
						ID: "step-1", Number: 1, Name: "go test", Status: "completed", Conclusion: "success",
					}},
				}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run": kernRun{
					ID:           "11111111-1111-1111-1111-111111111111",
					RunNumber:    17,
					Ref:          "main",
					SHA:          "abc12345",
					Status:       "completed",
					Conclusion:   "success",
					WorkflowName: "CI",
					CreatedAt:    now,
				},
				"jobs": jobs,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/steps/step-1/logs":
			off := r.URL.Query().Get("offset")
			if off == "" || off == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"text":        "line1\n",
					"next_offset": 6,
					"size":        24,
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"text":        "ETIMEDOUT upstream\n",
					"next_offset": 24,
					"size":        24,
				})
			}

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/11111111-1111-1111-1111-111111111111/rerun":
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"failed":true`) {
				t.Errorf("unexpected rerun payload: %s", b)
			}
			rerunCalled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": 1})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/11111111-1111-1111-1111-111111111111/cancel":
			w.WriteHeader(http.StatusOK)

		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	k, err := NewKern(srv.URL+"/api/v1/", "secret-tok", "demo")
	if err != nil {
		t.Fatalf("NewKern failed: %v", err)
	}

	// PR resolution uses ?pr=42 query parameter.
	sha, branch, err := k.PRHead(42)
	if err != nil || sha != "abc12345" || branch != "feat/kern" {
		t.Fatalf("PRHead = (%q, %q, %v)", sha, branch, err)
	}

	var out bytes.Buffer
	code := Wait(k, DefaultConfig(), WaitOpts{
		RunID:       17,
		RerunFlaky:  true,
		JSON:        true,
		Root:        t.TempDir(),
		Poll:        time.Millisecond,
		Sleep:       func(time.Duration) {},
		HistoryPath: filepath.Join(t.TempDir(), "history.jsonl"),
	}, &out)
	if code != 0 {
		t.Fatalf("expected Wait exit 0 after transient rerun, got %d\noutput:\n%s", code, out.String())
	}
	if !rerunCalled.Load() {
		t.Fatal("expected RerunFailed to be invoked on transient failure")
	}
	if authSeen != "Bearer secret-tok" {
		t.Fatalf("expected Bearer auth header, got %q", authSeen)
	}

	rawOut := out.String()
	idx := strings.Index(rawOut, "{")
	if idx < 0 {
		t.Fatalf("expected JSON output, got:\n%s", rawOut)
	}
	var wr WaitResult
	if err := json.Unmarshal([]byte(rawOut[idx:]), &wr); err != nil {
		t.Fatalf("invalid WaitResult JSON: %v\n%s", err, rawOut)
	}
	if wr.RunID != 17 || wr.Conclusion != "success" || len(wr.Jobs) != 1 || wr.Jobs[0].Conclusion != "success" {
		t.Fatalf("unexpected WaitResult: %+v", wr)
	}

	// Cold client resolves run 17 via ListRuns and Status emits valid JSON.
	kCold, err := NewKern(srv.URL, "secret-tok", "demo")
	if err != nil {
		t.Fatalf("NewKern cold failed: %v", err)
	}
	runs, err := kCold.ListRuns("abc12345")
	if err != nil || len(runs) != 1 || runs[0].Status != "in_progress" {
		t.Fatalf("ListRuns(abc12345) = %+v, %v", runs, err)
	}
	var statusOut bytes.Buffer
	if sc := Status(kCold, DefaultConfig(), WaitOpts{RunID: 17, JSON: true, Root: t.TempDir(), HistoryPath: filepath.Join(t.TempDir(), "h.jsonl")}, &statusOut); sc != 0 {
		t.Fatalf("Status exit %d:\n%s", sc, statusOut.String())
	}

	if err := k.Cancel(17); err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
}

func TestKernTokenFileConfigurationAndFallback(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "kern-token")
	if err := os.WriteFile(tokenPath, []byte("file-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	yml := `backend: kern
kern_url: https://kern.example.com
kern_token_file: ` + tokenPath + `
project: demo
`
	if err := os.WriteFile(filepath.Join(dir, ".ciwatch.yml"), []byte(yml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.KernTokenFile != tokenPath {
		t.Fatalf("kern token file not loaded: %+v", cfg)
	}
	k, err := NewKernWithTokenFile("https://kern.example.com", "", "demo", cfg.KernTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if k.Token != "file-token" {
		t.Fatalf("token file not used")
	}

	t.Setenv("KERN_TOKEN", "")
	t.Setenv("KERN_TOKEN_FILE", tokenPath)
	k, err = NewKern("https://kern.example.com", "", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if k.Token != "file-token" {
		t.Fatalf("KERN_TOKEN_FILE fallback not used")
	}

	homeToken := filepath.Join(dir, "home-token")
	if err := os.WriteFile(homeToken, []byte("home-token-file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	if got := expandHome("~/home-token"); got != homeToken {
		t.Fatalf("expandHome = %q, want %q", got, homeToken)
	}

	if _, err := NewKernWithTokenFile("https://kern.example.com", "", "demo", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing token file should fail")
	} else if strings.Contains(err.Error(), "file-token") {
		t.Fatalf("token material leaked in error: %v", err)
	}
}
