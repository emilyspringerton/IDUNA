package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"iduna/internal/auth"
	"iduna/internal/auth/jwt"
	"iduna/internal/games"
	"iduna/internal/http/handlers"
	"iduna/internal/http/middleware"
	"iduna/internal/store"
	"iduna/internal/training"
)

// trainingServer wires the training routes the way main.go does, plus one d2 checkpoint registry and an
// ordinary bearer-gated route standing in for every non-training API.
type trainingServer struct {
	srv   *httptest.Server
	keys  *jwt.Keys
	store *training.Store
	admin string // an iduna.admin human session token
}

func newTrainingServer(t *testing.T) *trainingServer {
	t.Helper()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.RunSQLiteMigrations(db, "../../../migrations/truestore"); err != nil {
		t.Fatal(err)
	}
	keys, _ := jwt.GenerateKeys()
	ts := &training.Store{DB: db}
	mux := http.NewServeMux()
	mux.Handle("/admin/nock/api/training/", middleware.RequireCookieAuth(keys, nil, "/admin/login", 0)(
		middleware.RequirePermission("iduna.admin")(
			&handlers.TrainingAdminHandler{Store: ts, Keys: keys, Prefix: "/admin/nock/api/training", AllowTokens: true},
		)))
	mux.Handle("/api/v1/training/worker/", middleware.RequireTrainingToken(keys, ts)(
		middleware.RequirePermission(training.WorkPerm)(
			&handlers.TrainingWorkerHandler{Store: ts, Prefix: "/api/v1/training/worker"},
		)))
	mux.Handle("/api/v1/training/", middleware.RequireAuth(keys)(
		middleware.RequirePermission(training.AdminPerm)(
			&handlers.TrainingAdminHandler{Store: ts, Prefix: "/api/v1/training"},
		)))
	mux.Handle("/api/v1/game-checkpoints/", &handlers.GameCheckpointsRouter{DB: db, Keys: keys, Training: ts,
		Games: map[string]games.Config{
			"d2":  {Slug: "d2", CheckpointsWritePerm: "d2.checkpoints.write", CheckpointBlobDir: t.TempDir()},
			"gfd": {Slug: "gfd", CheckpointsWritePerm: games.Registry["gfd"].CheckpointsWritePerm, CheckpointBlobDir: t.TempDir()},
		}})
	mux.Handle("/api/v1/auth/agent", &handlers.AgentAuthHandler{Keys: keys, Store: refusingAgentStore{&stubApplesStore{}}, Training: ts})
	mux.Handle("/api/v1/users/me", middleware.RequireAuth(keys)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	admin, _ := jwt.Sign(keys, map[string]any{
		"sub": "user-1", "email": "admin@example.com", "permissions": []string{"iduna.admin"},
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	return &trainingServer{srv: srv, keys: keys, store: ts, admin: admin}
}

func (s *trainingServer) do(t *testing.T, method, path, bearer string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, s.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func (s *trainingServer) mint(t *testing.T) (id, token string) {
	t.Helper()
	resp, out := s.do(t, "POST", "/admin/nock/api/training/tokens", s.admin, map[string]string{"label": "colab"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mint: %d %v", resp.StatusCode, out)
	}
	return out["token"].(map[string]any)["id"].(string), out["access_token"].(string)
}

func (s *trainingServer) pushCheckpoint(t *testing.T, bearer string) (int, map[string]any) {
	t.Helper()
	return s.pushCheckpointTo(t, bearer, "d2")
}

func (s *trainingServer) pushCheckpointTo(t *testing.T, bearer, game string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("role", "main")
	_ = mw.WriteField("generation", "3")
	_ = mw.WriteField("elo", "1210")
	_ = mw.WriteField("source_location", "colab")
	fw, _ := mw.CreateFormFile("file", "main_g3.zip")
	_, _ = fw.Write([]byte("weights"))
	_ = mw.Close()
	req, _ := http.NewRequest("POST", s.srv.URL+"/api/v1/game-checkpoints/"+game, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// The whole section 13 loop over HTTP: an admin queues a run and mints a token; the worker claims it,
// logs in through the ordinary agent exchange, pushes a checkpoint (linked to the job), heartbeats and
// finishes.
func TestTrainingHTTP_RequestClaimPushFinish(t *testing.T) {
	s := newTrainingServer(t)
	resp, job := s.do(t, "POST", "/admin/nock/api/training/jobs", s.admin, map[string]any{"game": "d2", "config": map[string]any{"generations": 5}, "seed": 3})
	if resp.StatusCode != http.StatusCreated || job["status"] != "queued" || job["requested_by"] != "admin@example.com" {
		t.Fatalf("request: %d %v", resp.StatusCode, job)
	}
	jobID := int64(job["id"].(float64))
	_, tok := s.mint(t)

	// The trainer's existing login: agent_secret = the training token, answered with the same token.
	resp, ex := s.do(t, "POST", "/api/v1/auth/agent", "", map[string]string{"agent_name": "D2-RL", "agent_secret": tok})
	if resp.StatusCode != http.StatusOK || ex["access_token"] != tok || ex["expires_in"].(float64) <= 0 {
		t.Fatalf("agent exchange: %d %v", resp.StatusCode, ex)
	}

	resp, claimed := s.do(t, "POST", "/api/v1/training/worker/claim", tok, map[string]any{"worker": "colab-test"})
	if resp.StatusCode != http.StatusOK || int64(claimed["id"].(float64)) != jobID || claimed["status"] != "running" {
		t.Fatalf("claim: %d %v", resp.StatusCode, claimed)
	}
	resp, _ = s.do(t, "POST", "/api/v1/training/worker/claim", tok, map[string]any{})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("second claim: %d, want 204 (d2 already running)", resp.StatusCode)
	}

	code, ck := s.pushCheckpoint(t, tok)
	if code != http.StatusCreated {
		t.Fatalf("push with training token: %d %v", code, ck)
	}

	resp, hb := s.do(t, "POST", "/api/v1/training/worker/jobs/"+itoa(jobID)+"/heartbeat", tok, map[string]any{"generation": 3, "metrics": map[string]any{"elo": 1210}})
	if resp.StatusCode != http.StatusOK || hb["stop"] != false {
		t.Fatalf("heartbeat: %d %v", resp.StatusCode, hb)
	}
	resp, done := s.do(t, "POST", "/api/v1/training/worker/jobs/"+itoa(jobID)+"/finish", tok, map[string]any{"status": "succeeded", "generation": 5})
	if resp.StatusCode != http.StatusOK || done["status"] != "succeeded" {
		t.Fatalf("finish: %d %v", resp.StatusCode, done)
	}

	resp, got := s.do(t, "GET", "/admin/nock/api/training/jobs/"+itoa(jobID), s.admin, nil)
	pushes, _ := got["pushes"].([]any)
	if resp.StatusCode != http.StatusOK || len(pushes) != 1 || pushes[0].(map[string]any)["checkpoint_id"] != ck["id"] {
		t.Fatalf("job page pushes: %d %v", resp.StatusCode, got)
	}
}

// Scope: a training token reaches nothing but the worker and checkpoint-push routes.
func TestTrainingHTTP_TokenScope(t *testing.T) {
	s := newTrainingServer(t)
	_, tok := s.mint(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/users/me"},
		{"GET", "/admin/nock/api/training/jobs"},
		{"POST", "/admin/nock/api/training/tokens"},
		{"GET", "/api/v1/training/jobs"},
	} {
		resp, _ := s.do(t, c.method, c.path, tok, map[string]any{})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s with a training token: %d, want 401", c.method, c.path, resp.StatusCode)
		}
	}
	// An ordinary agent token cannot use the worker routes.
	agent, _ := jwt.Sign(s.keys, map[string]any{"sub": "a1", "permissions": []string{"training.jobs.work", "d2.checkpoints.write"}, "exp": time.Now().Add(time.Hour).Unix()})
	resp, _ := s.do(t, "POST", "/api/v1/training/worker/claim", agent, map[string]any{})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("worker claim with an agent token: %d, want 401", resp.StatusCode)
	}
	// ...but ordinary agent pushes still work, and are not logged as training pushes.
	if code, out := s.pushCheckpoint(t, agent); code != http.StatusCreated {
		t.Fatalf("agent push: %d %v", code, out)
	}
	toks, _ := s.store.ListTokens(context.Background(), 0)
	if toks[0].Pushes != 0 {
		t.Fatalf("agent push was logged against a training token")
	}
}

func TestTrainingHTTP_RevokeIsImmediate(t *testing.T) {
	s := newTrainingServer(t)
	id, tok := s.mint(t)
	if code, _ := s.pushCheckpoint(t, tok); code != http.StatusCreated {
		t.Fatalf("push before revoke: %d", code)
	}
	resp, _ := s.do(t, "POST", "/admin/nock/api/training/tokens/"+id+"/revoke", s.admin, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if code, _ := s.pushCheckpoint(t, tok); code != http.StatusUnauthorized {
		t.Fatalf("push after revoke: %d, want 401", code)
	}
	resp, _ = s.do(t, "POST", "/api/v1/training/worker/claim", tok, map[string]any{})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("claim after revoke: %d, want 401", resp.StatusCode)
	}
	resp, out := s.do(t, "POST", "/api/v1/auth/agent", "", map[string]string{"agent_name": "D2-RL", "agent_secret": tok})
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("agent exchange after revoke succeeded: %v", out)
	}
}

// refusingAgentStore refuses every agent secret, so a revoked training token falls through to a 401.
type refusingAgentStore struct{ *stubApplesStore }

func (refusingAgentStore) AuthenticateAgent(context.Context, string, string) (*auth.Agent, error) {
	return nil, errors.New("invalid agent credentials")
}

// GoblinFoxDragon's league (GoblinFoxDragon/training): gfd is a training game, its registry takes a training token's push,
// and a gfd run is claimed like any other.
func TestTrainingHTTP_GFDLeague(t *testing.T) {
	s := newTrainingServer(t)
	resp, job := s.do(t, "POST", "/admin/nock/api/training/jobs", s.admin, map[string]any{"game": "gfd", "config": map[string]any{"generations": 2}})
	if resp.StatusCode != http.StatusCreated || job["game"] != "gfd" {
		t.Fatalf("request gfd run: %d %v", resp.StatusCode, job)
	}
	_, tok := s.mint(t)
	resp, claimed := s.do(t, "POST", "/api/v1/training/worker/claim", tok, map[string]any{"worker": "colab-test", "games": []string{"gfd"}})
	if resp.StatusCode != http.StatusOK || claimed["game"] != "gfd" {
		t.Fatalf("claim gfd: %d %v", resp.StatusCode, claimed)
	}
	if code, ck := s.pushCheckpointTo(t, tok, "gfd"); code != http.StatusCreated {
		t.Fatalf("push gfd checkpoint with a training token: %d %v", code, ck)
	}
}
