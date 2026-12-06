package internal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kern talks to a self-hosted KERN control plane's /api/v1 REST API while
// satisfying the same API interface ciwatch uses for GitHub Actions.
type Kern struct {
	BaseURL string
	Token   string
	Project string
	Client  *http.Client

	mu       sync.Mutex
	runUUIDs map[int64]string
	jobSteps map[int64][]kernStep
}

type kernRun struct {
	ID           string    `json:"id"`
	RunNumber    int       `json:"run_number"`
	Event        string    `json:"event"`
	Ref          string    `json:"ref"`
	SHA          string    `json:"sha"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	WorkflowName string    `json:"workflow_name"`
	WorkflowPath string    `json:"workflow_path"`
	ProjectSlug  string    `json:"project_slug"`
	CreatedAt    time.Time `json:"created_at"`
}

type kernStep struct {
	ID         string `json:"id"`
	Number     int    `json:"number"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type kernJob struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	Steps       []kernStep `json:"steps"`
}

// NewKern constructs a KERN API client, falling back to KERN_URL, KERN_TOKEN,
// KERN_PROJECT, and finally the git origin remote's repository name.
func NewKern(baseURL, token, project string) (*Kern, error) {
	return NewKernWithTokenFile(baseURL, token, project, "")
}

// NewKernWithTokenFile is NewKern plus a file-backed token source. Precedence:
// explicit token, explicit token file, KERN_TOKEN, then KERN_TOKEN_FILE.
func NewKernWithTokenFile(baseURL, token, project, tokenFile string) (*Kern, error) {
	if baseURL == "" {
		baseURL = os.Getenv("KERN_URL")
	}
	baseURL = normalizeKernURL(baseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("kern backend requires kern_url in .ciwatch.yml or KERN_URL")
	}
	if token == "" && tokenFile != "" {
		var err error
		token, err = readTokenFile(tokenFile)
		if err != nil {
			return nil, err
		}
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("KERN_TOKEN"))
	}
	if token == "" {
		if envFile := strings.TrimSpace(os.Getenv("KERN_TOKEN_FILE")); envFile != "" {
			var err error
			token, err = readTokenFile(envFile)
			if err != nil {
				return nil, err
			}
		}
	}
	if token == "" {
		return nil, fmt.Errorf("kern backend requires KERN_TOKEN or kern_token_file/KERN_TOKEN_FILE")
	}
	if project == "" {
		project = strings.TrimSpace(os.Getenv("KERN_PROJECT"))
	}
	if project == "" {
		project = projectFromOrigin()
	}
	return &Kern{
		BaseURL:  baseURL,
		Token:    token,
		Project:  project,
		Client:   &http.Client{Timeout: 30 * time.Second},
		runUUIDs: map[int64]string{},
		jobSteps: map[int64][]kernStep{},
	}, nil
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

func readTokenFile(path string) (string, error) {
	path = expandHome(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read KERN token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("KERN token file %s is empty", path)
	}
	return token, nil
}

func normalizeKernURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, "/api/v1")
	return strings.TrimRight(s, "/")
}

func projectFromOrigin() string {
	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" {
		return ""
	}
	// Handle SSH scp-style URLs like git@host:owner/repo.git cleanly.
	if !strings.Contains(raw, "://") {
		if idx := strings.LastIndex(raw, ":"); idx >= 0 {
			raw = raw[idx+1:]
		}
	}
	base := path.Base(strings.TrimRight(raw, "/"))
	return strings.TrimSuffix(base, ".git")
}

// ListRuns lists KERN runs filtered client-side by head SHA (matching ciwatch
// tag/commit resolution semantics when KERN lists project runs).
func (k *Kern) ListRuns(headSHA string) ([]Run, error) {
	q := url.Values{}
	if k.Project != "" {
		q.Set("project", k.Project)
	}
	q.Set("limit", "50")
	runs, err := k.fetchRuns(q)
	if err != nil {
		return nil, err
	}
	if headSHA == "" {
		return runs, nil
	}
	var matched []Run
	for _, r := range runs {
		if r.HeadSHA == headSHA || (len(headSHA) >= 7 && strings.HasPrefix(r.HeadSHA, headSHA)) {
			matched = append(matched, r)
		}
	}
	return matched, nil
}

