package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"iduna/internal/agentsecrets"
	"iduna/internal/auth"
	"iduna/internal/http/middleware"
	"iduna/internal/hwlive"
	"iduna/internal/mailinglist"
	"iduna/internal/store"
	"iduna/internal/userlog"
)

// AdminHandler serves the Back Office admin UI.
// All routes require iduna.admin permission (enforced at the mux level via middleware).
type AdminHandler struct {
	Store         store.IAMStore
	Mailinglist   *mailinglist.Store    // optional -- nil is handled gracefully (dashboard just omits the signup stats card)
	DB            *sql.DB               // raw truestore handle, for player/character queries not exposed via IAMStore (dragonsnshit account creation, GM tools)
	DriveSlurp    *DriveSlurpHandler    // OAuth-based Drive browse+slurp feature, S187-03/S188-05/S189-10
	EventLog      userlog.EventLog      // optional (S226-03); nil skips event emission entirely
	OpenExecutive *OpenExecutiveHandler // S506 -- reused for the /admin/openexecutive status+provision page, same core logic as the JSON API
	// AgentSecretsPath is var/agent-secrets.env (see internal/agentsecrets) -- the one place an
	// agent's plaintext M2M secret ("training key") is still recorded after the DB only keeps a
	// one-way hash. Empty disables both the "Reveal secret" button (agents() just omits it) and
	// the rotate-path write-through below, matching this handler's own "optional field, nil/empty
	// degrades gracefully" convention for EventLog/Mailinglist above.
	AgentSecretsPath string
	// HWLive drives Hammer World Live on the game box (admin_hwlive.go); nil = not configured, the page says so.
	HWLive *hwlive.Client
	mux    *http.ServeMux
}

// Init registers routes on the handler's internal mux. Call once after construction.
func (h *AdminHandler) Init() {
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("/admin", h.overview)
	// Real bug found live 2026-08-05: okemily.com's own nginx location for
	// "/admin/" (trailing slash) never matches a bare "/admin" request (nginx
	// prefix matching requires the literal "/admin/" prefix), so WordPress's
	// own catch-all 301-redirects bare "/admin" to "/admin/" first -- which
	// then DID reach IDUNA correctly, but had no matching handler here (Go's
	// ServeMux treats "/admin" as an exact-only pattern, not a subtree, since
	// it has no trailing slash) and 404'd. Registered directly here rather
	// than only fixed at the nginx layer, since localhost:8080/admin/ should
	// work regardless of which front door reaches it.
	h.mux.HandleFunc("/admin/", h.overview)
	h.mux.HandleFunc("/admin/users", h.users)
	h.mux.HandleFunc("/admin/users/", h.userAction)
	h.mux.HandleFunc("/admin/agents", h.agents)
	h.mux.HandleFunc("/admin/agents/", h.agentAction)
	h.mux.HandleFunc("/admin/training-tokens", h.trainingTokens)
	h.mux.HandleFunc("/admin/training-tokens/", h.trainingTokenAction)
	h.mux.HandleFunc("/admin/audit", h.audit)
	h.mux.HandleFunc("/admin/apples", h.apples)
	h.mux.HandleFunc("/admin/apples/", h.appleDetail)
	h.mux.HandleFunc("/admin/saga", h.saga)
	h.mux.HandleFunc("/admin/dragonsnshit/create", h.dragonsnshitCreate)
	h.mux.HandleFunc("/admin/gm", h.gmSearch)
	h.mux.HandleFunc("/admin/gm/", h.gmAccountAction)
	h.mux.HandleFunc("/admin/clubs", h.clubsIndex)
	h.mux.HandleFunc("/admin/clubs/", h.clubsRouter)
	h.mux.HandleFunc("/admin/identities", h.identitiesRouter)
	h.mux.HandleFunc("/admin/identities/", h.identitiesRouter)
	h.mux.HandleFunc("/admin/openexecutive", h.openExecutiveStatus)
	h.mux.HandleFunc("/admin/openexecutive/provision", h.openExecutiveProvision)
	h.mux.HandleFunc("/admin/promptoverse-queue", h.promptoverseQueue)
	h.mux.HandleFunc("/admin/promptoverse-queue/remove", h.promptoverseQueueRemove)
	h.mux.HandleFunc("/admin/hwlive", h.hwlivePage)
	h.mux.HandleFunc("/admin/hwlive/", h.hwliveAction)
	h.mux.HandleFunc("/admin/drive-slurp", h.DriveSlurp.page)
	h.mux.HandleFunc("/admin/drive-slurp/oauth/start", h.DriveSlurp.oauthStart)
	h.mux.HandleFunc("/admin/drive-slurp/oauth/callback", h.DriveSlurp.oauthCallback)
	h.mux.HandleFunc("/admin/drive-slurp/oauth/disconnect", h.DriveSlurp.oauthDisconnect)
	h.mux.HandleFunc("/admin/drive-slurp/enqueue", h.DriveSlurp.enqueue)
	h.mux.HandleFunc("/admin/drive-slurp/events", h.DriveSlurp.events)
	h.mux.HandleFunc("/admin/drive-slurp/upload", h.DriveSlurp.upload)
}

// ServeHTTP dispatches admin routes. Mount at /admin and /admin/ with auth middleware.
func (h *AdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *AdminHandler) routeHandler() http.Handler { return h }

// --- overview ---

func (h *AdminHandler) overview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	users, _ := h.Store.ListUsers(ctx, 5)
	agents, _ := h.Store.ListAgents(ctx)
	events, _ := h.Store.ListIAMEvents(ctx, 5)

	// Mailing-list signup stats (founder, live: "dashboard can show email
	// signups stats"). Mailinglist is optional (nil when MAILING_LIST_DB_PATH
	// isn't configured for this deployment) -- degrades to omitting the card
	// rather than erroring, same "optional dependency, graceful absence"
	// shape RecentUsers/RecentEvents already use via their own `_` error discards.
	var signupTotal int
	var signupBySource []mailinglist.SourceCount
	if h.Mailinglist != nil {
		signupTotal, _ = h.Mailinglist.Count()
		signupBySource, _ = h.Mailinglist.CountsBySource()
	}

	renderHTML(w, adminOverviewTmpl, map[string]any{
		"Title":          "Back Office",
		"RecentUsers":    users,
		"AgentCount":     len(agents),
		"RecentEvents":   events,
		"HasMailinglist": h.Mailinglist != nil,
		"SignupTotal":    signupTotal,
		"SignupBySource": signupBySource,
		"Now":            time.Now().UTC().Format("2006-01-02 15:04 UTC"),
	})
}

