package handlers

// SHANKPIT level registry: restore and saves from the game (BIG_O quests 35 "Bring the Maps Home" and 36 "F1 Saves to
// NOCK", 2026-12-19).
//
//   POST /admin/nock/api/shankpit-levels/restore      (iduna.admin) re-run the embedded restore bundle now; idempotent:
//                                                     levels the registry already has by name are skipped.
//   GET  /api/v1/shankpit-levels/restore-status        public: the last restore's report (levels created / skipped /
//                                                     failed, flags), {"restored": false} if none.
//   POST /api/v1/shankpit-levels/saves                 F1 in the game: a signed-in player (IDUNA SSO JWT or a game
//                                                     player token; agent tokens refused) saves the WHOLE level it is
//                                                     playing -- the client's full export document, edits and brick
//                                                     damage included -- as a NEW registry level named
//                                                     "<level>_<UTC second>", owned by that player. It never overwrites a
//                                                     level, so it works the same for a level the game loaded from the
//                                                     registry, its baked copy or a file. Per-IP rate limited, 4 MB cap.
//
// Both write paths log to the unified event log: iduna:nock.registry.restored and iduna:nock.level.saved.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	authjwt "iduna/internal/auth/jwt"
	"iduna/internal/shankpit"
	"iduna/internal/userlog"
)

// EmitRegistryRestored logs a restore report to the unified event log (boot restore and the admin route).
func EmitRegistryRestored(ctx context.Context, log userlog.EventLog, source string, rep *shankpit.RestoreReport) {
	if rep == nil {
		return
	}
	emitAuthEvent(ctx, log, "iduna:nock.registry.restored", source, map[string]any{
		"bundle_sha": rep.BundleSHA, "levels": rep.Levels, "created": len(rep.Created), "skipped": len(rep.Skipped),
		"failed": rep.Failed, "flags": rep.Flags,
	})
}

func (h *ShankpitLevelsHandler) restore(w http.ResponseWriter, r *http.Request) {
	rep, err := h.Store.RestoreEmbedded(r.Context(), time.Now())
	if err != nil {
		mmoWriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	EmitRegistryRestored(r.Context(), h.EventLog, "iduna:admin.nock", rep)
	writeJSON(w, http.StatusOK, rep)
}

func (h *ShankpitLevelsPublicHandler) restoreStatus(w http.ResponseWriter, r *http.Request) {
	rep, err := h.Store.LastRestore(r.Context())
	if err != nil {
		mmoWriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rep == nil {
		writeJSON(w, http.StatusOK, map[string]any{"restored": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restored": true, "report": rep})
}

type levelSaveReq struct {
	// Level is the level as the client has it now: the export document shape (GET .../export), walls, spawners,
	// brick damage and every field the client keeps.
	Level json.RawMessage `json:"level"`
	// SourceLevelID is the registry level it was loaded from, 0 for a baked copy or a file (recorded only).
	SourceLevelID int64 `json:"source_level_id"`
	// Collection "zombies" files it in the ZOMBIES repository (never as its default); anything else = main registry.
	Collection string `json:"collection"`
}

var saveNameUnsafe = regexp.MustCompile(`[^a-zA-Z0-9 _-]+`)

// SaveNameFor is the name a save of level `name` gets at `at`: the level name made registry-safe, then the UTC second.
func SaveNameFor(name string, at time.Time) string {
	base := strings.Trim(saveNameUnsafe.ReplaceAllString(name, "_"), " _-")
	if base == "" {
		base = "level"
	}
	return shankpit.SnapshotName(base, at)
}

func (h *ShankpitLevelsPublicHandler) save(w http.ResponseWriter, r *http.Request) {
	ah := r.Header.Get("Authorization")
	if !strings.HasPrefix(ah, "Bearer ") || h.Keys == nil {
		mmoWriteError(w, http.StatusUnauthorized, "not signed in: sign in to IDUNA in the game to save levels")
		return
	}
	claims, err := authjwt.Verify(h.Keys, strings.TrimPrefix(ah, "Bearer "))
	if err != nil {
		mmoWriteError(w, http.StatusUnauthorized, "sign-in expired: sign in to IDUNA again")
		return
	}
	if name, _ := claims["agent_name"].(string); name != "" {
		mmoWriteError(w, http.StatusForbidden, "agent tokens cannot save levels")
		return
	}
	owner, _ := claims["player_id"].(string)
	if owner == "" {
		owner, _ = claims["sub"].(string)
	}
	if owner == "" {
		mmoWriteError(w, http.StatusForbidden, "this token does not identify a player")
		return
	}
	if h.SnapshotLimiter != nil && !h.SnapshotLimiter.Allow(clientIPFor(r)) {
		w.Header().Set("Retry-After", "60")
		mmoWriteError(w, http.StatusTooManyRequests, "too many saves; try again in a minute")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	var req levelSaveReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			mmoWriteError(w, http.StatusRequestEntityTooLarge, "level is larger than 4 MB")
			return
		}
		mmoWriteError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	var head struct {
		Name string `json:"name"`
	}
	lv := strings.TrimSpace(string(req.Level))
	if !strings.HasPrefix(lv, "{") || json.Unmarshal(req.Level, &head) != nil {
		mmoWriteError(w, http.StatusBadRequest, "missing level")
		return
	}
	name := SaveNameFor(head.Name, time.Now())
	lvl, err := h.Store.ImportExport(r.Context(), req.Level, shankpit.ImportOptions{Name: name, Collection: req.Collection, Owner: owner})
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeJSON(w, http.StatusOK, map[string]any{"duplicate": true, "name": name})
			return
		}
		mmoWriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	emitAuthEvent(r.Context(), h.EventLog, "iduna:nock.level.saved", "iduna:shankpit.save", map[string]any{
		"level_id": lvl.ID, "name": lvl.Name, "collection": lvl.Collection, "source_level_id": req.SourceLevelID,
		"owner": owner, "walls": len(lvl.Walls),
	})
	writeJSON(w, http.StatusCreated, map[string]any{"id": lvl.ID, "name": lvl.Name, "collection": lvl.Collection,
		"walls": len(lvl.Walls)})
}