// ListRunsForRef returns recent KERN runs matching a branch or tag ref.
func (k *Kern) ListRunsForRef(ref string) ([]Run, error) {
	q := url.Values{}
	if k.Project != "" {
		q.Set("project", k.Project)
	}
	if ref != "" {
		q.Set("ref", ref)
	}
	q.Set("limit", "20")
	return k.fetchRuns(q)
}

// GetRun returns one run by its numeric run_number (or cached synthetic id).
func (k *Kern) GetRun(runID int64) (Run, error) {
	uuid, err := k.resolveRunUUID(runID)
	if err != nil {
		return Run{}, err
	}
	var res struct {
		Run kernRun `json:"run"`
	}
	if err := k.doJSON(http.MethodGet, "/api/v1/runs/"+url.PathEscape(uuid), nil, &res); err != nil {
		return Run{}, err
	}
	return k.convertRun(res.Run), nil
}

// GetJobs returns all jobs and step summaries for a KERN run.
func (k *Kern) GetJobs(runID int64) ([]Job, error) {
	uuid, err := k.resolveRunUUID(runID)
	if err != nil {
		return nil, err
	}
	var res struct {
		Jobs []kernJob `json:"jobs"`
	}
	if err := k.doJSON(http.MethodGet, "/api/v1/runs/"+url.PathEscape(uuid), nil, &res); err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(res.Jobs))
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, j := range res.Jobs {
		jid := stableInt64(j.ID)
		k.jobSteps[jid] = append([]kernStep(nil), j.Steps...)
		st, conc := normalizeStatusConclusion(j.Status, j.Conclusion)
		jobOut := Job{
			ID:         jid,
			Name:       j.Name,
			Status:     st,
			Conclusion: conc,
		}
		if j.StartedAt != nil {
			jobOut.StartedAt = j.StartedAt.UTC().Format(time.RFC3339)
		}
		if j.CompletedAt != nil {
			jobOut.CompletedAt = j.CompletedAt.UTC().Format(time.RFC3339)
		}
		for _, s := range j.Steps {
			_, sc := normalizeStatusConclusion(s.Status, s.Conclusion)
			jobOut.Steps = append(jobOut.Steps, Step{
				Name:       s.Name,
				Conclusion: sc,
				Number:     s.Number,
			})
		}
		out = append(out, jobOut)
	}
	return out, nil
}

// JobLog aggregates step logs for a KERN job in step order, paginating large outputs.
func (k *Kern) JobLog(jobID int64) (string, error) {
	k.mu.Lock()
	steps := append([]kernStep(nil), k.jobSteps[jobID]...)
	k.mu.Unlock()
	if len(steps) == 0 {
		return "", fmt.Errorf("no steps cached for job %d", jobID)
	}
	var buf strings.Builder
	for _, s := range steps {
		if s.ID == "" {
			continue
		}
		text, err := k.stepLog(s.ID)
		if err != nil {
			return "", err
		}
		if text == "" {
			continue
		}
		fmt.Fprintf(&buf, "===> %s\n%s", s.Name, text)
		if !strings.HasSuffix(text, "\n") {
			buf.WriteByte('\n')
		}
	}
	return buf.String(), nil
}

// Cancel requests cancellation of an active KERN run.
func (k *Kern) Cancel(runID int64) error {
	uuid, err := k.resolveRunUUID(runID)
	if err != nil {
		return err
	}
	return k.doJSON(http.MethodPost, "/api/v1/runs/"+url.PathEscape(uuid)+"/cancel", map[string]any{}, nil)
}

// RerunFailed triggers an in-place rerun of failed jobs on a KERN run.
func (k *Kern) RerunFailed(runID int64) error {
	uuid, err := k.resolveRunUUID(runID)
	if err != nil {
		return err
	}
	return k.doJSON(http.MethodPost, "/api/v1/runs/"+url.PathEscape(uuid)+"/rerun", map[string]any{"failed": true}, nil)
}

