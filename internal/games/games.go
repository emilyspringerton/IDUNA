// Package games is the per-game configuration table for IDUNA's generic online-services routes
// (/api/v1/games/{game}/..., /api/v1/game-checkpoints/{game}/...). S503-06: adding a game with guest
// accounts, match results and a checkpoint registry is one row here (plus a migration granting its
// permissions/agents), not a new handler.
package games

import "os"

// Config describes one game's online-service surface.
type Config struct {
	Slug string
	// PlayPerm is the only permission a guest player token carries.
	PlayPerm string
	// BotPerm lets an M2M bot agent authenticate to the game server (verify) and get a bot player row.
	BotPerm string
	// MatchWritePerm lets the game server report authoritative results.
	MatchWritePerm string
	// CheckpointsWritePerm gates checkpoint upload / match-result on the game-scoped registry.
	CheckpointsWritePerm string
	// CheckpointBlobDir is where this game's registry blobs live on disk.
	CheckpointBlobDir string
	// TicketsWritePerm lets the game server (never a bot) consume a player's ticket balance
	// before allocating a paid match instance (S507, DEADWEIGHT Steam F2P onboarding).
	TicketsWritePerm string
	// SteamAppID gates steam-login for this game: empty means Steam auth is not configured for
	// it (404s, same "not wired up yet" honesty as every other optional integration in this
	// repo -- see game_online.go's steamLogin). Read from env at process start (see games.go's
	// own init()), never hardcoded, since a real Steam App ID doesn't exist until the founder's
	// own Steamworks partner account issues one.
	SteamAppID string
	// RecordingsEnabled gates /api/v1/games/{game}/recordings (S513, MIXFORGE's client-side mix
	// recorder): false means the endpoint 404s for this game, same "not wired up yet" honesty as
	// SteamAppID above. Gated by PlayPerm, not a separate permission -- there's no additional
	// privilege being granted here beyond "this is a real player of this game," same reasoning
	// the games.go package doc already applies to guest accounts. Storage is a BLOB column on
	// the mixforge_recordings row itself (mirrors nock_sounds' own real, 2-days-prior precedent
	// for "browser MediaRecorder audio" storage: internal/nock's audio_data BLOB, not a blob
	// directory on disk), so there's no path/directory config to carry here.
	RecordingsEnabled bool
}

