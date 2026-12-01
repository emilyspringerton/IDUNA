package handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"iduna/internal/agentsecrets"
	"iduna/internal/auth"
	"iduna/internal/http/handlers"
	"iduna/internal/userlog"
)

// stubTrainingStore serves a fixed agent list and records permission grants, so the training-token
// page can be exercised end to end without a database.
type stubTrainingStore struct {
	*stubApplesStore
	agents  []auth.Agent
	granted []string
}

func (s *stubTrainingStore) ListAgents(context.Context) ([]auth.Agent, error) { return s.agents, nil }

func (s *stubTrainingStore) GetAgentByID(_ context.Context, id string) (*auth.Agent, error) {
	for i := range s.agents {
		if s.agents[i].ID == id {
			a := s.agents[i]
			return &a, nil
		}
	}
	return nil, nil
}

func (s *stubTrainingStore) GrantAgentPermission(_ context.Context, agentID, permissionName, _ string) error {
	s.granted = append(s.granted, agentID+":"+permissionName)
	for i := range s.agents {
		if s.agents[i].ID == agentID {
			s.agents[i].Permissions = append(s.agents[i].Permissions, permissionName)
		}
	}
	return nil
}

func trainingStore() *stubTrainingStore {
	return &stubTrainingStore{
		stubApplesStore: &stubApplesStore{},
		agents: []auth.Agent{
			{ID: "a1", Name: "SHANKPIT-RL", Status: "ACTIVE", HasCredential: true, Permissions: []string{"shankpit.checkpoints.write"}},
			{ID: "a2", Name: "BRAWLPIT-RL", Status: "PENDING"},
			{ID: "a3", Name: "EMILY-PRIME", Status: "ACTIVE", Permissions: []string{"governance.admin"}},
		},
	}
}

// TestAdminHandler_TrainingTokens_ListsTrainingRoster -- the page must include an -RL agent that
// has no checkpoint permission yet (the exact state that left trainers without a usable token),
// advertise the permission minting will grant, and leave unrelated agents off the page.
func TestAdminHandler_TrainingTokens_ListsTrainingRoster(t *testing.T) {
	h := &handlers.AdminHandler{Store: trainingStore()}
	h.Init()

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/admin/training-tokens", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{"SHANKPIT-RL", "BRAWLPIT-RL", "brawlpit.checkpoints.write"} {
		if !strings.Contains(body, want) {
			t.Errorf("page should contain %q", want)
		}
	}
	if strings.Contains(body, "EMILY-PRIME") {
		t.Errorf("page should not list non-training agent EMILY-PRIME")
	}
}

// TestAdminHandler_TrainingTokenMint_GrantsOwnPermissionAndReturnsToken -- one click on the page
// must leave the operator with a usable token: the agent's own -RL-derived checkpoint permission is
// granted, the plaintext is shown, and it is written through to agent-secrets.env so Reveal works.
func TestAdminHandler_TrainingTokenMint_GrantsOwnPermissionAndReturnsToken(t *testing.T) {
	store := trainingStore()
	secretsPath := filepath.Join(t.TempDir(), "agent-secrets.env")
	eventLog, err := userlog.NewFileEventLog(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileEventLog: %v", err)
	}
	t.Cleanup(func() { _ = eventLog.Close() })
	h := &handlers.AdminHandler{Store: store, EventLog: eventLog, AgentSecretsPath: secretsPath}
	h.Init()

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/training-tokens/a2/mint", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	plaintext := regexp.MustCompile(`[0-9a-f]{64}`).FindString(body)
	if plaintext == "" {
		t.Fatalf("mint page should show the new token, got: %s", body)
	}
	if !strings.Contains(body, "brawlpit.checkpoints.write") {
		t.Errorf("mint page should show the granted checkpoint permission, got: %s", body)
	}
	if len(store.granted) != 1 || store.granted[0] != "a2:brawlpit.checkpoints.write" {
		t.Errorf("granted = %v, want [a2:brawlpit.checkpoints.write]", store.granted)
	}
	recorded, ok := agentsecrets.Lookup(secretsPath, "BRAWLPIT-RL")
	if !ok || recorded != plaintext {
		t.Errorf("agent-secrets.env should record the minted token for BRAWLPIT-RL")
	}

	recs, err := eventLog.ReadFrom(context.Background(), 0, 10)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	var minted bool
	for _, rec := range recs {
		if rec.Event.Type == "iduna:admin.training_token.mint" {
			minted = true
			if strings.Contains(string(rec.Event.Data), plaintext) {
				t.Errorf("audit event must never contain the token value")
			}
		}
	}
	if !minted {
		t.Errorf("expected an iduna:admin.training_token.mint event, got: %+v", recs)
	}
}

// TestAdminHandler_TrainingTokenMint_RejectsNonTrainingAgent -- minting must not invent a
// checkpoint permission for an agent that isn't on the training roster.
func TestAdminHandler_TrainingTokenMint_RejectsNonTrainingAgent(t *testing.T) {
	store := trainingStore()
	h := &handlers.AdminHandler{Store: store}
	h.Init()

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/admin/training-tokens/a3/mint", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body: %s", rr.Code, rr.Body.String())
	}
	if len(store.granted) != 0 {
		t.Errorf("no permission should be granted, got %v", store.granted)
	}
}