// PRHead resolves a pull request's latest head SHA and branch from KERN runs.
func (k *Kern) PRHead(pr int) (string, string, error) {
	q := url.Values{}
	if k.Project != "" {
		q.Set("project", k.Project)
	}
	q.Set("pr", strconv.Itoa(pr))
	q.Set("limit", "5")
	runs, err := k.fetchRuns(q)
	if err != nil {
		return "", "", err
	}
	if len(runs) == 0 {
		return "", "", fmt.Errorf("no KERN runs found for PR #%d", pr)
	}
	return runs[0].HeadSHA, runs[0].HeadBranch, nil
}

func (k *Kern) fetchRuns(q url.Values) ([]Run, error) {
	var res struct {
		Runs []kernRun `json:"runs"`
	}
	pathWithQuery := "/api/v1/runs"
	if enc := q.Encode(); enc != "" {
		pathWithQuery += "?" + enc
	}
	if err := k.doJSON(http.MethodGet, pathWithQuery, nil, &res); err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(res.Runs))
	for _, r := range res.Runs {
		out = append(out, k.convertRun(r))
	}
	return out, nil
}

func (k *Kern) convertRun(r kernRun) Run {
	id := int64(r.RunNumber)
	if id <= 0 {
		id = stableInt64(r.ID)
	}
	k.mu.Lock()
	k.runUUIDs[id] = r.ID
	k.mu.Unlock()
	st, conc := normalizeStatusConclusion(r.Status, r.Conclusion)
	var htmlURL string
	if k.BaseURL != "" && r.ID != "" {
		htmlURL = k.BaseURL + "/runs/" + r.ID
	}
	return Run{
		ID:         id,
		Name:       r.WorkflowName,
		HeadSHA:    r.SHA,
		HeadBranch: r.Ref,
		Event:      r.Event,
		Status:     st,
		Conclusion: conc,
		CreatedAt:  r.CreatedAt.UTC().Format(time.RFC3339),
		HTMLURL:    htmlURL,
		Path:       r.WorkflowPath,
	}
}

func (k *Kern) resolveRunUUID(runID int64) (string, error) {
	k.mu.Lock()
	uuid, ok := k.runUUIDs[runID]
	k.mu.Unlock()
	if ok && uuid != "" {
		return uuid, nil
	}
	if _, err := k.ListRunsForRef(""); err != nil {
		return "", err
	}
	k.mu.Lock()
	uuid, ok = k.runUUIDs[runID]
	k.mu.Unlock()
	if !ok || uuid == "" {
		return "", fmt.Errorf("KERN run #%d not found", runID)
	}
	return uuid, nil
}

func (k *Kern) stepLog(stepID string) (string, error) {
	var buf strings.Builder
	var offset int64
	for {
		var res struct {
			Text       string `json:"text"`
			NextOffset int64  `json:"next_offset"`
			Size       int64  `json:"size"`
		}
		endpoint := fmt.Sprintf("/api/v1/steps/%s/logs?offset=%d", url.PathEscape(stepID), offset)
		if err := k.doJSON(http.MethodGet, endpoint, nil, &res); err != nil {
			return "", err
		}
		buf.WriteString(res.Text)
		if res.NextOffset <= offset || res.NextOffset >= res.Size || res.Text == "" {
			break
		}
		offset = res.NextOffset
	}
	return buf.String(), nil
}

func (k *Kern) doJSON(method, endpoint string, body, out any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, k.BaseURL+endpoint, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+k.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := k.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("kern %s %s: %w", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("kern %s %s: %w", method, endpoint, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 240 {
			msg = msg[:240] + "..."
		}
		return fmt.Errorf("kern %s %s: HTTP %d: %s", method, endpoint, resp.StatusCode, msg)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("kern %s %s: invalid JSON: %w", method, endpoint, err)
		}
	}
	return nil
}

func normalizeStatusConclusion(status, conclusion string) (string, string) {
	switch status {
	case "running":
		return "in_progress", conclusion
	case "cancelled":
		if conclusion == "" {
			conclusion = "cancelled"
		}
		return "completed", conclusion
	case "failed", "failure":
		if conclusion == "" {
			conclusion = "failure"
		}
		return "completed", conclusion
	default:
		return status, conclusion
	}
}

func stableInt64(s string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	v := int64(h.Sum64() & 0x7fffffffffffffff)
	if v == 0 {
		return 1
	}
	return v
}