// Registry is keyed by slug. Guest accounts and match results are enabled for every entry;
// "brawlpit" is not listed here on purpose: it keeps its historic routes/permission untouched.
var Registry = map[string]Config{
	"deadweight": {
		Slug:                 "deadweight",
		PlayPerm:             "deadweight.play",
		BotPerm:              "deadweight.bot.play",
		MatchWritePerm:       "deadweight.match.write",
		CheckpointsWritePerm: "deadweight.checkpoints.write",
		CheckpointBlobDir:    "./var/deadweight-checkpoints",
		TicketsWritePerm:     "deadweight.tickets.write",
		// DEADWEIGHT_STEAM_APPID: unset until the founder's own Steamworks partner account
		// issues a real App ID (Valve-gated, human-only step -- same class of external
		// dependency as OpenExecutive's own real GCP Vertex AI project gap). steam-login 404s
		// for this game until it's set.
		SteamAppID: os.Getenv("DEADWEIGHT_STEAM_APPID"),
	},
	// Kanban card 123214231: "we need a big_o account creation interface off of iduna". BIG_O
	// itself is NORTHSTAR-only (no server/client code yet, see BIG_O/NORTHSTAR.md) -- only
	// PlayPerm is wired so guest-register/guest-login/guest-upgrade work today; the rest stay
	// empty on purpose (no bot/server exists yet to hold those permissions -- add them, mirroring
	// deadweight's own row, once BIG_O has real server code to consume them).
	"big_o": {
		Slug:     "big_o",
		PlayPerm: "big_o.play",
	},
	// SHANKPIT_OS_NORTHSTAR.md item 4 ("genuinely new work"): BRAWLPIT had no player-facing
	// identity at all before this -- brawlpit.checkpoints.write (202609131400) is a real,
	// separate, already-live M2M-only permission, untouched here. Same "PlayPerm only, no
	// bot/match perms yet" scoping as big_o above -- no server consumes those yet.
	"brawlpit": {
		Slug:     "brawlpit",
		PlayPerm: "brawlpit.play",
	},
	// shankpit-460 web (WOTAN/shankpit-460, 2026-10-16): the browser build of the SHANKPIT-460 deathmatch. PlayPerm
	// only, same narrow cut as big_o/brawlpit: the human lobby (internal/shankpit460, GET /api/v1/shankpit460/play)
	// identifies players through the generic account path (ssoGamePlayer), so this row exists for the per-game
	// player row, guest accounts and, in the stats pass, match results -- not for a game server of its own.
	// SHANKPIT itself (the C server, and the Roblox 460 layer that queues players for it). Distinct
	// from "shankpit460" below, which is the separate browser deathmatch with its own permission.
	// This row exists so a SHANKPIT player can have a real IDUNA identity WITHOUT Google OAuth:
	// guest-register/guest-login/email-login/sso-exchange issue a player token whose player_id claim
	// /api/v1/shankpit/ticket now reads (see shankpit_ticket.go's ticketPlayerID). PlayPerm only,
	// same narrow cut as big_o/brawlpit/shankpit460 -- the C server reports nothing to IDUNA yet, so
	// there is no match-write permission for it to hold.
	"shankpit": {
		Slug:     "shankpit",
		PlayPerm: "shankpit.play",
	},
	"shankpit460": {
		Slug:     "shankpit460",
		PlayPerm: "shankpit460.play",
	},
	// D2/NORTHSTAR.md ("server-authoritative 1v1"): its own M2M agent identity, never reusing
	// DEADWEIGHT's or ECOWAR's (ECOWAR-BOTS's own precedent) -- dw2_server reports results as
	// D2-SERVER. Renamed from "deadweight_2" (founder real-time: "just call it D2, disambiguate
	// it from DEADWEIGHT, D2 is the official studio name") via
	// 202609251200_rename_deadweight2_to_d2.sql -- the repo itself is also being renamed,
	// DEADWEIGHT_2 -> D2, separately blocked on GitHub token permissions as of this change. No
	// BotPerm/CheckpointsWritePerm/TicketsWritePerm yet: D4 ("a real placeholder bot") is a
	// separate, not-yet-built phase -- same deliberately narrow cut
	// 202609221100_big_o_play_permission.sql's own doc comment named for big_o.
	//
	// SteamAppID is the one exception to "no bot/checkpoint/ticket perms yet" above: it's not
	// server infra, it's an env-gated toggle that's empty/unset by default and 404s steam-login
	// honestly (same mechanism as deadweight's own row) until a real App ID exists -- there's no
	// "not built yet" consumer to wait on, so it costs nothing to carry now. BotPerm/
	// CheckpointsWritePerm/CheckpointBlobDir/TicketsWritePerm stay out because each one would be
	// a permission string with no server to check it: D2 has no bot (D4, not built), no
	// checkpoint-training pipeline, and no draft-pack/ticket economy (D2's own core/iduna.h
	// explicitly scopes those out as "speculative bindings for endpoints nothing calls").
	"d2": {
		Slug:           "d2",
		PlayPerm:       "d2.play",
		MatchWritePerm: "d2.match.write",
		// D2 training pipeline (DEADWEIGHT_2/training, 2026-11-29): the D2-RL agent pushes ship-packing
		// policy checkpoints to /api/v1/game-checkpoints/d2, same shape as DEADWEIGHT-RL.
		CheckpointsWritePerm: "d2.checkpoints.write",
		CheckpointBlobDir:    "./var/d2-checkpoints",
		// D2_STEAM_APPID: unset until D2 has a real Steamworks App ID (same external,
		// human-only Valve-partner-account gate as DEADWEIGHT_STEAM_APPID above).
		// steam-login 404s for this game until it's set.
		SteamAppID: os.Getenv("D2_STEAM_APPID"),
	},
	// GoblinFoxDragon's bot league (GoblinFoxDragon/training, SHANKPIT Dec 9 plan section 14, 2026-12-12): only the checkpoint
	// registry. No PlayPerm: GFD players sign in with their IDUNA account on the MUD itself, so the player-account routes
	// (/api/v1/games/gfd/...) answer 404 for it (game_online.go). The duel ladder's match reporting (plan 14b) adds its perms here.
	"gfd": {
		Slug:                 "gfd",
		CheckpointsWritePerm: "gfd.checkpoints.write",
		CheckpointBlobDir:    "./var/gfd-checkpoints",
	},
	// S513, founder real-time, 2026-09-29: "mixforge add a record button that works on the
	// client side it lets you record the mix and then you can download it or save it to your
	// IDUNA sso account." MIXFORGE (web/dj.html, web/multiplayer.html) had no player identity
	// or account-scoped storage of any kind before this -- same "PlayPerm only, no bot/match/
	// checkpoint/ticket perms" narrow cut big_o's own row already established, since there's no
	// server-authoritative match concept in a DJ mixer. RecordingsDir is the one genuinely new
	// resource this game needs: a per-player blob store for recorded mixes.
	// Founder real-time, 2026-10-10: "update REDGARDEN for IDUNA OAUTH ... same patterns as
	// DEADWEIGHT where it gives you a name and allows you to save progress / login with IDUNA".
	// PlayPerm only, same narrow cut as big_o/brawlpit/mixforge: REDGARDEN's server already
	// reports results as its own agent (redgarden.match.write, REDGARDEN-BOTS), so none of the
	// bot/match/checkpoint/ticket perms are needed on this row. Guest + linked-IDUNA players get
	// a connect ticket from /api/v1/redgarden/self-ticket (redgarden_self_ticket.go).
	"redgarden": {
		Slug:     "redgarden",
		PlayPerm: "redgarden.play",
	},
	// EMPIRE web (WOTAN /empire/, 2026-10-17): PlayPerm only, same narrow cut as shankpit460. The referee (internal/empire) is inside IDUNA and
	// records matches itself, so there is no M2M match-write permission.
	"empire": {
		Slug:     "empire",
		PlayPerm: "empire.play",
	},
	// Bedrock Racers web (WOTAN /bedrockracers/, 2026-10-18): PlayPerm only, same narrow cut as shankpit460 and empire. The lockstep room
	// (internal/bedrockracers) is inside IDUNA, steps the module itself and records matches, so there is no M2M match-write permission.
	"bedrockracers": {
		Slug:     "bedrockracers",
		PlayPerm: "bedrockracers.play",
	},
	// TRAPX VS0 web (WOTAN /trapx/, 2026-11-04): PlayPerm only, same narrow cut as big_o/brawlpit/shankpit460. The
	// sandbox's city (Watchers, Field Offices, receipts) runs in the page on rules emitted from PARENA -- there is no
	// authoritative city server yet, so there is no match-write, checkpoint or bot permission for this row to hold.
	// The row exists for the identity half: a real IDUNA citizen, and therefore a stable citizen id in the city,
	// without Google OAuth. House the city authoritatively in IDUNA and those permissions get added then, not now.
	"trapx": {
		Slug:     "trapx",
		PlayPerm: "trapx.play",
	},
	"mixforge": {
		Slug:              "mixforge",
		PlayPerm:          "mixforge.play",
		RecordingsEnabled: true,
	},
}