// --- users ---

func (h *AdminHandler) users(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	users, err := h.Store.ListUsers(ctx, 200)
	if err != nil {
		http.Error(w, "failed to list users: "+err.Error(), http.StatusInternalServerError)
		return
	}
	roles, _ := h.Store.ListRoles(ctx)
	renderHTML(w, adminUsersTmpl, map[string]any{
		"Title": "User Management",
		"Users": users,
		"Roles": roles,
	})
}

// userAction handles POST /admin/users/{id}/{action}
func (h *AdminHandler) userAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	// Path: /admin/users/{id}/{action}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/users/"), "/")
	if len(parts) < 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	userID, action := parts[0], parts[1]
	if userID == "" || action == "" {
		http.Error(w, "missing user id or action", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	operatorID := middleware.SubjectFromContext(ctx)

	var opErr error
	switch action {
	case "suspend":
		opErr = h.Store.UpdateUserStatus(ctx, userID, "SUSPENDED", operatorID)
		if opErr == nil {
			emitAuthEvent(ctx, h.EventLog, "iduna:admin.user.suspend", "iduna-admin", map[string]any{
				"user_id": userID, "operator_id": operatorID,
			})
		}
	case "activate":
		opErr = h.Store.UpdateUserStatus(ctx, userID, "ACTIVE", operatorID)
		if opErr == nil {
			emitAuthEvent(ctx, h.EventLog, "iduna:admin.user.unsuspend", "iduna-admin", map[string]any{
				"user_id": userID, "operator_id": operatorID,
			})
		}
	case "roles":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		roleID := r.FormValue("role_id")
		verb := r.FormValue("verb") // "assign" or "revoke"
		if roleID == "" {
			http.Error(w, "role_id required", http.StatusBadRequest)
			return
		}
		if verb == "revoke" {
			opErr = h.Store.RevokeRole(ctx, userID, roleID, operatorID)
			if opErr == nil {
				emitAuthEvent(ctx, h.EventLog, "iduna:admin.role.revoke", "iduna-admin", map[string]any{
					"user_id": userID, "role_id": roleID, "operator_id": operatorID,
				})
			}
		} else {
			opErr = h.Store.AssignRole(ctx, userID, roleID, operatorID)
			if opErr == nil {
				emitAuthEvent(ctx, h.EventLog, "iduna:admin.role.assign", "iduna-admin", map[string]any{
					"user_id": userID, "role_id": roleID, "operator_id": operatorID,
				})
			}
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}

	if opErr != nil {
		http.Error(w, "operation failed: "+opErr.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// --- agents ---

func (h *AdminHandler) agents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		agentType := strings.TrimSpace(r.FormValue("type"))
		ownerID := strings.TrimSpace(r.FormValue("owner_user_id"))
		operatorID := middleware.SubjectFromContext(ctx)
		if name == "" || ownerID == "" {
			http.Error(w, "name and owner_user_id required", http.StatusBadRequest)
			return
		}
		if _, err := h.Store.CreateAgent(ctx, ownerID, name, agentType, operatorID); err != nil {
			http.Error(w, "failed to create agent: "+err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/admin/agents", http.StatusSeeOther)
		return
	}

	agents, err := h.Store.ListAgents(ctx)
	if err != nil {
		http.Error(w, "failed to list agents: "+err.Error(), http.StatusInternalServerError)
		return
	}
	users, _ := h.Store.ListUsers(ctx, 200)
	renderHTML(w, adminAgentsTmpl, map[string]any{
		"Title":          "Agent Registry",
		"Agents":         agents,
		"Users":          users,
		"HasSecretsFile": h.AgentSecretsPath != "",
	})
}

// agentAction handles POST /admin/agents/{id}/suspend
func (h *AdminHandler) agentAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/agents/"), "/")
	if len(parts) < 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	agentID, action := parts[0], parts[1]
	ctx := r.Context()
	operatorID := middleware.SubjectFromContext(ctx)

	switch action {
	case "suspend":
		if err := h.Store.UpdateAgentStatus(ctx, agentID, "SUSPENDED", operatorID); err != nil {
			http.Error(w, "operation failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:admin.agent.suspend", "iduna-admin", map[string]any{
			"agent_id": agentID, "operator_id": operatorID,
		})
	case "activate":
		if err := h.Store.UpdateAgentStatus(ctx, agentID, "ACTIVE", operatorID); err != nil {
			http.Error(w, "operation failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:admin.agent.unsuspend", "iduna-admin", map[string]any{
			"agent_id": agentID, "operator_id": operatorID,
		})
	case "permissions":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		permName := strings.TrimSpace(r.FormValue("permission_name"))
		verb := r.FormValue("verb") // "grant" or "revoke"
		if permName == "" {
			http.Error(w, "permission_name required", http.StatusBadRequest)
			return
		}
		var opErr error
		var eventType string
		if verb == "revoke" {
			opErr = h.Store.RevokeAgentPermission(ctx, agentID, permName, operatorID)
			eventType = "iduna:admin.agent_permission.revoke"
		} else {
			opErr = h.Store.GrantAgentPermission(ctx, agentID, permName, operatorID)
			eventType = "iduna:admin.agent_permission.grant"
		}
		if opErr != nil {
			http.Error(w, "operation failed: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		emitAuthEvent(ctx, h.EventLog, eventType, "iduna-admin", map[string]any{
			"agent_id": agentID, "permission_name": permName, "operator_id": operatorID,
		})
	case "secret":
		plaintext, err := h.rotateAgentSecret(ctx, agentID, operatorID)
		if err != nil {
			http.Error(w, "failed to set credential: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// Never the plaintext itself -- same "never log the raw credential" discipline this
		// repo's other real auth-event emissions already follow (e.g. AgentAuthHandler's own
		// failure event logs only the attempted agent_name, never agent_secret).
		emitAuthEvent(ctx, h.EventLog, "iduna:admin.agent.secret_rotate", "iduna-admin", map[string]any{
			"agent_id": agentID, "operator_id": operatorID,
		})
		// One-time reveal: this plaintext is never retrievable again after this
		// response (only the bcrypt/SHA-256 hash is persisted) UNLESS the write-through
		// above succeeded, in which case "Reveal secret" on the agents list can show it again.
		renderHTML(w, adminAgentSecretTmpl, map[string]any{
			"Title":     "Agent Credential",
			"AgentID":   agentID,
			"Plaintext": plaintext,
			"Revealed":  false,
		})
		return
	case "reveal-secret":
		// Read-only, but a POST (not a GET) on purpose, matching every other action in this
		// dispatcher: a plaintext M2M secret is exactly the kind of response you don't want
		// sitting in browser history/referrer headers/proxy access logs the way a GET URL can.
		if h.AgentSecretsPath == "" {
			http.Error(w, "agent secrets file not configured on this deployment", http.StatusNotFound)
			return
		}
		agent, err := h.Store.GetAgentByID(ctx, agentID)
		if err != nil {
			http.Error(w, "agent not found: "+err.Error(), http.StatusNotFound)
			return
		}
		if agent == nil {
			http.Error(w, "agent not found", http.StatusNotFound)
			return
		}
		plaintext, ok := agentsecrets.Lookup(h.AgentSecretsPath, agent.Name)
		if !ok {
			http.Error(w, "no recorded plaintext for this agent -- it was likely provisioned before this feature existed and never rotated since; use \"Generate Secret\" to rotate it, which will make it revealable going forward", http.StatusNotFound)
			return
		}
		// Deliberately NOT an emitAuthEvent call with the plaintext -- same "never log the raw
		// credential" discipline as the rotate case above. The reveal ITSELF (not the secret
		// value) is worth a real audit trail entry, since this is root M2M credential access.
		emitAuthEvent(ctx, h.EventLog, "iduna:admin.agent.secret_reveal", "iduna-admin", map[string]any{
			"agent_id": agentID, "operator_id": operatorID,
		})
		renderHTML(w, adminAgentSecretTmpl, map[string]any{
			"Title":     "Agent Credential",
			"AgentID":   agentID,
			"Plaintext": plaintext,
			"Revealed":  true,
		})
		return
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/admin/agents", http.StatusSeeOther)
}

// --- training tokens ---

// trainingTokenRow is the per-agent view model for /admin/training-tokens.
type trainingTokenRow struct {
	ID                string
	Name              string
	Status            string
	Permissions       []string
	HasCredential     bool
	HasRecordedSecret bool
	// ExpectedPermission is the checkpoint-write permission minting would grant this agent when
	// it has none yet (derived from its name); empty for agents that don't follow that naming.
	ExpectedPermission  string
	HasCheckpointAccess bool
}

func hasCheckpointWrite(permissions []string) bool {
	for _, p := range permissions {
		if strings.HasSuffix(p, ".checkpoints.write") {
			return true
		}
	}
	return false
}

// trainingPermissionFor derives the checkpoint-write permission a training agent should hold from
// its own name: BRAWLPIT-RL -> brawlpit.checkpoints.write, D2-RL -> d2.checkpoints.write. Matches the
// names/permissions config/agents.json declares for these agents, so minting from this page can
// finish the job cmd/bootstrap normally does instead of sending the operator off to grant it by
// hand on the Agent Registry first. Empty when the name doesn't follow the -RL convention.
func trainingPermissionFor(name string) string {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if !strings.HasSuffix(upper, "-RL") || len(upper) == len("-RL") {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(upper, "-RL")) + ".checkpoints.write"
}

// isTrainingAgent reports whether an agent belongs on the training-token page: it holds a
// checkpoint-write permission already, or its -RL name says it is meant to. Registering agents and
// granting arbitrary permissions still happens on the Agent Registry -- this page only covers the
// training roster and the one permission its tokens need.
func isTrainingAgent(a auth.Agent) bool {
	return hasCheckpointWrite(a.Permissions) || trainingPermissionFor(a.Name) != ""
}

func (h *AdminHandler) trainingTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	agents, err := h.Store.ListAgents(ctx)
	if err != nil {
		http.Error(w, "failed to list agents: "+err.Error(), http.StatusInternalServerError)
		return
	}
	rows := make([]trainingTokenRow, 0, len(agents))
	for _, a := range agents {
		if !isTrainingAgent(a) {
			continue
		}
		row := trainingTokenRow{
			ID:                  a.ID,
			Name:                a.Name,
			Status:              a.Status,
			Permissions:         a.Permissions,
			HasCredential:       a.HasCredential,
			HasCheckpointAccess: hasCheckpointWrite(a.Permissions),
		}
		if !row.HasCheckpointAccess {
			row.ExpectedPermission = trainingPermissionFor(a.Name)
		}
		if h.AgentSecretsPath != "" {
			_, row.HasRecordedSecret = agentsecrets.Lookup(h.AgentSecretsPath, a.Name)
		}
		rows = append(rows, row)
	}
	renderHTML(w, adminTrainingTokensTmpl, map[string]any{
		"Title":          "Training Tokens",
		"Agents":         rows,
		"HasSecretsFile": h.AgentSecretsPath != "",
	})
}

// trainingTokenAction handles POST /admin/training-tokens/{id}/mint.
func (h *AdminHandler) trainingTokenAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/training-tokens/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] != "mint" {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	agentID := parts[0]
	ctx := r.Context()
	operatorID := middleware.SubjectFromContext(ctx)

	agent, err := h.Store.GetAgentByID(ctx, agentID)
	if err != nil {
		http.Error(w, "agent not found: "+err.Error(), http.StatusNotFound)
		return
	}
	if agent == nil {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	if !isTrainingAgent(*agent) {
		http.Error(w, "agent "+agent.Name+" is not a training agent -- grant it a checkpoint-write permission on the Agent Registry first, then mint its token here", http.StatusBadRequest)
		return
	}
	// A seeded -RL training agent that never got its permission (cmd/bootstrap not run against this
	// database, the exact state that left trainers without a working token) gets it here, so one
	// click on this page yields a token that can actually write checkpoints. Agents that already
	// hold one are never widened beyond it.
	if !hasCheckpointWrite(agent.Permissions) {
		perm := trainingPermissionFor(agent.Name)
		if perm == "" {
			http.Error(w, "agent "+agent.Name+" has no checkpoint-write permission and none can be derived from its name -- grant one on the Agent Registry first", http.StatusBadRequest)
			return
		}
		if err := h.Store.GrantAgentPermission(ctx, agentID, perm, operatorID); err != nil {
			http.Error(w, "failed to grant "+perm+": "+err.Error(), http.StatusInternalServerError)
			return
		}
		emitAuthEvent(ctx, h.EventLog, "iduna:admin.agent_permission.grant", "iduna-admin", map[string]any{
			"agent_id": agentID, "permission_name": perm, "operator_id": operatorID,
		})
		if refreshed, err := h.Store.GetAgentByID(ctx, agentID); err == nil && refreshed != nil {
			agent = refreshed
		}
	}
	plaintext, err := h.rotateAgentSecret(ctx, agentID, operatorID)
	if err != nil {
		http.Error(w, "failed to mint training token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The token value itself is never logged -- same discipline as every other credential path.
	emitAuthEvent(ctx, h.EventLog, "iduna:admin.training_token.mint", "iduna-admin", map[string]any{
		"agent_id": agentID, "agent_name": agent.Name, "operator_id": operatorID,
	})
	renderHTML(w, adminTrainingTokenTmpl, map[string]any{
		"Title":       "Training Token",
		"AgentID":     agent.ID,
		"AgentName":   agent.Name,
		"Plaintext":   plaintext,
		"Permissions": agent.Permissions,
	})
}

// rotateAgentSecret generates a fresh M2M secret for an agent, persists its hash, and writes the
// plaintext through to agent-secrets.env (merge-safe, see internal/agentsecrets) so "Reveal
// secret" keeps working afterwards instead of only ever reflecting whatever cmd/bootstrap last
// wrote. Shared by the Agent Registry's rotate action and /admin/training-tokens; the caller owns
// the audit event, since the two surfaces record different intents (rotate vs. mint a training
// token). The write-through is best-effort: a read-only filesystem or an unset path must never
// break a rotation that already succeeded in the database -- the caller still shows the plaintext
// once in its response.
func (h *AdminHandler) rotateAgentSecret(ctx context.Context, agentID, operatorID string) (string, error) {
	plaintext, err := generateAgentSecret(32)
	if err != nil {
		return "", err
	}
	if err := h.Store.SetAgentCredential(ctx, agentID, plaintext, operatorID); err != nil {
		return "", err
	}
	if h.AgentSecretsPath != "" {
		if agent, err := h.Store.GetAgentByID(ctx, agentID); err == nil && agent != nil {
			_ = agentsecrets.WriteMerged(h.AgentSecretsPath, map[string]string{agent.Name: plaintext})
		}
	}
	return plaintext, nil
}

// generateAgentSecret returns a cryptographically random hex string of
// byteLen bytes, mirroring cmd/bootstrap's generateSecret.
func generateAgentSecret(byteLen int) (string, error) {
	b := make([]byte, byteLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// --- audit ---

func (h *AdminHandler) audit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	events, err := h.Store.ListIAMEvents(ctx, 200)
	if err != nil {
		http.Error(w, "failed to load audit log: "+err.Error(), http.StatusInternalServerError)
		return
	}
	renderHTML(w, adminAuditTmpl, map[string]any{
		"Title":  "Audit Log",
		"Events": events,
	})
}

// --- apples ---

func (h *AdminHandler) apples(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()

	q := r.URL.Query()
	agentID := q.Get("agent_id")
	sourceRepo := q.Get("source_repo")
	appleType := q.Get("apple_type")
	limit := 200

	apples, err := h.Store.ListApples(ctx, agentID, sourceRepo, appleType, limit)
	if err != nil {
		http.Error(w, "failed to list apples: "+err.Error(), http.StatusInternalServerError)
		return
	}
	renderHTML(w, adminApplesTmpl, map[string]any{
		"Title":      "Apples Ledger",
		"Apples":     apples,
		"AgentID":    agentID,
		"SourceRepo": sourceRepo,
		"AppleType":  appleType,
	})
}

// --- carepyre ---
//
// MOVED to IDUNA_PRO, founder real-time 2026-09-08: "move the contact form to idunapro" (see
// main.go's own note on this). This admin page and its backing carepyre_contact_submissions
// reads are gone from IDUNA; the equivalent live view is IDUNA_PRO's console.html "Contact Form"
// panel, gated on contacts.manage instead of this file's own catch-all iduna.admin.

func (h *AdminHandler) appleDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/admin/apples/")
	idStr = strings.Trim(idStr, "/")
	if idStr == "" {
		http.Redirect(w, r, "/admin/apples", http.StatusSeeOther)
		return
	}
	id, err := parseInt64(idStr)
	if err != nil || id <= 0 {
		http.Error(w, "invalid apple id", http.StatusBadRequest)
		return
	}
	apple, err := h.Store.GetApple(r.Context(), id)
	if err != nil {
		http.Error(w, "apple not found", http.StatusNotFound)
		return
	}

	var metaStr string
	if len(apple.Metadata) > 0 && string(apple.Metadata) != "null" {
		var m any
		if err := json.Unmarshal(apple.Metadata, &m); err == nil {
			out, _ := json.MarshalIndent(m, "", "  ")
			metaStr = string(out)
		} else {
			metaStr = string(apple.Metadata)
		}
	}

	renderHTML(w, adminAppleDetailTmpl, map[string]any{
		"Title":    fmt.Sprintf("Apple #%d", apple.ID),
		"Apple":    apple,
		"Metadata": metaStr,
	})
}

func parseInt64(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

// --- helpers ---

func renderHTML(w http.ResponseWriter, tmpl *template.Template, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		http.Error(w, "template error: "+err.Error(), http.StatusInternalServerError)
	}
}

// --- templates ---

var adminBase = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} — IDUNA Back Office</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:"Georgia","Times New Roman",serif;background:#f5f2ee;color:#1a1a1a;font-size:14px;line-height:1.55;padding-left:190px}
a{color:#5a3e36;text-decoration:none}
a:hover{text-decoration:underline}
/* Left menu, always there (S-9966, kanban cruise queue: "update the IDUNA OG menu interface so
   its a left menu thats always there keep it simple and nice let us scroll up and down on the
   menu if it gets that long") -- fixed to the viewport's own left edge so it never scrolls out
   of view with the page content, and independently scrollable (overflow-y: auto) so a future,
   longer link list degrades to its own scrollbar instead of pushing content down or overflowing
   the viewport. */
nav{position:fixed;top:0;left:0;bottom:0;width:190px;background:#1a1a1a;color:#ccc;padding:16px 0;display:flex;flex-direction:column;gap:2px;overflow-y:auto}
nav .brand{color:#c4a882;font-weight:bold;letter-spacing:.04em;padding:0 20px 4px}
nav .subbrand{color:#666;font-size:11px;padding:0 20px 14px;display:block}
nav a{color:#ccc;font-size:13px;padding:7px 20px;display:block}
nav a:hover{color:#fff;background:#2a2a2a;text-decoration:none}
nav .signout{margin-top:auto;border-top:1px solid #333;padding-top:10px;color:#888;font-size:11px}
.container{max-width:1100px;margin:0 auto;padding:24px}
h1{font-size:22px;font-weight:normal;border-bottom:1px solid #c0b8b0;padding-bottom:8px;margin-bottom:20px;letter-spacing:.02em}
h2{font-size:16px;font-weight:normal;margin:20px 0 10px;color:#3a2a24}
table{width:100%;border-collapse:collapse;font-size:13px;margin-bottom:24px}
th{background:#e8e0d8;text-align:left;padding:7px 10px;font-weight:normal;letter-spacing:.03em;border-bottom:2px solid #c0b8b0}
td{padding:7px 10px;border-bottom:1px solid #ddd8d0;vertical-align:top}
tr:hover td{background:#f0ece6}
.badge{display:inline-block;padding:2px 7px;border-radius:2px;font-size:11px;letter-spacing:.03em;font-family:monospace}
.badge-active{background:#d4edda;color:#1a5c2a}
.badge-pending{background:#fff3cd;color:#7a5800}
.badge-suspended{background:#f8d7da;color:#7a1a1a}
.badge-decommissioned{background:#e2e3e5;color:#555}
button,input[type=submit]{font-size:12px;padding:4px 12px;cursor:pointer;border:1px solid #888;background:#f0ece6;font-family:inherit}
button:hover,input[type=submit]:hover{background:#e0d8d0}
button.danger,input[type=submit].danger{border-color:#b85c5c;color:#7a1a1a}
input[type=text],input[type=email],select{font-size:13px;padding:4px 8px;border:1px solid #bbb;background:#fff;font-family:inherit}
form.inline{display:inline}
.meta{font-size:11px;color:#888;font-family:monospace}
.section-card{background:#fff;border:1px solid #ddd8d0;padding:16px;margin-bottom:20px}
.empty{color:#888;font-style:italic;padding:12px}
pre{background:#1a1a1a;color:#d4d0c8;padding:12px;font-size:11px;overflow-x:auto;border-radius:2px}
</style>
</head>
<body>
<nav>
  <span class="brand">IDUNA</span>
  <span class="subbrand">Back Office</span>
  <a href="/admin">Overview</a>
  <a href="/admin/users">Users</a>
  <a href="/admin/agents">Agents</a>
  <a href="/admin/training-tokens">Training Tokens</a>
  <a href="/admin/audit">Audit Log</a>
  <a href="/admin/apples">Apples</a>
  <a href="/admin/saga">SAGA</a>
  <a href="/admin/dragonsnshit/create">DragonsNShit</a>
  <a href="/admin/gm">GM Tools</a>
  <a href="/admin/promptoverse-queue">Prompt-o-verse Queue</a>
  <a href="/admin/drive-slurp">Drive Slurp</a>
  <a href="/admin/kanban">Kanban</a>
  <a href="/admin/hwlive">Hammer World Live</a>
  <a href="/admin/qr">QR Codes</a>
  <a href="/admin/nock">NOCK / BRAWLPIT Levels</a>
  <a href="https://exec.okemily.com" target="_blank" rel="noopener noreferrer">OpenExecutive</a>
  <a href="/admin/openexecutive">OpenExecutive Admin</a>
  <a href="/admin/coder">Coder Agent</a>
  <a href="/admin/gfd-items">GFD Items</a>
  <a href="/admin/gfd-mob-drops">GFD Mob Drops</a>
  <a href="/admin/gfd-mob-spawns">GFD Mob Spawns</a>
  <a href="/admin/gfd-dungeon-roster">GFD Dungeon Roster</a>
  <a href="/admin/gfd-registration">GFD Registration</a>
  <a href="/admin/deadweight">DEADWEIGHT</a>
  <a href="/admin/clubs">WOTAN Clubs</a>
  <a href="/admin/identities">WOTAN Identities</a>
  <a href="/admin/logout" class="signout">Sign out</a>
</nav>
<div class="container">
{{block "body" .}}{{end}}
</div>
</body>
</html>`

func mustParseTmpl(name, body string) *template.Template {
	return template.Must(template.New(name).Funcs(template.FuncMap{
		"statusBadge": func(s string) template.HTML {
			cls := "badge-" + strings.ToLower(s)
			return template.HTML(fmt.Sprintf(`<span class="badge %s">%s</span>`, cls, s))
		},
		"fmtTime": func(t time.Time) string {
			return t.UTC().Format("2006-01-02 15:04")
		},
		"fmtPayload": func(b []byte) string {
			if len(b) == 0 || string(b) == "null" {
				return "—"
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				return string(b)
			}
			out, _ := json.MarshalIndent(m, "", "  ")
			return string(out)
		},
		"userRoles": func(u auth.User) string {
			if len(u.Roles) == 0 {
				return "—"
			}
			return strings.Join(u.Roles, ", ")
		},
		"join": func(items []string, sep string) string {
			return strings.Join(items, sep)
		},
	}).Parse(adminBase + body))
}

var adminOverviewTmpl = mustParseTmpl("overview", `
{{define "body"}}
<h1>Back Office Overview</h1>
<p class="meta">{{.Now}}</p>

<div style="display:grid;grid-template-columns:1fr 1fr;gap:20px;margin-top:20px">
<div class="section-card">
  <h2>Recent Users</h2>
  {{if .RecentUsers}}
  <table>
  <tr><th>Email</th><th>Status</th><th>Roles</th></tr>
  {{range .RecentUsers}}
  <tr>
    <td>{{.Email}}</td>
    <td>{{statusBadge .Status}}</td>
    <td class="meta">{{userRoles .}}</td>
  </tr>
  {{end}}
  </table>
  <a href="/admin/users">→ All users</a>
  {{else}}<p class="empty">No users yet.</p>{{end}}
</div>

<div class="section-card">
  <h2>Recent Audit Events</h2>
  {{if .RecentEvents}}
  <table>
  <tr><th>Event</th><th>Aggregate</th><th>Time</th></tr>
  {{range .RecentEvents}}
  <tr>
    <td class="meta">{{.EventType}}</td>
    <td class="meta">{{.AggregateType}}/{{.AggregateID}}</td>
    <td class="meta">{{fmtTime .RecordedAt}}</td>
  </tr>
  {{end}}
  </table>
  <a href="/admin/audit">→ Full audit log</a>
  {{else}}<p class="empty">No events yet.</p>{{end}}
</div>
</div>

<div style="display:grid;grid-template-columns:1fr 1fr;gap:20px;margin-top:0">
<div class="section-card" style="margin-top:0">
  <h2>Quick Actions</h2>
  <table>
  <tr><td><a href="/admin/dragonsnshit/create">Create DragonsNShit account</a></td><td class="meta">real player + credential + character, one form</td></tr>
  <tr><td><a href="/admin/gm">Game Master tools</a></td><td class="meta">search + disable/enable a DragonsNShit account</td></tr>
  <tr><td><a href="/admin/saga">SAGA divergence queue</a></td><td class="meta">vaporware debt + dark matter, per repo</td></tr>
  <tr><td><a href="/admin/agents">Register a new agent</a></td><td class="meta">M2M credential, permission grants</td></tr>
  <tr><td><a href="/admin/training-tokens">Mint a training token</a></td><td class="meta">working credential for a training agent, ready for its trainer</td></tr>
  <tr><td><a href="/admin/apples">Apples ledger</a></td><td class="meta">golden documentation audit trail</td></tr>
  <tr><td><a href="/admin/clubs">WOTAN Clubs</a></td><td class="meta">search, suspend, transfer, audit; platform caps + permission catalog</td></tr>
  <tr><td><a href="/admin/identities">WOTAN Identities</a></td><td class="meta">linked accounts, upload keys, force-unlink, operator-assisted merge</td></tr>
  </table>
</div>

{{if .HasMailinglist}}
<div class="section-card" style="margin-top:0">
  <h2>Mailing List Signups</h2>
  <table>
  <tr><th>Source</th><th>Count</th></tr>
  {{range .SignupBySource}}
  <tr><td class="meta">{{.Source}}</td><td>{{.Count}}</td></tr>
  {{end}}
  <tr><td><b>Total</b></td><td><b>{{.SignupTotal}}</b></td></tr>
  </table>
</div>
{{end}}
</div>

<div class="section-card" style="margin-top:20px">
  <h2>System</h2>
  <table>
  <tr><th>Component</th><th>Value</th></tr>
  <tr><td>Agent registry</td><td>{{.AgentCount}} agents registered — <a href="/admin/agents">manage</a></td></tr>
  </table>
</div>
{{end}}`)

var adminUsersTmpl = mustParseTmpl("users", `
{{define "body"}}
<h1>User Management</h1>
{{if .Users}}
<table>
<tr><th>Email</th><th>Handle</th><th>Status</th><th>Roles</th><th>Actions</th></tr>
{{range .Users}}
<tr>
  <td>{{.Email}}</td>
  <td class="meta">{{if .Handle}}{{.Handle}}{{else}}—{{end}}</td>
  <td>{{statusBadge .Status}}</td>
  <td class="meta">{{userRoles .}}</td>
  <td>
    {{if eq .Status "ACTIVE"}}
    <form class="inline" method="POST" action="/admin/users/{{.IDString}}/suspend">
      <button type="submit" class="danger" onclick="return confirm('Suspend this user?')">Suspend</button>
    </form>
    {{else if eq .Status "SUSPENDED"}}
    <form class="inline" method="POST" action="/admin/users/{{.IDString}}/activate">
      <button type="submit">Activate</button>
    </form>
    {{end}}
    &nbsp;
    {{if $.Roles}}
    <form class="inline" method="POST" action="/admin/users/{{.IDString}}/roles">
      <input type="hidden" name="verb" value="assign">
      <select name="role_id" style="font-size:11px;padding:2px">
        {{range $.Roles}}<option value="{{.ID}}">{{.Name}}</option>{{end}}
      </select>
      <input type="submit" value="+ Role">
    </form>
    {{end}}
  </td>
</tr>
{{end}}
</table>
{{else}}
<p class="empty">No users registered yet.</p>
{{end}}
{{end}}`)

var adminAgentsTmpl = mustParseTmpl("agents", `
{{define "body"}}
<h1>Agent Registry</h1>

<div class="section-card">
<h2>Register New Agent</h2>
<form method="POST" action="/admin/agents" style="display:flex;gap:10px;flex-wrap:wrap;align-items:flex-end">
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Name</label>
    <input type="text" name="name" placeholder="EMILY" required>
  </div>
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Type</label>
    <input type="text" name="type" placeholder="ops_agent">
  </div>
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Owner User ID</label>
    {{if .Users}}
    <select name="owner_user_id">
      {{range .Users}}<option value="{{.IDString}}">{{.Email}}</option>{{end}}
    </select>
    {{else}}
    <input type="text" name="owner_user_id" placeholder="UUID">
    {{end}}
  </div>
  <div><input type="submit" value="Register Agent"></div>
</form>
</div>

{{if .Agents}}
<table>
<tr><th>Name</th><th>Type</th><th>Status</th><th>Credential</th><th>Permissions</th><th>Owner</th><th>Created</th><th>Actions</th></tr>
{{range .Agents}}
<tr>
  <td>{{.Name}}</td>
  <td class="meta">{{if .Type}}{{.Type}}{{else}}—{{end}}</td>
  <td>{{statusBadge .Status}}</td>
  <td class="meta">{{if .HasCredential}}set{{else}}—{{end}}</td>
  <td class="meta">{{if .Permissions}}{{join .Permissions ", "}}{{else}}—{{end}}</td>
  <td class="meta">{{.OwnerUserID}}</td>
  <td class="meta">{{fmtTime .CreatedAt}}</td>
  <td>
    {{if eq .Status "ACTIVE"}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/suspend">
      <button type="submit" class="danger" onclick="return confirm('Suspend this agent?')">Suspend</button>
    </form>
    {{else if eq .Status "SUSPENDED"}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/activate">
      <button type="submit">Activate</button>
    </form>
    {{end}}
    &nbsp;
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/permissions">
      <input type="hidden" name="verb" value="grant">
      <input type="text" name="permission_name" placeholder="domain.action" style="width:130px;font-size:11px;padding:2px">
      <input type="submit" value="+ Perm">
    </form>
    {{if .Permissions}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/permissions">
      <input type="hidden" name="verb" value="revoke">
      <select name="permission_name" style="font-size:11px;padding:2px">
        {{range .Permissions}}<option value="{{.}}">{{.}}</option>{{end}}
      </select>
      <input type="submit" value="− Perm">
    </form>
    {{end}}
    &nbsp;
    {{if not .HasCredential}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/secret">
      <button type="submit">Generate Secret</button>
    </form>
    {{else}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/secret">
      <button type="submit" onclick="return confirm('Rotate this agent secret? The current secret stops working immediately.')">Rotate secret</button>
    </form>
    {{if $.HasSecretsFile}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/reveal-secret">
      <button type="submit">Reveal secret</button>
    </form>
    {{end}}
    {{end}}
  </td>
</tr>
{{end}}
</table>
{{else}}
<p class="empty">No agents registered yet. Use the form above to register your first agent.</p>
{{end}}
<p class="meta">New agents start <span class="badge badge-pending">PENDING</span> — inert, no credential, no capabilities.
They flip to <span class="badge badge-active">ACTIVE</span> automatically once both a secret and at least one
permission exist.</p>
{{end}}`)

var adminAgentSecretTmpl = mustParseTmpl("agent-secret", `
{{define "body"}}
<h1>Agent Credential</h1>
<div class="section-card">
{{if .Revealed}}
<p style="margin-bottom:12px">Recorded plaintext for this agent, read from <code>agent-secrets.env</code>.</p>
{{else}}
<p style="margin-bottom:12px"><strong>Copy it now.</strong> Store it wherever the agent reads its
credential from (e.g. an env file or secrets manager) -- you can come back to
<a href="/admin/agents">Agent Registry</a> and use "Reveal secret" to see it again later.</p>
{{end}}
<pre style="font-size:13px">{{.Plaintext}}</pre>
<p class="meta" style="margin-top:12px">Agent ID: {{.AgentID}}</p>
</div>
<a href="/admin/agents">← Back to Agent Registry</a>
{{end}}`)

var adminTrainingTokensTmpl = mustParseTmpl("training-tokens", `
{{define "body"}}
<h1>Training Tokens</h1>
<p class="meta" style="margin-bottom:16px">
A training token is an agent's machine credential: the trainer hands it over at
<code>POST /api/v1/auth/agent</code> and gets back a one-hour JWT carrying that agent's
checkpoint permissions. Minting replaces the previous token for that agent, which stops working
immediately. Agents and their permissions are managed on the <a href="/admin/agents">Agent Registry</a>.
</p>

{{if .Agents}}
<table>
<tr><th>Agent</th><th>Status</th><th>Checkpoint access</th><th>Token</th><th>Actions</th></tr>
{{range .Agents}}
<tr>
  <td>{{.Name}}<br><span class="meta">{{.ID}}</span></td>
  <td>{{statusBadge .Status}}</td>
  <td class="meta">
    {{if .HasCheckpointAccess}}{{join .Permissions ", "}}
    {{else}}no checkpoint permission yet — minting grants <code>{{.ExpectedPermission}}</code>{{end}}
  </td>
  <td class="meta">
    {{if .HasRecordedSecret}}recorded — reveal with the button
    {{else if .HasCredential}}set, but no plaintext recorded — mint to get a usable one
    {{else}}none yet — mint one{{end}}
  </td>
  <td>
    <form class="inline" method="POST" action="/admin/training-tokens/{{.ID}}/mint">
      <button type="submit" onclick="return confirm('Mint a new training token for {{.Name}}? The current token stops working immediately.')">{{if .HasCredential}}Mint new token{{else}}Mint token{{end}}</button>
    </form>
    {{if and .HasRecordedSecret $.HasSecretsFile}}
    <form class="inline" method="POST" action="/admin/agents/{{.ID}}/reveal-secret">
      <button type="submit">Reveal</button>
    </form>
    {{end}}
  </td>
</tr>
{{end}}
</table>
{{else}}
<p class="empty">No training agents yet — an agent shows up here once it holds a checkpoint-write
permission (e.g. <code>shankpit.checkpoints.write</code>) or is named like <code>SHANKPIT-RL</code>.
Register one on the <a href="/admin/agents">Agent Registry</a>.</p>
{{end}}
{{end}}`)

var adminTrainingTokenTmpl = mustParseTmpl("training-token", `
{{define "body"}}
<h1>Training Token — {{.AgentName}}</h1>
<div class="section-card">
<p style="margin-bottom:12px"><strong>Copy it now.</strong> This replaces the agent's previous token,
which no longer works. "Reveal" on <a href="/admin/training-tokens">Training Tokens</a> can show it
again while <code>var/agent-secrets.env</code> keeps it.</p>
<pre style="font-size:13px">{{.Plaintext}}</pre>
<p class="meta" style="margin-top:12px">Agent ID: {{.AgentID}} · permissions: {{join .Permissions ", "}}</p>
</div>

<div class="section-card">
<h2>Hand it to the trainer</h2>
<pre>export IDUNA_BASE_URL="https://iam.okemily.com"
export IDUNA_AGENT_NAME="{{.AgentName}}"
export IDUNA_AGENT_SECRET="{{.Plaintext}}"</pre>
<p class="meta">Use <code>http://localhost:8080</code> instead of the URL above against a local IDUNA.</p>
</div>

<div class="section-card">
<h2>Check that it works</h2>
<pre>curl -s -X POST "$IDUNA_BASE_URL/api/v1/auth/agent" \
  -H 'Content-Type: application/json' \
  -d '{"agent_name":"{{.AgentName}}","agent_secret":"'"$IDUNA_AGENT_SECRET"'"}'</pre>
<p class="meta">A 200 with an <code>access_token</code> means the trainer can authenticate. A 401 means the
token was copied wrong or has since been rotated.</p>
</div>
<a href="/admin/training-tokens">← Back to Training Tokens</a>
{{end}}`)

var adminAuditTmpl = mustParseTmpl("audit", `
{{define "body"}}
<h1>Audit Log</h1>
<p class="meta" style="margin-bottom:16px">Most recent 200 IAM events. Every identity and governance state change is recorded here.</p>
{{if .Events}}
<table>
<tr><th>#</th><th>Event</th><th>Type</th><th>Aggregate</th><th>Operator</th><th>Payload</th><th>Time</th></tr>
{{range .Events}}
<tr>
  <td class="meta">{{.EventID}}</td>
  <td class="meta" style="font-weight:bold">{{.EventType}}</td>
  <td class="meta">{{.AggregateType}}</td>
  <td class="meta">{{.AggregateID}}</td>
  <td class="meta">{{if .OperatorID}}{{.OperatorID}}{{else}}system{{end}}</td>
  <td><pre style="font-size:10px;padding:4px;max-width:280px;white-space:pre-wrap">{{fmtPayload .Payload}}</pre></td>
  <td class="meta">{{fmtTime .RecordedAt}}</td>
</tr>
{{end}}
</table>
{{else}}
<p class="empty">No audit events yet.</p>
{{end}}
{{end}}`)

var adminApplesTmpl = mustParseTmpl("apples", `
{{define "body"}}
<h1>Apples Ledger</h1>
<p class="meta" style="margin-bottom:12px">Golden documentation records from recursive self-improvement runs. Append-only.</p>

<div class="section-card" style="margin-bottom:16px">
<form method="GET" action="/admin/apples" style="display:flex;gap:10px;flex-wrap:wrap;align-items:flex-end">
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Source Repo</label>
    <input type="text" name="source_repo" value="{{.SourceRepo}}" placeholder="prrject-fatbaby">
  </div>
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Agent ID</label>
    <input type="text" name="agent_id" value="{{.AgentID}}" placeholder="agent UUID">
  </div>
  <div>
    <label style="font-size:12px;display:block;margin-bottom:3px">Type</label>
    <select name="apple_type">
      <option value="">All</option>
      <option value="improvement"{{if eq .AppleType "improvement"}} selected{{end}}>improvement</option>
      <option value="observation"{{if eq .AppleType "observation"}} selected{{end}}>observation</option>
      <option value="incident"{{if eq .AppleType "incident"}} selected{{end}}>incident</option>
      <option value="release"{{if eq .AppleType "release"}} selected{{end}}>release</option>
      <option value="audit"{{if eq .AppleType "audit"}} selected{{end}}>audit</option>
      <option value="conversation"{{if eq .AppleType "conversation"}} selected{{end}}>conversation</option>
    </select>
  </div>
  <div><input type="submit" value="Filter"></div>
  {{if or .SourceRepo .AgentID .AppleType}}<div><a href="/admin/apples" style="font-size:12px;line-height:26px">clear</a></div>{{end}}
</form>
</div>

{{if .Apples}}
<table>
<tr><th>#</th><th>Recorded</th><th>Repo</th><th>Agent</th><th>Type</th><th>Title</th></tr>
{{range .Apples}}
<tr>
  <td class="meta"><a href="/admin/apples/{{.ID}}">{{.ID}}</a></td>
  <td class="meta">{{fmtTime .RecordedAt}}</td>
  <td class="meta">{{.SourceRepo}}</td>
  <td class="meta" style="max-width:120px;overflow:hidden;text-overflow:ellipsis">{{.AgentID}}</td>
  <td><span class="badge badge-pending">{{.AppleType}}</span></td>
  <td><a href="/admin/apples/{{.ID}}">{{.Title}}</a></td>
</tr>
{{end}}
</table>
{{else}}
<p class="empty">No apples yet. Agents submit via POST /api/v1/apples.</p>
{{end}}
{{end}}`)

var adminAppleDetailTmpl = mustParseTmpl("apple-detail", `
{{define "body"}}
<h1>{{.Title}}</h1>
<p class="meta" style="margin-bottom:16px">
  <a href="/admin/apples">← Apples ledger</a>
</p>

<div class="section-card" style="margin-bottom:16px">
<table>
<tr><th style="width:140px">ID</th><td class="meta">{{.Apple.ID}}</td></tr>
<tr><th>Agent</th><td class="meta">{{.Apple.AgentID}}</td></tr>
<tr><th>Source Repo</th><td class="meta">{{.Apple.SourceRepo}}</td></tr>
<tr><th>Run ID</th><td class="meta">{{.Apple.RunID}}</td></tr>
<tr><th>Type</th><td><span class="badge badge-pending">{{.Apple.AppleType}}</span></td></tr>
<tr><th>Recorded</th><td class="meta">{{fmtTime .Apple.RecordedAt}}</td></tr>
</table>
</div>

<h2>Body</h2>
<pre style="white-space:pre-wrap;font-size:12px;line-height:1.6;margin-bottom:20px">{{.Apple.Body}}</pre>

{{if .Metadata}}
<h2>Metadata</h2>
<pre style="font-size:11px">{{.Metadata}}</pre>
{{end}}
{{end}}`)
